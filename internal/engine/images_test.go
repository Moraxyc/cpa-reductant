package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color/palette"
	"image/gif"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/yetone/magpie/pkg/imgmask"
	"github.com/yetone/magpie/pkg/ppocr"
	"github.com/yetone/magpie/pkg/redact"
)

const ocrTestWord = "syntheticImageRedactionTerm"

type testOCR struct{ calls atomic.Int64 }

func (*testOCR) Name() string { return "test OCR" }
func (r *testOCR) Read(*image.RGBA) ([]imgmask.Line, error) {
	r.calls.Add(1)
	return []imgmask.Line{{{Text: ocrTestWord, Box: image.Rect(2, 2, 220, 30)}}}, nil
}

func ocrConfig(t *testing.T) *config.Config {
	t.Helper()
	no := false
	return &config.Config{Words: []string{ocrTestWord}, ScopeIsolation: true, KeyPath: filepath.Join(t.TempDir(), "key"), Images: config.ImagesConfig{Enabled: true, AutoDownload: &no, Dir: t.TempDir()}}
}

func TestImageMaskAndRestore(t *testing.T) {
	reader := &testOCR{}
	t.Cleanup(imgmask.SetEngine(reader))
	eng := New(ocrConfig(t))
	t.Cleanup(eng.Close)
	eng.ConfigureDebugCapture(true, time.Minute, 10, true)
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 240, 36))); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(buf.Bytes())
	req := fmt.Appendf(nil, `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}}]}],"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}},{"thoughtSignature":"fixed","inlineData":{"mimeType":"image/png","data":"%s"}}]}]}`, data, data, data, data)
	meta := RequestMeta{Protocol: config.ProtocolClaude, Model: "vision", CallerScope: "a", CaptureID: eng.BeginCapture()}
	masked, err := eng.MaskRequest(t.Context(), meta, req)
	if err != nil {
		t.Fatal(err)
	}
	imgs := redact.Images(masked)
	if len(imgs) != 3 || bytes.Count(masked, []byte(data)) != 1 || reader.calls.Load() != 1 {
		t.Fatalf("images=%d unchanged=%d OCR calls=%d", len(imgs), bytes.Count(masked, []byte(data)), reader.calls.Load())
	}
	for _, im := range imgs {
		raw, err := base64.StdEncoding.DecodeString(im.Data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := png.Decode(bytes.NewReader(raw)); err != nil || im.Data == data {
			t.Fatalf("invalid redacted PNG: %v", err)
		}
	}
	st := eng.Status()
	if st.Stats.ImagesTotal != 3 || st.Stats.ImagesMasked != 3 || st.Stats.ImagesUnread != 0 {
		t.Fatalf("image counts: %+v", st.Stats)
	}
	hits := st.RecentEvents[0].Hits
	if len(hits) != 3 || !hits[0].Image || hits[0].Placeholder == "" {
		t.Fatalf("image hits: %+v", hits)
	}
	entries := eng.DebugCaptureSnapshot(10, meta.CaptureID, "", "").Entries
	if len(entries) != 1 || len(entries[0].Replacements) != 3 || !entries[0].Replacements[0].Image {
		t.Fatalf("missing image capture attribution")
	}
	reply := fmt.Appendf(nil, `{"text":%q}`, hits[0].Placeholder)
	wrong := RequestMeta{CallerScope: "b"}
	if out, n := eng.RestoreResponseWithMeta(wrong, "application/json", reply); n != 0 || !bytes.Equal(out, reply) {
		t.Fatalf("wrong scope restored: %s", out)
	}
	if out, n := eng.RestoreResponseWithMeta(meta, "application/json", reply); n != 1 || !bytes.Contains(out, []byte(ocrTestWord)) {
		t.Fatalf("same scope did not restore: %s", out)
	}
}

func TestImageCancellationWhileWaitingForSlot(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			cfg := ocrConfig(t)
			cfg.Images.Strict = strict
			eng := New(cfg)
			t.Cleanup(eng.Close)
			synctest.Test(t, func(t *testing.T) {
				eng.images.slots = make(chan struct{}, 1)
				eng.images.slots <- struct{}{}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() {
					_, err := eng.MaskJSONContext(ctx, "vision", []byte(`{"image_url":"data:image/png;base64,queued"}`))
					done <- err
				}()
				synctest.Wait()
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("got %v, want cancellation", err)
					}
				case <-time.After(time.Second):
					t.Fatal("canceled request still waiting for OCR")
				}
			})
		})
	}
}

func TestImageUnreadPolicy(t *testing.T) {
	req := []byte(`{"image_url":{"url":"data:image/png;base64,broken"}}`)
	for _, tc := range []struct {
		name            string
		enabled, strict bool
		reader          imgmask.Engine
		want            error
		count           int64
	}{
		{"disabled", false, false, &testOCR{}, nil, 0},
		{"passthrough", true, false, nil, nil, 1},
		{"missing reader", true, true, nil, ErrImageReaderUnavailable, 1},
		{"corrupt", true, true, &testOCR{}, ErrImageUnread, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(imgmask.SetEngine(tc.reader))
			cfg := ocrConfig(t)
			cfg.Images.Enabled, cfg.Images.Strict = tc.enabled, tc.strict
			eng := New(cfg)
			t.Cleanup(eng.Close)
			out, err := eng.MaskRequest(t.Context(), RequestMeta{}, req)
			if !errors.Is(err, tc.want) || (err == nil && !bytes.Equal(out, req)) {
				t.Fatalf("out=%s err=%v, want %v", out, err, tc.want)
			}
			st := eng.Status()
			if st.Stats.ImagesUnread != tc.count {
				t.Fatalf("unread=%d", st.Stats.ImagesUnread)
			}
			if tc.count > 0 {
				hits := st.RecentEvents[0].Hits
				if len(hits) != 1 || hits[0] != (EventHit{Kind: "IMAGE", Action: "unread", Image: true}) {
					t.Fatalf("hits=%+v", hits)
				}
			}
		})
	}
}

func TestImageGIFLimits(t *testing.T) {
	reader := &testOCR{}
	t.Cleanup(imgmask.SetEngine(reader))
	cfg := ocrConfig(t)
	cfg.Images.Strict = true
	eng := New(cfg)
	t.Cleanup(eng.Close)
	frame := image.NewPaletted(image.Rect(0, 0, 1, 1), palette.Plan9)
	for _, tc := range []struct {
		name         string
		size, frames int
		reason       string
	}{
		{"animated", 1, 2, "animated GIF"},
		{"oversized", 16384, 1, "larger than an image read here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &gif.GIF{Config: image.Config{ColorModel: frame.Palette, Width: tc.size, Height: tc.size}}
			for range tc.frames {
				g.Image = append(g.Image, frame)
				g.Delay = append(g.Delay, 1)
			}
			var buf bytes.Buffer
			if err := gif.EncodeAll(&buf, g); err != nil {
				t.Fatal(err)
			}
			req := fmt.Appendf(nil, `{"image_url":"data:image/gif;base64,%s"}`, base64.StdEncoding.EncodeToString(buf.Bytes()))
			if _, err := eng.MaskRequest(t.Context(), RequestMeta{}, req); !errors.Is(err, ErrImageUnread) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected %q, got %v", tc.reason, err)
			}
		})
	}
	if reader.calls.Load() != 0 {
		t.Fatal("unread images reached OCR")
	}
}

func TestImageModelOverride(t *testing.T) {
	t.Cleanup(imgmask.SetEngine(nil))
	cfg := ocrConfig(t)
	cfg.Images.Enabled = false
	on := true
	cfg.Policies = []config.PolicyOverride{{Models: []string{"vision"}, PolicyFields: config.PolicyFields{Images: &config.ImagesPolicyOverride{Enabled: &on, Strict: &on}}}}
	eng := New(cfg)
	t.Cleanup(eng.Close)
	req := []byte(`{"inlineData":{"mimeType":"image/png","data":"broken"}}`)
	if _, err := eng.MaskRequest(t.Context(), RequestMeta{Model: "text"}, req); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.MaskRequest(t.Context(), RequestMeta{Model: "vision"}, req); !errors.Is(err, ErrImageReaderUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestOCRDownload(t *testing.T) {
	dir := t.TempDir()
	rev, old := "111111222222", "123456789abc"
	if err := os.Mkdir(filepath.Join(dir, old), 0755); err != nil {
		t.Fatal(err)
	}
	var files []ppocr.PinnedFile
	for _, name := range []string{"det.onnx", "rec.onnx", "rec.yml"} {
		files = append(files, ppocr.PinnedFile{Repo: "test/ocr", Rev: "rev", Path: name, Name: name, Size: int64(len(name)), SHA: fmt.Sprintf("%x", sha256.Sum256([]byte(name)))})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/test/ocr/resolve/rev/") {
			http.NotFound(w, r)
			return
		}
		name := filepath.Base(r.URL.Path)
		http.ServeContent(w, r, name, time.Time{}, strings.NewReader(name))
	}))
	defer srv.Close()
	dl := newOCRDownloader(files, rev, srv.Client())
	defer dl.Cancel()
	ready := make(chan struct{})
	dl.ForceAsync(dir, srv.URL, func() { close(ready) })
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		_, _, _, err := dl.Status()
		t.Fatalf("OCR not ready: %s", err)
	}
	target, layout, installed := dl.Resolve(dir)
	if !installed || layout != "versioned" || target != filepath.Join(dir, rev) {
		t.Fatalf("resolve=%q %q %v", target, layout, installed)
	}
	if _, err := os.Stat(filepath.Join(dir, old)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old revision: %v", err)
	}
	for _, f := range files {
		if ok, err := verifyFileSHA(filepath.Join(target, f.Name), f.SHA); !ok || err != nil {
			t.Fatalf("%s SHA: %v", f.Name, err)
		}
	}
}
