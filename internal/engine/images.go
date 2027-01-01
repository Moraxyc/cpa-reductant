package engine

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/yetone/magpie/pkg/imgmask"
	"github.com/yetone/magpie/pkg/ppocr"
	"github.com/yetone/magpie/pkg/redact"
)

var (
	ErrImageUnread            = errors.New("request image could not be read for redaction")
	ErrImageReaderUnavailable = errors.New("image OCR reader unavailable")
)

type ImagesStatus struct {
	Enabled       bool   `json:"enabled"`
	Strict        bool   `json:"strict"`
	AutoDownload  bool   `json:"auto_download"`
	Reader        string `json:"reader,omitempty"`
	SystemReader  string `json:"system_reader,omitempty"`
	PPOCRName     string `json:"ppocr_name"`
	Revision      string `json:"revision,omitempty"`
	Mirror        string `json:"mirror,omitempty"`
	Dir           string `json:"dir"`
	ResolvedDir   string `json:"resolved_dir,omitempty"`
	Layout        string `json:"layout,omitempty"`
	Installed     bool   `json:"installed"`
	Loaded        bool   `json:"loaded"`
	Downloading   bool   `json:"downloading,omitempty"`
	DownloadDone  int64  `json:"download_done,omitempty"`
	DownloadTotal int64  `json:"download_total,omitempty"`
	DownloadError string `json:"download_error,omitempty"`
}

type ocrDownloader = weightDownloader[ppocr.PinnedFile]

func newOCRDownloader(files []ppocr.PinnedFile, revision string, client *http.Client) *ocrDownloader {
	return &ocrDownloader{
		name: ppocr.Name, component: "ocr_downloader", revision: revision,
		client: client, files: files, stallWait: downloadStallWait, urlsFor: ocrURLs,
		fileInfo: func(f ppocr.PinnedFile) (string, int64, string) { return f.Name, f.Size, f.SHA },
		resolve: func(dir string) (string, string, bool) {
			if dir == "" {
				return "", "missing", false
			}
			vdir := filepath.Join(dir, revision)
			if hasOCRFiles(vdir, files, true) {
				return vdir, "versioned", true
			}
			if hasOCRFiles(dir, files, false) {
				return dir, "flat", true
			}
			return "", "missing", false
		},
	}
}

func hasOCRFiles(dir string, files []ppocr.PinnedFile, pinned bool) bool {
	for _, f := range files {
		fi, err := os.Stat(filepath.Join(dir, f.Name))
		if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 || (pinned && fi.Size() != f.Size) {
			return false
		}
	}
	return true
}

func ocrURLs(mirror string, f ppocr.PinnedFile) []string {
	suffix := f.Repo + "/resolve/" + f.Rev + "/" + f.Path
	official := ppocr.RepoBase + suffix
	fallback := "https://" + fallbackMirrorHost + "/" + suffix
	if m := strings.TrimRight(strings.TrimSpace(mirror), "/"); m != "" {
		if custom := m + "/" + suffix; custom != official {
			return []string{custom, official}
		}
	}
	return []string{official, fallback}
}

type imageRunner struct {
	mu     sync.Mutex
	cfg    config.ImagesConfig
	dir    string
	closed bool
	dl     *ocrDownloader
	slots  chan struct{}
}

func newImageRunner(cfg config.ImagesConfig) *imageRunner {
	r := &imageRunner{dl: newOCRDownloader(ppocr.PinnedFiles, ppocr.DirKey(), downloadClient()), slots: make(chan struct{}, 2)}
	r.Configure(cfg)
	return r
}

func (r *imageRunner) source(dir string) {
	imgmask.SetPPOCRSource(func() bool {
		_, _, installed := r.dl.Resolve(dir)
		return installed
	}, func() (string, string, string) {
		d, _, installed := r.dl.Resolve(dir)
		if !installed {
			return "", "", ""
		}
		return filepath.Join(d, "det.onnx"), filepath.Join(d, "rec.onnx"), filepath.Join(d, "rec.yml")
	})
}

func (r *imageRunner) Configure(cfg config.ImagesConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	dir := cfg.EffectiveDir()
	if r.dir != dir || r.cfg.Mirror != cfg.Mirror || (r.cfg.Enabled && !cfg.Enabled) {
		r.dl.Reset()
	}
	if cfg.Enabled && (!r.cfg.Enabled || r.dir != dir) {
		r.source(dir)
	}
	if !cfg.Enabled && r.cfg.Enabled {
		r.source("")
	}
	r.cfg, r.dir = cfg, dir
	if cfg.Enabled && cfg.EffectiveAutoDownload() {
		r.dl.EnsureAsync(dir, cfg.Mirror, func() { r.source(dir) })
	}
}

func (r *imageRunner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.dl.Cancel()
	if r.cfg.Enabled {
		r.source("")
	}
	imgmask.UnloadPPOCR()
}

func (r *imageRunner) Status() ImagesStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked()
}

func (r *imageRunner) statusLocked() ImagesStatus {
	s := ImagesStatus{Enabled: r.cfg.Enabled, Strict: r.cfg.Strict, AutoDownload: r.cfg.EffectiveAutoDownload(), PPOCRName: ppocr.Name, Revision: r.dl.revision, Mirror: r.cfg.Mirror, Dir: r.dir}
	s.ResolvedDir, s.Layout, s.Installed = r.dl.Resolve(r.dir)
	s.Downloading, s.DownloadDone, s.DownloadTotal, s.DownloadError = r.dl.Status()
	if s.Enabled && !r.closed {
		s.Reader, s.SystemReader = imgmask.Available(), imgmask.System()
		s.Loaded = s.Installed && imgmask.PPOCRLoaded()
	}
	return s
}

func (r *imageRunner) TriggerDownload(mirror string) (ImagesStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return r.statusLocked(), errors.New("image runner closed")
	}
	if r.dir == "" {
		return r.statusLocked(), errors.New("OCR directory could not be resolved; set images.dir or CPA_REDUCTANT_OCR_DIR")
	}
	if strings.TrimSpace(mirror) == "" {
		mirror = r.cfg.Mirror
	}
	if err := (config.ImagesConfig{Mirror: mirror}).Validate(); err != nil {
		return r.statusLocked(), err
	}
	dir, enabled := r.dir, r.cfg.Enabled
	r.dl.ForceAsync(dir, mirror, func() {
		if enabled {
			r.source(dir)
		}
	})
	return r.statusLocked(), nil
}

func (r *imageRunner) MaskImages(ctx context.Context, body []byte, o redact.Options) ([]byte, []redact.Hit, int, int, int, error) {
	imgs := redact.Images(body)
	if len(imgs) == 0 {
		return body, nil, 0, 0, 0, nil
	}
	type job struct {
		im     redact.Image
		result imgmask.Result
	}
	byData := make(map[string]*job)
	var wg sync.WaitGroup
schedule:
	for _, im := range imgs {
		if _, ok := byData[im.Data]; ok {
			continue
		}
		j := &job{im: im}
		byData[im.Data] = j
		select {
		case <-ctx.Done():
			break schedule
		case r.slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() {
				<-r.slots
				if recover() != nil {
					j.result = imgmask.Result{Unread: errors.New("image OCR panicked")}
				}
			}()
			j.result = imgmask.MaskContext(ctx, im.Type, im.Data, o)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, nil, len(imgs), 0, 0, err
	}
	var hits []redact.Hit
	var firstUnread error
	var masked, unread int
	for i := range imgs {
		im := &imgs[i]
		j := byData[im.Data]
		res := j.result
		if res.Unread != nil {
			unread++
			if firstUnread == nil {
				firstUnread = res.Unread
			}
			continue
		}
		hits = append(hits, res.Hits...)
		if res.Data != j.im.Data || res.Type != j.im.Type {
			im.Data = res.Data
			if res.Type != j.im.Type {
				im.Type = res.Type
			}
			masked++
		}
	}
	return redact.WithImages(body, imgs), hits, len(imgs), masked, unread, firstUnread
}
