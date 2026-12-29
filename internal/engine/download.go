package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/yetone/magpie/pkg/guard"
)

const (
	fallbackMirrorHost  = "hf-mirror.com"
	downloadRetryWait   = time.Hour
	downloadStallWait   = 60 * time.Second
	downloadMaxUnpinned = int64(256 << 20)
)

// weightProvisioner decouples on-disk weight layout resolution and async
// downloading from modelRunner's inference scheduling.
type weightProvisioner interface {
	Resolve(dir string) (resolvedDir, layout string, installed bool)
	Stamp(dir string) string
	EnsureAsync(dir, mirror string, onReady func())
	ForceAsync(dir, mirror string, onReady func())
	Reset()
	Cancel()
	Status() (downloading bool, done, total int64, errStr string)
	SetLogger(fn func(level, msg string, fields map[string]any))
}

func versionedModelDir(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, guard.Rev[:12])
}

// resolveModelDirWithLayout locates the directory containing the model weights: first
// checking the pinned revision subdirectory (<dir>/<rev[:12]>, matching
// Magpie's layout and ensuring exact pinned byte sizes), then falling back to
// flat files directly inside <dir> for manual placement.
func resolveModelDirWithLayout(dir string) (string, string, bool) {
	if dir == "" {
		return "", "missing", false
	}
	vdir := versionedModelDir(dir)
	if hasPinnedFiles(vdir) {
		return vdir, "versioned", true
	}
	if hasFlatFiles(dir) {
		return dir, "flat", true
	}
	return "", "missing", false
}

func hasPinnedFiles(dir string) bool {
	if dir == "" {
		return false
	}
	for _, f := range guard.PinnedFiles {
		fi, err := os.Stat(filepath.Join(dir, filepath.Base(f.Path)))
		if err != nil || fi.IsDir() || fi.Size() != f.Size {
			return false
		}
	}
	return true
}

func hasFlatFiles(dir string) bool {
	for _, rel := range guard.Files {
		fi, err := os.Stat(filepath.Join(dir, filepath.Base(rel)))
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			return false
		}
	}
	return true
}

func modelDirStamp(dir string) string {
	h := sha256.New()
	for _, rel := range guard.Files {
		name := filepath.Base(rel)
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		fmt.Fprintf(h, "%s:%d:%d\n", name, fi.Size(), fi.ModTime().UnixNano())
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("%x", sum[:6])
}

type modelDownloader struct {
	*weightDownloader[guard.PinnedFile]
}

type weightDownloader[F any] struct {
	mu          sync.Mutex
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	activeDir   string
	lastErr     string
	lastTriedAt time.Time
	total       int64
	done        atomic.Int64

	client                    *http.Client
	files                     []F
	name, component, revision string
	resolve                   func(string) (string, string, bool)
	fileInfo                  func(F) (name string, size int64, sha string)
	stallWait                 time.Duration
	urlsFor                   func(mirror string, f F) []string
	logFn                     func(level, msg string, fields map[string]any)
}

func (d *weightDownloader[F]) SetLogger(fn func(level, msg string, fields map[string]any)) {
	d.mu.Lock()
	d.logFn = fn
	d.mu.Unlock()
}

func (d *weightDownloader[F]) Resolve(dir string) (string, string, bool) {
	return d.resolve(dir)
}

func (d *modelDownloader) Stamp(dir string) string {
	return modelDirStamp(dir)
}

func (d *modelDownloader) Trigger(cfg config.ModelConfig, mirrorOverride string, onReady func(dir string)) error {
	if cfg.IsRemoteHTTP() {
		return errors.New("model download is only supported for local astrlink-guard")
	}
	dir := cfg.EffectiveDir()
	if dir == "" {
		return errors.New("model directory could not be resolved; set model.dir or CPA_REDUCTANT_MODEL_DIR")
	}
	if _, _, installed := d.Resolve(dir); installed {
		if onReady != nil {
			onReady(dir)
		}
		return nil
	}
	mirror := strings.TrimSpace(mirrorOverride)
	if mirror == "" {
		mirror = cfg.Mirror
	}
	d.ForceAsync(dir, mirror, func() {
		if onReady != nil {
			onReady(dir)
		}
	})
	return nil
}

func (d *weightDownloader[F]) logf(level, msg string, fields map[string]any) {
	d.mu.Lock()
	fn := d.logFn
	d.mu.Unlock()
	if fn != nil {
		fn(level, msg, fields)
		return
	}
	log.Printf("cpa-reductant: %s", msg)
}

func downloadClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyFromEnvironment
	tr.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: tr}
}

func newModelDownloader() *modelDownloader {
	return &modelDownloader{&weightDownloader[guard.PinnedFile]{
		client: downloadClient(),
		name:   "astrlink-guard", component: "model_downloader", revision: guard.Rev[:12],
		resolve:   resolveModelDirWithLayout,
		fileInfo:  func(f guard.PinnedFile) (string, int64, string) { return filepath.Base(f.Path), f.Size, f.SHA },
		files:     guard.PinnedFiles,
		stallWait: downloadStallWait,
		urlsFor:   defaultModelURLs,
	}}
}

func defaultModelURLs(mirror string, f guard.PinnedFile) []string {
	suffix := guard.Rev + "/" + f.Path
	official := guard.RepoBase + suffix
	hfMirror := mirrorBaseURL("https://"+fallbackMirrorHost) + suffix
	m := strings.TrimSpace(mirror)
	if m == "" {
		return []string{official, hfMirror}
	}
	custom := mirrorBaseURL(m) + suffix
	if custom == official {
		return []string{official, hfMirror}
	}
	return []string{custom, official}
}

func mirrorBaseURL(mirror string) string {
	m := strings.TrimRight(strings.TrimSpace(mirror), "/")
	repoPath := "/QuantumNous/astrlink-guard/resolve"
	if u, err := url.Parse(guard.RepoBase); err == nil && u.Path != "" {
		repoPath = strings.TrimRight(u.Path, "/")
	}
	if strings.HasSuffix(m, repoPath) {
		return m + "/"
	}
	return m + repoPath + "/"
}

func (d *weightDownloader[F]) totalSize() int64 {
	var total int64
	for _, f := range d.files {
		_, size, _ := d.fileInfo(f)
		total += size
	}
	return total
}

func (d *weightDownloader[F]) Status() (downloading bool, done, total int64, errStr string) {
	d.mu.Lock()
	downloading = d.cancel != nil
	total = d.total
	errStr = d.lastErr
	d.mu.Unlock()
	done = d.done.Load()
	return downloading, done, total, errStr
}

func (d *weightDownloader[F]) Reset() {
	d.Cancel()
	d.mu.Lock()
	d.lastErr = ""
	d.lastTriedAt = time.Time{}
	d.done.Store(0)
	d.total = 0
	d.mu.Unlock()
}

func (d *weightDownloader[F]) Cancel() {
	d.mu.Lock()
	cancel := d.cancel
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.wg.Wait()
}

func (d *weightDownloader[F]) EnsureAsync(dir, mirror string, onReady func()) {
	d.startAsync(dir, mirror, false, onReady)
}

func (d *weightDownloader[F]) ForceAsync(dir, mirror string, onReady func()) {
	d.startAsync(dir, mirror, true, onReady)
}

func (d *weightDownloader[F]) startAsync(dir, mirror string, force bool, onReady func()) {
	if _, _, installed := d.Resolve(dir); dir == "" || installed {
		return
	}
	d.mu.Lock()
	if d.cancel != nil {
		d.mu.Unlock()
		return
	}
	if !force && d.activeDir == dir && !d.lastTriedAt.IsZero() && time.Since(d.lastTriedAt) < downloadRetryWait {
		d.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.activeDir = dir
	d.lastTriedAt = time.Now()
	d.lastErr = ""
	d.total = d.totalSize()
	d.done.Store(0)
	d.wg.Add(1)
	d.mu.Unlock()

	d.logf("info", fmt.Sprintf("downloading %s (%s)", d.name, d.revision), map[string]any{
		"component": d.component,
		"rev":       d.revision,
		"dir":       filepath.Join(dir, d.revision),
	})
	go func() {
		defer d.wg.Done()
		defer cancel()
		err := d.install(ctx, dir, mirror)
		var logLevel, logMsg string
		var logFields map[string]any
		d.mu.Lock()
		d.cancel = nil
		if err != nil {
			if ctx.Err() != nil {
				d.lastErr = ""
			} else {
				d.lastErr = err.Error()
				logLevel = "warn"
				logMsg = fmt.Sprintf("%s download failed: %v", d.name, err)
				logFields = map[string]any{"component": d.component, "error": err.Error()}
			}
		} else {
			d.lastErr = ""
			logLevel = "info"
			logMsg = d.name + " weights ready"
			logFields = map[string]any{"component": d.component, "dir": filepath.Join(dir, d.revision)}
		}
		d.mu.Unlock()
		if logMsg != "" {
			d.logf(logLevel, logMsg, logFields)
		}
		if err == nil && onReady != nil {
			onReady()
		}
	}()
}

func (d *weightDownloader[F]) install(ctx context.Context, rootDir, mirror string) error {
	targetDir := filepath.Join(rootDir, d.revision)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	var base int64
	for _, f := range d.files {
		name, size, sha := d.fileInfo(f)
		dst := filepath.Join(targetDir, name)
		if fi, err := os.Stat(dst); err == nil && fi.Size() == size {
			if ok, _ := verifyFileSHA(dst, sha); ok {
				base += size
				d.done.Store(base)
				continue
			}
		}
		var fileDone atomic.Int64
		stopProg := make(chan struct{})
		progStopped := make(chan struct{})
		go func(offset int64) {
			defer close(progStopped)
			t := time.NewTicker(200 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stopProg:
					return
				case <-t.C:
					d.done.Store(offset + fileDone.Load())
				}
			}
		}(base)
		err := d.fetchWithFallback(ctx, d.urlsFor(mirror, f), dst, size, sha, &fileDone)
		close(stopProg)
		<-progStopped
		if err != nil {
			return fmt.Errorf("download %s: %w", name, err)
		}
		base += size
		d.done.Store(base)
	}
	removeOldModelRevs(rootDir, d.revision)
	return nil
}

func removeOldModelRevs(rootDir, keepRev string) {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keepRev || !isHexRevisionDir(e.Name()) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(rootDir, e.Name()))
	}
}

func isHexRevisionDir(name string) bool {
	if len(name) != 12 {
		return false
	}
	for _, c := range name {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (d *weightDownloader[F]) fetchWithFallback(ctx context.Context, urls []string, dst string, size int64, wantSHA string, done *atomic.Int64) error {
	var errs []error
	for _, rawURL := range urls {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := d.fetchOne(ctx, rawURL, dst, size, wantSHA, done)
		if err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", rawURL, err))
	}
	return errors.Join(errs...)
}

func (d *weightDownloader[F]) fetchOne(ctx context.Context, rawURL, dst string, size int64, wantSHA string, done *atomic.Int64) error {
	part := dst + ".part"
	have := int64(0)
	if fi, err := os.Stat(part); err == nil {
		have = fi.Size()
		if size >= 0 && have > size {
			_ = os.Remove(part)
			have = 0
		}
	}
	most := size
	if size < 0 {
		most = downloadMaxUnpinned
	}
	if size < 0 || have < size {
		got, err := d.downloadRange(ctx, rawURL, part, have, most, done)
		if err != nil {
			return err
		}
		have = got
	}
	done.Store(have)
	if size >= 0 && have != size {
		return fmt.Errorf("got %d bytes, want %d", have, size)
	}
	ok, err := verifyFileSHA(part, wantSHA)
	if err != nil {
		return err
	}
	if !ok {
		_ = os.Remove(part)
		return errors.New("sha256 checksum mismatch")
	}
	return os.Rename(part, dst)
}

func (d *weightDownloader[F]) downloadRange(ctx context.Context, rawURL, part string, from, most int64, done *atomic.Int64) (int64, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return from, err
	}
	if from > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(from, 10)+"-")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return from, err
	}
	defer resp.Body.Close()

	flags := os.O_CREATE | os.O_WRONLY
	switch {
	case resp.StatusCode == http.StatusPartialContent && from > 0:
		flags |= os.O_APPEND
	case resp.StatusCode == http.StatusOK:
		flags |= os.O_TRUNC
		from = 0
	default:
		return from, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}

	if most >= 0 && resp.ContentLength > 0 && from+resp.ContentLength > most {
		_ = os.Remove(part)
		done.Store(0)
		return 0, fmt.Errorf("response size %d exceeds limit of %d bytes", from+resp.ContentLength, most)
	}

	out, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return from, err
	}
	n := from
	done.Store(n)

	var stalled atomic.Bool
	stallWait := d.stallWait
	if stallWait <= 0 {
		stallWait = downloadStallWait
	}
	stall := time.AfterFunc(stallWait, func() {
		stalled.Store(true)
		cancel()
	})
	defer stall.Stop()

	buf := make([]byte, 256<<10)
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			stall.Reset(stallWait)
			if most >= 0 && n+int64(k) > most {
				_ = out.Close()
				_ = os.Remove(part)
				done.Store(0)
				return 0, fmt.Errorf("response exceeded limit of %d bytes", most)
			}
			if _, werr := out.Write(buf[:k]); werr != nil {
				_ = out.Close()
				return n, werr
			}
			n += int64(k)
			done.Store(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = out.Close()
			if stalled.Load() {
				return n, fmt.Errorf("download stalled for %s", stallWait)
			}
			return n, rerr
		}
	}
	return n, out.Close()
}

func verifyFileSHA(path, want string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == want, nil
}
