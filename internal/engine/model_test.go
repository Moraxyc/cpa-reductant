package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/yetone/magpie/pkg/guard"
	"github.com/yetone/magpie/pkg/redact"
)

type fakeSpanFinder struct {
	fn func(text string) []guard.Span
}

func (f fakeSpanFinder) Find(text string) []guard.Span {
	return f.fn(text)
}

func TestMaskJSONWithModelAndRestore(t *testing.T) {
	dir := writeMarkerModelDir(t)
	cfg := &config.Config{
		Model: config.ModelConfig{
			Enabled:  true,
			Dir:      dir,
			MinScore: 0.75,
		},
	}
	eng := New(cfg)
	var calls atomic.Int32
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			calls.Add(1)
			var spans []guard.Span
			if idx := strings.Index(text, "Alice Smith"); idx >= 0 {
				spans = append(spans, guard.Span{Start: idx, End: idx + len("Alice Smith"), Label: "private_person", Score: 0.92})
			}
			if idx := strings.Index(text, "Bob LowScore"); idx >= 0 {
				spans = append(spans, guard.Span{Start: idx, End: idx + len("Bob LowScore"), Label: "private_person", Score: 0.60})
			}
			return spans
		}}, nil
	}

	req := []byte(`{"model":"claude-test","messages":[{"role":"user","content":"Contact Alice Smith and Bob LowScore immediately."}]}`)
	masked, err := eng.MaskJSON("claude", req)
	if err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}
	if strings.Contains(string(masked), "Alice Smith") {
		t.Fatalf("expected Alice Smith to be masked, got %s", masked)
	}
	if !strings.Contains(string(masked), "{{PERSON_") {
		t.Fatalf("expected PERSON placeholder in %s", masked)
	}
	if !strings.Contains(string(masked), "Bob LowScore") {
		t.Fatalf("expected low-score span below 0.75 to stay unmasked, got %s", masked)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 model call, got %d", calls.Load())
	}

	// Second call with identical text must hit the SHA-256 LRU cache.
	if _, err := eng.MaskJSON("claude", req); err != nil {
		t.Fatalf("second MaskJSON: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected cache hit on second call, got %d model calls", calls.Load())
	}

	// RestoreJSON should recover original person name.
	var payload map[string]any
	_ = json.Unmarshal(masked, &payload)
	placeholderMsg := payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	resp := []byte(fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, placeholderMsg))
	restored := eng.RestoreJSON(resp)
	if !strings.Contains(string(restored), "Alice Smith") {
		t.Fatalf("expected restored response to contain Alice Smith, got %s", restored)
	}
}

func TestModelStrictAndDegradeAndPanicSafety(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "nonexistent")
	autoDownloadFalse := false

	// Non-strict mode degrades gracefully to rules when model files are missing.
	engLenient := New(&config.Config{
		Words: []string{"LOCAL-WORD"},
		Model: config.ModelConfig{
			Enabled:      true,
			AutoDownload: &autoDownloadFalse,
			Dir:          missingDir,
			Strict:       false,
		},
	})
	defer engLenient.Close()
	req := []byte(`{"messages":[{"role":"user","content":"secret word LOCAL-WORD for Alice Smith"}]}`)
	masked, err := engLenient.MaskJSON("openai", req)
	if err != nil {
		t.Fatalf("lenient MaskJSON should degrade, got err=%v", err)
	}
	if strings.Contains(string(masked), "LOCAL-WORD") {
		t.Fatalf("expected rules/words to still mask in degraded mode, got %s", masked)
	}

	// Strict mode fails closed with ErrModelUnavailable when files are missing.
	engStrict := New(&config.Config{
		Model: config.ModelConfig{
			Enabled:      true,
			AutoDownload: &autoDownloadFalse,
			Dir:          missingDir,
			Strict:       true,
		},
	})
	defer engStrict.Close()
	if _, err := engStrict.MaskJSON("openai", req); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("expected ErrModelUnavailable in strict mode, got %v", err)
	}

	// Panics inside Find must never escape MaskJSONContext.
	dir := writeMarkerModelDir(t)
	engPanic := New(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
			Strict:  true,
		},
	})
	engPanic.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(string) []guard.Span {
			panic("boom inside model")
		}}, nil
	}
	if _, err := engPanic.MaskJSONContext(context.Background(), "openai", req); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("expected recovered ErrModelUnavailable on panic, got %v", err)
	}
}

func TestModelTimeoutAndBackgroundCacheFill(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Words: []string{"RULE-TOKEN"},
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
			Strict:  false,
			WaitMS:  30,
		},
	})
	release := make(chan struct{})
	var calls atomic.Int32
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			calls.Add(1)
			<-release
			if idx := strings.Index(text, "Alice Smith"); idx >= 0 {
				return []guard.Span{{Start: idx, End: idx + len("Alice Smith"), Label: "private_person", Score: 0.95}}
			}
			return nil
		}}, nil
	}

	req := []byte(`{"messages":[{"role":"user","content":"RULE-TOKEN belongs to Alice Smith"}]}`)
	t0 := time.Now()
	masked, err := eng.MaskJSON("openai", req)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("timeout should degrade in non-strict mode, got %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected fast timeout fallback, took %v", elapsed)
	}
	if strings.Contains(string(masked), "RULE-TOKEN") {
		t.Fatalf("expected rules to still mask on timeout, got %s", masked)
	}

	// Release the in-flight piece so it populates the cache; next call must see Alice Smith masked immediately.
	close(release)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		out, err := eng.MaskJSON("openai", req)
		if err == nil && !strings.Contains(string(out), "Alice Smith") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected subsequent call to hit background-populated cache and mask Alice Smith")
}

func TestModelChunkingAndInflightDedup(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
			WaitMS:  5000,
		},
	})
	var calls atomic.Int32
	gate := make(chan struct{})
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			calls.Add(1)
			<-gate
			var spans []guard.Span
			if idx := strings.Index(text, "Alice Smith"); idx >= 0 {
				spans = append(spans, guard.Span{Start: idx, End: idx + len("Alice Smith"), Label: "private_person", Score: 0.95})
			}
			return spans
		}}, nil
	}

	// Identical concurrent requests share one inference per chunk.
	req := []byte(`{"messages":[{"role":"user","content":"Hello Alice Smith"}]}`)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := eng.MaskJSON("openai", req)
			if err != nil || strings.Contains(string(out), "Alice Smith") {
				t.Errorf("concurrent MaskJSON failed: err=%v out=%s", err, out)
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 deduplicated inference call, got %d", got)
	}

	// Long text > 4KB gets split into overlapping chunks and spreadFound masks repeats.
	longText := "Alice Smith started here.\n" + strings.Repeat("ordinary engineering log line\n", 220) + "Later Alice Smith logged out.\n"
	longReq, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "user", "content": longText}},
	})
	out, err := eng.MaskJSON("openai", longReq)
	if err != nil {
		t.Fatalf("long MaskJSON: %v", err)
	}
	if strings.Contains(string(out), "Alice Smith") {
		t.Fatalf("expected all occurrences of Alice Smith across >4KB chunks to be masked")
	}
}

func TestGuardLoadSyntheticONNXEndToEnd(t *testing.T) {
	dir := writeSyntheticGuardModel(t)
	m, err := guard.Load(dir)
	if err != nil {
		t.Fatalf("guard.Load(synthetic): %v", err)
	}
	defer m.Close()
	spans := m.Find("Hello Alice Smith from Beijing")
	_ = spans // Synthetic zero weights produce low/uniform logits; verifying Load+Find runs end-to-end without error.
}

func TestFilterByScoreAtCachePrecision(t *testing.T) {
	found := [][]redact.Found{{{Score: 0.899}, {Score: float64(float32(0.9))}, {Score: 0.91}}}
	got := filterByScore(found, 0.9)
	if !slices.Equal(got[0], found[0][1:]) {
		t.Fatalf("expected scores at or above 0.9, got %v", got)
	}
}

func TestDiskCachePersistenceAcrossRestarts(t *testing.T) {
	dir := writeMarkerModelDir(t)
	cfg := &config.Config{
		Model: config.ModelConfig{
			Enabled:  true,
			Dir:      dir,
			MinScore: 0.9,
		},
	}

	eng1 := New(cfg)
	var calls1 atomic.Int32
	eng1.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			calls1.Add(1)
			if idx := strings.Index(text, "Alice Smith"); idx >= 0 {
				return []guard.Span{{Start: idx, End: idx + len("Alice Smith"), Label: "private_person", Score: 0.9}}
			}
			return nil
		}}, nil
	}
	req := []byte(`{"messages":[{"role":"user","content":"Notify Alice Smith right away."}]}`)
	masked1, err := eng1.MaskJSON("openai", req)
	if err != nil || strings.Contains(string(masked1), "Alice Smith") {
		t.Fatalf("eng1 MaskJSON failed: err=%v out=%s", err, masked1)
	}
	if calls1.Load() != 1 {
		t.Fatalf("expected 1 model call in eng1, got %d", calls1.Load())
	}
	eng1.Close()

	cacheFile := diskCachePath(dir)
	if _, err := os.Stat(cacheFile); err != nil {
		t.Fatalf("expected disk cache file %s to exist after Close: %v", cacheFile, err)
	}

	// Second Engine on same dir should answer from disk cache without running Find.
	eng2 := New(cfg)
	defer eng2.Close()
	var calls2 atomic.Int32
	eng2.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(string) []guard.Span {
			calls2.Add(1)
			return nil
		}}, nil
	}
	masked2, err := eng2.MaskJSON("openai", req)
	if err != nil || strings.Contains(string(masked2), "Alice Smith") {
		t.Fatalf("eng2 MaskJSON failed: err=%v out=%s", err, masked2)
	}
	if calls2.Load() != 0 {
		t.Fatalf("expected 0 model calls on warm disk cache, got %d", calls2.Load())
	}
	st := eng2.ModelStatus()
	if st.CacheHits == 0 || st.CacheEntries == 0 {
		t.Fatalf("expected non-zero cache stats, got %+v", st)
	}

	// Corrupt cache file must be ignored safely rather than breaking startup.
	if err := os.WriteFile(cacheFile, []byte("corrupt-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng3 := New(cfg)
	defer eng3.Close()
	eng3.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			if idx := strings.Index(text, "Alice Smith"); idx >= 0 {
				return []guard.Span{{Start: idx, End: idx + len("Alice Smith"), Label: "private_person", Score: 0.9}}
			}
			return nil
		}}, nil
	}
	masked3, err := eng3.MaskJSON("openai", req)
	if err != nil || strings.Contains(string(masked3), "Alice Smith") {
		t.Fatalf("eng3 should recover from corrupt cache, err=%v out=%s", err, masked3)
	}
}

func TestBacklogOrderingCapAndStrictBehindBreaker(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
			Strict:  false,
			WaitMS:  5000,
		},
	})
	defer eng.Close()

	var seen []string
	var mu sync.Mutex
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			mu.Lock()
			seen = append(seen, text)
			mu.Unlock()
			var spans []guard.Span
			if idx := strings.Index(text, "Maria Garcia"); idx >= 0 {
				spans = append(spans, guard.Span{Start: idx, End: idx + len("Maria Garcia"), Label: "private_person", Score: 0.95})
			}
			return spans
		}}, nil
	}

	// Pre-mark 3 distinct 4KB+ old messages as already sent unread (backlog) by calling with an already-expired context.
	oldA := "OldHistoryA " + strings.Repeat("alpha ", 800)
	oldB := "OldHistoryB " + strings.Repeat("beta ", 800)
	oldC := "OldHistoryC " + strings.Repeat("gamma ", 800)
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, _ = eng.model.Find(expiredCtx, eng.Config().Model, []string{oldA, oldB, oldC})

	mu.Lock()
	seen = nil
	mu.Unlock()

	// Next turn adds one fresh message at the end. Expect the fresh message to run FIRST,
	// and at most 1 backlog chunk (~4KB) to be scanned in non-strict mode.
	reqBody, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{
			{"role": "user", "content": oldA},
			{"role": "assistant", "content": oldB},
			{"role": "user", "content": oldC},
			{"role": "user", "content": "Please tell Maria Garcia about the rollout."},
		},
	})
	masked, err := eng.MaskJSON("openai", reqBody)
	if err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}
	if strings.Contains(string(masked), "Maria Garcia") {
		t.Fatalf("expected Maria Garcia to be masked ahead of backlog, got %s", masked)
	}
	mu.Lock()
	scanned := slices.Clone(seen)
	mu.Unlock()
	if len(scanned) == 0 || !strings.Contains(scanned[0], "Maria Garcia") {
		t.Fatalf("expected fresh message to be analyzed first, got order: %v", scanned)
	}
	// Fresh message + at most 2 backlog pieces (<=1 before cap is reached, depending on chunk boundary <=4KB).
	if len(scanned) > 3 {
		t.Fatalf("expected backlog cap to limit old chunks scanned per request, got %d pieces", len(scanned))
	}

	// Verify strict behind circuit breaker triggers on new-text deadline exceeded and clears on full completion.
	strictCfg := config.ModelConfig{Enabled: true, Dir: dir, Strict: true}
	eng.model.Configure(strictCfg)
	if got := eng.model.effectiveWait(strictCfg); got != config.DefaultModelStrictWaitMS*time.Millisecond {
		t.Fatalf("initial strict wait = %v, want 15s", got)
	}
	shortCtx, cancelShort := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancelShort()
	_, _ = eng.model.Find(shortCtx, strictCfg, []string{"Completely unseen strict prompt"})
	if !eng.ModelStatus().Behind {
		t.Fatal("expected Behind=true after strict timeout with unread new text")
	}
	if got := eng.model.effectiveWait(strictCfg); got != config.DefaultModelWaitMS*time.Millisecond {
		t.Fatalf("behind strict wait = %v, want 2s", got)
	}
	if _, err := eng.model.Find(context.Background(), strictCfg, []string{"Completely unseen strict prompt"}); err != nil {
		t.Fatalf("strict complete Find: %v", err)
	}
	if eng.ModelStatus().Behind {
		t.Fatal("expected Behind=false after strict request completed all new text")
	}
}

func TestTurnQueueShortestFirst(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Model: config.ModelConfig{Enabled: true, Dir: dir, WaitMS: 5000},
	})
	defer eng.Close()

	// Replace turn channel with capacity 1 to deterministically observe queue ordering.
	eng.model.turn = make(chan struct{}, 1)
	eng.model.turn <- struct{}{} // occupy the single slot

	var order []string
	var mu sync.Mutex
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			mu.Lock()
			order = append(order, text[:min(5, len(text))])
			mu.Unlock()
			return nil
		}}, nil
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = eng.model.Find(context.Background(), eng.Config().Model, []string{"LARGE:" + strings.Repeat("x", 3500)})
	}()
	// Wait until LARGE waiter is registered.
	deadline := time.Now().Add(time.Second)
	for eng.ModelStatus().Waiting < 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	go func() {
		defer wg.Done()
		_, _ = eng.model.Find(context.Background(), eng.Config().Model, []string{"SMALL"})
	}()
	for eng.ModelStatus().Waiting < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}

	<-eng.model.turn // release slot
	wg.Wait()

	if len(order) != 2 || order[0] != "SMALL" || order[1] != "LARGE" {
		t.Fatalf("expected shortest request SMALL before LARGE, got %v", order)
	}
}

func TestAutoDownloadResumeAndMirrorFallback(t *testing.T) {
	f1 := []byte("onnx-graph-bytes-1234567890")
	f2 := []byte("tokenizer-json-bytes-abcdef")
	shaHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	var primaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}))
	defer primary.Close()

	var mirrorRequests atomic.Int32
	var corruptOnce atomic.Bool
	corruptOnce.Store(true)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := mirrorRequests.Add(1)
		var data []byte
		switch {
		case strings.HasSuffix(r.URL.Path, "model_int8.onnx"):
			data = f1
		case strings.HasSuffix(r.URL.Path, "tokenizer.json"):
			data = f2
		default:
			http.NotFound(w, r)
			return
		}
		// Simulate partial transfer on first request, then Range resume on retry.
		if n == 1 && r.Header.Get("Range") == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data[:10])
			return
		}
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			start, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			if start < len(data) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[start:])
				return
			}
		}
		// Force one checksum mismatch on tokenizer.json to verify .part cleanup and retry.
		if strings.HasSuffix(r.URL.Path, "tokenizer.json") && corruptOnce.Swap(false) {
			corrupted := append([]byte(nil), data...)
			corrupted[0] ^= 0xff
			_, _ = w.Write(corrupted)
			return
		}
		_, _ = w.Write(data)
	}))
	defer mirror.Close()

	dir := t.TempDir()
	vdir := versionedModelDir(dir)
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldRevDir := filepath.Join(dir, "000000000000")
	if err := os.MkdirAll(oldRevDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-seed truncated .part for f1 inside versioned dir to exercise Range resume directly.
	if err := os.WriteFile(filepath.Join(vdir, "model_int8.onnx.part"), f1[:10], 0o644); err != nil {
		t.Fatal(err)
	}

	dl := newModelDownloader()
	dl.files = []guard.PinnedFile{
		{Path: "int8/model_int8.onnx", Size: int64(len(f1)), SHA: shaHex(f1)},
		{Path: "int8/tokenizer.json", Size: int64(len(f2)), SHA: shaHex(f2)},
	}
	dl.urlsFor = func(mirrorURL string, f guard.PinnedFile) []string {
		return []string{primary.URL + "/" + f.Path, mirrorURL + "/" + f.Path}
	}

	// First pass: primary fails, mirror serves f1 via Range 206, then f2 with bad SHA -> error & .part cleared.
	if err := dl.install(context.Background(), dir, mirror.URL); err == nil {
		t.Fatal("expected sha256 mismatch error on first tokenizer download")
	}
	if _, err := os.Stat(filepath.Join(vdir, "tokenizer.json.part")); !os.IsNotExist(err) {
		t.Fatalf("expected corrupted .part to be removed, stat err=%v", err)
	}
	// f1 should already be verified & promoted.
	if got, err := os.ReadFile(filepath.Join(vdir, "model_int8.onnx")); err != nil || string(got) != string(f1) {
		t.Fatalf("expected model_int8.onnx resumed & verified, got=%q err=%v", got, err)
	}

	// Second pass: f1 skipped (verified), f2 succeeds from mirror, old revision directory cleaned up.
	if err := dl.install(context.Background(), dir, mirror.URL); err != nil {
		t.Fatalf("second install pass failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(vdir, "tokenizer.json")); err != nil || string(got) != string(f2) {
		t.Fatalf("expected tokenizer.json verified, got=%q err=%v", got, err)
	}
	if _, err := os.Stat(oldRevDir); !os.IsNotExist(err) {
		t.Fatalf("expected old revision dir %s to be cleaned up, stat err=%v", oldRevDir, err)
	}
	if primaryHits.Load() == 0 {
		t.Fatal("expected primary server to be tried before mirror fallback")
	}
}

func TestDownloadSizeCapAbortsAndFallsBack(t *testing.T) {
	want := []byte("exact-pinned-weight-data")
	sum := sha256.Sum256(want)
	wantSHA := hex.EncodeToString(sum[:])

	t.Run("chunked_stream_exceeding_limit_aborts_and_falls_back", func(t *testing.T) {
		var sentBytes atomic.Int64
		oversized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, _ := w.(http.Flusher)
			chunk := bytes.Repeat([]byte("x"), 32<<10)
			for range 256 {
				if r.Context().Err() != nil {
					return
				}
				n, err := w.Write(chunk)
				sentBytes.Add(int64(n))
				if flusher != nil {
					flusher.Flush()
				}
				if err != nil {
					return
				}
			}
		}))
		defer oversized.Close()

		good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(want)
		}))
		defer good.Close()

		dir := t.TempDir()
		dl := newModelDownloader()
		dl.files = []guard.PinnedFile{
			{Path: "int8/model_int8.onnx", Size: int64(len(want)), SHA: wantSHA},
		}
		dl.urlsFor = func(_ string, f guard.PinnedFile) []string {
			return []string{oversized.URL + "/" + f.Path, good.URL + "/" + f.Path}
		}

		if err := dl.install(context.Background(), dir, ""); err != nil {
			t.Fatalf("install failed despite good fallback: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(versionedModelDir(dir), "model_int8.onnx"))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("downloaded file mismatch: got=%q err=%v", got, err)
		}
		if _, err := os.Stat(filepath.Join(versionedModelDir(dir), "model_int8.onnx.part")); !os.IsNotExist(err) {
			t.Fatalf("expected no lingering .part file, stat err=%v", err)
		}
		if sentBytes.Load() >= 4<<20 {
			t.Fatalf("expected oversized stream to abort early, server sent %d bytes", sentBytes.Load())
		}
	})

	t.Run("content_length_and_resumed_range_exceeding_limit_cleans_part", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			preSeed []byte
			handler http.HandlerFunc
		}{
			{
				name: "content_length",
				handler: func(w http.ResponseWriter, r *http.Request) {
					body := bytes.Repeat([]byte("a"), len(want)+16)
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(body)
				},
			},
			{
				name:    "resumed_range_chunked",
				preSeed: want[:8],
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusPartialContent)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					_, _ = w.Write(bytes.Repeat([]byte("b"), len(want)))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(tc.handler)
				defer srv.Close()

				dir := t.TempDir()
				vdir := versionedModelDir(dir)
				if err := os.MkdirAll(vdir, 0o755); err != nil {
					t.Fatal(err)
				}
				part := filepath.Join(vdir, "model_int8.onnx.part")
				if len(tc.preSeed) > 0 {
					if err := os.WriteFile(part, tc.preSeed, 0o644); err != nil {
						t.Fatal(err)
					}
				}

				dl := newModelDownloader()
				dl.files = []guard.PinnedFile{
					{Path: "int8/model_int8.onnx", Size: int64(len(want)), SHA: wantSHA},
				}
				dl.urlsFor = func(_ string, f guard.PinnedFile) []string {
					return []string{srv.URL + "/" + f.Path}
				}

				err := dl.install(context.Background(), dir, "")
				if err == nil || !strings.Contains(err.Error(), "limit") {
					t.Fatalf("expected size limit error, got %v", err)
				}
				if _, statErr := os.Stat(part); !os.IsNotExist(statErr) {
					t.Fatalf("expected .part to be removed on size overflow, stat err=%v", statErr)
				}
				if dl.done.Load() != 0 {
					t.Fatalf("expected done bytes reset to 0, got %d", dl.done.Load())
				}
			})
		}
	})
}

func BenchmarkGuardRealBERTForward4KB(b *testing.B) {
	dir := writeSyntheticGuardModel(b)
	m, err := guard.Load(dir)
	if err != nil {
		b.Fatalf("guard.Load(synthetic): %v", err)
	}
	defer m.Close()
	// Repeat a known vocab token so 510 tokens = 1 full BERT window and 1200 tokens = 3 windows (~4 KB).
	oneWindow := strings.Repeat("tok ", 500)
	threeWindows := strings.Repeat("tok ", 1200)

	b.Run("1_window_500tok", func(b *testing.B) {
		b.SetBytes(int64(len(oneWindow)))
		for range b.N {
			_ = m.Find(oneWindow)
		}
	})
	b.Run("3_windows_1200tok_4KB_equiv", func(b *testing.B) {
		b.SetBytes(int64(len(threeWindows)))
		for range b.N {
			_ = m.Find(threeWindows)
		}
	})
}

func writeMarkerModelDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	for _, rel := range guard.Files {
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(rel)), []byte("stub"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// writeSyntheticGuardModel writes a valid minimal 40003-vocab tokenizer.json and
// 12-layer quantized BERT ONNX model matching Magpie's internal/pii/guard loader.
func writeSyntheticGuardModel(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()

	vocab := make([][2]any, 40003)
	vocab[0] = [2]any{"<s>", 0.0}
	vocab[1] = [2]any{"<pad>", 0.0}
	vocab[2] = [2]any{"</s>", 0.0}
	vocab[3] = [2]any{"<unk>", 0.0}
	vocab[4] = [2]any{"▁", -1.0}
	vocab[5] = [2]any{"▁tok", -0.5}
	vocab[6] = [2]any{"tok", -0.5}
	for i := 7; i < len(vocab); i++ {
		vocab[i] = [2]any{fmt.Sprintf("w%d", i), -5.0}
	}
	charmap := base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 0})
	tokPayload, _ := json.Marshal(map[string]any{
		"added_tokens": []map[string]any{
			{"id": 0, "content": "<s>", "special": true},
			{"id": 2, "content": "</s>", "special": true},
		},
		"normalizer": map[string]any{
			"type":                 "Precompiled",
			"precompiled_charsmap": charmap,
		},
		"pre_tokenizer": map[string]any{
			"pretokenizers": []map[string]any{{"type": "Metaspace"}},
		},
		"model": map[string]any{
			"type":   "Unigram",
			"unk_id": 3,
			"vocab":  vocab,
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "tokenizer.json"), tokPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model_int8.onnx_data"), []byte("inline"), 0o600); err != nil {
		t.Fatal(err)
	}

	var graph []byte
	addTensor := func(name string, dtype int, dims []int64, elemBytes int) {
		n := int64(1)
		for _, d := range dims {
			n *= d
		}
		raw := make([]byte, int(n)*elemBytes)
		var tp []byte
		for _, d := range dims {
			tp = appendVarintField(tp, 1, uint64(d))
		}
		tp = appendVarintField(tp, 2, uint64(dtype))
		tp = appendBytesField(tp, 8, []byte(name))
		tp = appendBytesField(tp, 9, raw)
		graph = appendBytesField(graph, 5, tp)
	}
	addFloat := func(name string, dims ...int64) { addTensor(name, 1, dims, 4) }
	addUint8 := func(name string, dims ...int64) { addTensor(name, 2, dims, 1) }
	addInt8 := func(name string, dims ...int64) { addTensor(name, 3, dims, 1) }
	addInt64 := func(name string, dims ...int64) {
		n := int64(1)
		for _, d := range dims {
			n *= d
		}
		raw := make([]byte, int(n)*8)
		for i := int64(0); i < n; i++ {
			binary.LittleEndian.PutUint64(raw[i*8:], uint64(i%512))
		}
		var tp []byte
		for _, d := range dims {
			tp = appendVarintField(tp, 1, uint64(d))
		}
		tp = appendVarintField(tp, 2, 7)
		tp = appendBytesField(tp, 8, []byte(name))
		tp = appendBytesField(tp, 9, raw)
		graph = appendBytesField(graph, 5, tp)
	}
	addQMat := func(prefix string, k, n int64) {
		addInt8(prefix+"_quantized", k, n)
		addFloat(prefix+"_scale", n)
		addInt8(prefix+"_zero_point", n)
	}

	addUint8("inner.bert.embeddings.word_embeddings.weight_quantized", 40003, 384)
	addFloat("inner.bert.embeddings.word_embeddings.weight_scale", 384)
	addUint8("inner.bert.embeddings.word_embeddings.weight_zero_point", 384)
	addUint8("inner.bert.embeddings.position_embeddings.weight_quantized", 512, 384)
	addFloat("inner.bert.embeddings.position_embeddings.weight_scale", 384)
	addUint8("inner.bert.embeddings.position_embeddings.weight_zero_point", 384)
	addUint8("inner.bert.embeddings.token_type_embeddings.weight_quantized", 2, 384)
	addFloat("inner.bert.embeddings.token_type_embeddings.weight_scale", 384)
	addUint8("inner.bert.embeddings.token_type_embeddings.weight_zero_point", 384)
	addInt64("onnx::Slice_206", 1, 512)
	addFloat("inner.bert.embeddings.LayerNorm.weight", 384)
	addFloat("inner.bert.embeddings.LayerNorm.bias", 384)

	for i := range 12 {
		p := fmt.Sprintf("inner.bert.encoder.layer.%d.", i)
		m := 1299 + 16*i
		addQMat(fmt.Sprintf("Attention_%d_qkv_weight", i), 384, 3*384)
		addFloat(fmt.Sprintf("Attention_%d_qkv_bias", i), 3*384)
		addQMat(fmt.Sprintf("onnx::MatMul_%d", m), 384, 384)
		addFloat(p+"attention.output.dense.bias", 384)
		addFloat(p+"attention.output.LayerNorm.weight", 384)
		addFloat(p+"attention.output.LayerNorm.bias", 384)
		addQMat(fmt.Sprintf("onnx::MatMul_%d", m+1), 384, 1536)
		addFloat(p+"intermediate.dense.bias", 1536)
		addFloat(fmt.Sprintf("r15_smooth_inv_s_%d", i), 1536)
		addQMat(fmt.Sprintf("onnx::MatMul_%d", m+2), 1536, 384)
		addFloat(p+"output.dense.bias", 384)
		addFloat(p+"output.LayerNorm.weight", 384)
		addFloat(p+"output.LayerNorm.bias", 384)
	}
	addQMat("onnx::MatMul_1478", 384, 21)
	addFloat("inner.classifier.bias", 21)

	modelProto := appendBytesField(nil, 7, graph)
	if err := os.WriteFile(filepath.Join(dir, "model_int8.onnx"), modelProto, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func appendVarintField(dst []byte, fieldNum int, val uint64) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNum<<3|0))
	return binary.AppendUvarint(dst, val)
}

func appendBytesField(dst []byte, fieldNum int, b []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNum<<3|2))
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func TestModelMissingWeightsWarningAndDefaultAutoDownload(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "missing-guard")
	eng := New(&config.Config{})
	defer eng.Close()

	var logMsgs []string
	var logMu sync.Mutex
	eng.SetLogger(func(level, _, msg string, _ map[string]any) {
		logMu.Lock()
		logMsgs = append(logMsgs, level+":"+msg)
		logMu.Unlock()
	})

	// Explicit auto_download: false with missing weights emits one warning.
	autoDownloadFalse := false
	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled:      true,
			AutoDownload: &autoDownloadFalse,
			Dir:          missingDir,
		},
	})
	st := eng.ModelStatus()
	if !st.Enabled || st.AutoDownload || st.Installed || st.Revision == "" {
		t.Fatalf("unexpected model status with missing weights: %+v", st)
	}
	for range 3 {
		if _, err := eng.MaskJSON("openai", []byte(`{"messages":[{"role":"user","content":"hello"}]}`)); err != nil {
			t.Fatalf("non-strict MaskJSON should degrade: %v", err)
		}
	}
	logMu.Lock()
	warnCount := len(logMsgs)
	logMu.Unlock()
	if warnCount != 1 {
		t.Fatalf("expected exactly 1 missing-weights warning, got %d (%v)", warnCount, logMsgs)
	}

	// When auto_download is omitted, EffectiveAutoDownload defaults to true and installed dir loads cleanly.
	installedDir := writeMarkerModelDir(t)
	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     installedDir,
		},
	})
	st = eng.ModelStatus()
	if !st.AutoDownload || !st.Installed {
		t.Fatalf("expected auto_download=true by default and installed=true, got %+v", st)
	}
	if dlSt, err := eng.TriggerModelDownload(""); err != nil || !dlSt.Installed {
		t.Fatalf("expected TriggerModelDownload on installed dir to succeed, st=%+v err=%v", dlSt, err)
	}
}

func TestModelGenerationReevaluatesOnConfigAndWeightChanges(t *testing.T) {
	dir1 := writeMarkerModelDir(t)
	dir2 := writeMarkerModelDir(t)
	const route = "gen-reconfigure-route"
	const personA = "Mirek Kowalczyk"
	const personB = "Soraia Lindholm"
	reqA := []byte(`{"messages":[{"role":"user","content":"Coordinate rollout with ` + personA + ` soon."}]}`)
	reqB := []byte(`{"messages":[{"role":"user","content":"Coordinate rollout with ` + personB + ` soon."}]}`)

	autoDownloadFalse := false
	eng := New(&config.Config{
		Model: config.ModelConfig{
			Enabled:      true,
			AutoDownload: &autoDownloadFalse,
			Dir:          dir1,
		},
	})
	defer eng.Close()

	eng.model.loader = func(loadDir string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			if loadDir == dir1 {
				return nil
			}
			var spans []guard.Span
			for _, name := range []string{personA, personB} {
				if idx := strings.Index(text, name); idx >= 0 {
					spans = append(spans, guard.Span{Start: idx, End: idx + len(name), Label: "private_person", Score: 0.95})
				}
			}
			return spans
		}}, nil
	}

	// 1. dir1 misses personA; switching to dir2 changes ModelGeneration so same route+text is re-evaluated.
	out1, err := eng.MaskJSON(route, reqA)
	if err != nil {
		t.Fatalf("dir1 MaskJSON: %v", err)
	}
	if !strings.Contains(string(out1), personA) {
		t.Fatalf("expected dir1 blind model to pass %q, got %s", personA, out1)
	}

	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled:      true,
			AutoDownload: &autoDownloadFalse,
			Dir:          dir2,
		},
	})
	out2, err := eng.MaskJSON(route, reqA)
	if err != nil {
		t.Fatalf("dir2 MaskJSON: %v", err)
	}
	if strings.Contains(string(out2), personA) || !strings.Contains(string(out2), "{{PERSON_") {
		t.Fatalf("expected dir2 ModelGeneration to mask %q afresh, got %s", personA, out2)
	}

	// 2. Missing weights (pending generation) -> installed weights (local generation) re-evaluates same route+text.
	pendingDir := filepath.Join(t.TempDir(), "pending-guard")
	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled:      true,
			AutoDownload: &autoDownloadFalse,
			Dir:          pendingDir,
		},
	})
	outPending, err := eng.MaskJSON(route, reqB)
	if err != nil {
		t.Fatalf("pending MaskJSON: %v", err)
	}
	if !strings.Contains(string(outPending), personB) {
		t.Fatalf("expected pending weights to pass %q, got %s", personB, outPending)
	}
	if err := os.MkdirAll(pendingDir, 0o755); err != nil {
		t.Fatalf("mkdir pendingDir: %v", err)
	}
	for _, f := range guard.Files {
		if err := os.WriteFile(filepath.Join(pendingDir, filepath.Base(f)), []byte("marker"), 0o644); err != nil {
			t.Fatalf("write marker %s: %v", f, err)
		}
	}
	// Clear retry backoff for immediate load after weights appear.
	eng.model.mu.Lock()
	eng.model.lastErr = nil
	eng.model.retryAt = time.Time{}
	eng.model.mu.Unlock()

	outReady, err := eng.MaskJSON(route, reqB)
	if err != nil {
		t.Fatalf("ready MaskJSON: %v", err)
	}
	if strings.Contains(string(outReady), personB) || !strings.Contains(string(outReady), "{{PERSON_") {
		t.Fatalf("expected ready ModelGeneration to mask %q afresh, got %s", personB, outReady)
	}

	// 3. Remote HTTP generation reflects endpoint, format, and language.
	genHTTP1 := eng.model.Generation(config.ModelConfig{
		Enabled:  true,
		Provider: config.ModelProviderHTTP,
		Endpoint: "http://127.0.0.1:8080/ner",
		Format:   config.ModelFormatGeneric,
		Language: "en",
	})
	genHTTP2 := eng.model.Generation(config.ModelConfig{
		Enabled:  true,
		Provider: config.ModelProviderHTTP,
		Endpoint: "http://127.0.0.1:8080/ner",
		Format:   config.ModelFormatPresidio,
		Language: "zh",
	})
	if genHTTP1 == "" || genHTTP2 == "" || genHTTP1 == genHTTP2 {
		t.Fatalf("expected distinct HTTP ModelGeneration values, got %q vs %q", genHTTP1, genHTTP2)
	}
}

type fakeBackendSpanFinder struct {
	fn     func(text string) []guard.Span
	via    string
	device string
	err    error
}

func (f fakeBackendSpanFinder) Find(text string) []guard.Span {
	if f.fn == nil {
		return nil
	}
	return f.fn(text)
}

func (f fakeBackendSpanFinder) Backend() (string, string, error) {
	return f.via, f.device, f.err
}

func TestModelStatusReportsInferenceBackend(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
		},
	})
	defer eng.Close()

	// Before first load, backend fields are empty.
	if st := eng.ModelStatus(); st.Loaded || st.BackendVia != "" || st.BackendDevice != "" || st.BackendError != "" {
		t.Fatalf("expected unloaded status with empty backend, got %+v", st)
	}

	eng.model.loader = func(string) (spanFinder, error) {
		return fakeBackendSpanFinder{
			via:    "Level Zero",
			device: "Intel(R) AI Boost",
		}, nil
	}
	if _, err := eng.MaskJSON("backend-route", []byte(`{"messages":[{"role":"user","content":"hello world"}]}`)); err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}
	st := eng.ModelStatus()
	if !st.Loaded || st.BackendVia != "Level Zero" || st.BackendDevice != "Intel(R) AI Boost" || st.BackendError != "" {
		t.Fatalf("unexpected backend status for NPU: %+v", st)
	}

	// Simulate fallback to CPU with a backend error on a new directory.
	dir2 := writeMarkerModelDir(t)
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeBackendSpanFinder{
			device: "CPU",
			err:    errors.New("NPU compile failed"),
		}, nil
	}
	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir2,
		},
	})
	if _, err := eng.MaskJSON("backend-route-2", []byte(`{"messages":[{"role":"user","content":"hello fallback"}]}`)); err != nil {
		t.Fatalf("MaskJSON dir2: %v", err)
	}
	st2 := eng.ModelStatus()
	if !st2.Loaded || st2.BackendVia != "" || st2.BackendDevice != "CPU" || st2.BackendError != "NPU compile failed" {
		t.Fatalf("unexpected fallback backend status: %+v", st2)
	}
}

func TestPreviewDryRunDoesNotMutateModelState(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
			Strict:  true,
			WaitMS:  30,
		},
	})
	defer eng.Close()

	var delay time.Duration
	var mu sync.Mutex
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			mu.Lock()
			d := delay
			mu.Unlock()
			if d > 0 {
				time.Sleep(d)
			}
			if idx := strings.Index(text, "Alice Smith"); idx >= 0 {
				return []guard.Span{{Start: idx, End: idx + len("Alice Smith"), Label: "private_person", Score: 0.95}}
			}
			return nil
		}}, nil
	}

	// 1. Successful dry-run preview masks PII without mutating cache, sentSet, or telemetry counters.
	res, err := eng.PreviewWithOptions(context.Background(), PreviewRequest{
		Text: "Please contact Alice Smith",
		Mode: PreviewModeText,
	})
	if err != nil {
		t.Fatalf("PreviewWithOptions: %v", err)
	}
	if strings.Contains(res.Masked, "Alice Smith") || !strings.Contains(res.Masked, "{{PERSON_") {
		t.Fatalf("expected Alice Smith masked in preview, got %q", res.Masked)
	}
	st := eng.ModelStatus()
	if st.CacheEntries != 0 || st.CacheHits != 0 || st.CacheMisses != 0 || st.PartialTimeouts != 0 || st.Behind || st.InferLatency.Count != 0 {
		t.Fatalf("preview mutated model state/telemetry: %+v", st)
	}
	eng.model.sent.mu.Lock()
	sentCount := len(eng.model.sent.cur) + len(eng.model.sent.prev)
	eng.model.sent.mu.Unlock()
	if sentCount != 0 {
		t.Fatalf("expected preview not to mark sentSet, got %d entries", sentCount)
	}

	// 2. Timed-out dry-run preview must not trip strict Behind breaker or increment PartialTimeouts.
	mu.Lock()
	delay = 80 * time.Millisecond
	mu.Unlock()
	if _, err := eng.PreviewWithOptions(context.Background(), PreviewRequest{
		Text: "Timeout preview for Alice Smith",
		Mode: PreviewModeText,
	}); err != nil {
		t.Fatalf("timeout preview err: %v", err)
	}
	stAfter := eng.ModelStatus()
	if stAfter.PartialTimeouts != 0 || stAfter.Behind || stAfter.InferLatency.Count != 0 {
		t.Fatalf("timeout preview mutated partialTimeouts/behind/latency: %+v", stAfter)
	}
}

func TestModelFindAndDryRunRespectContextCancellation(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
			Strict:  false,
			WaitMS:  5000,
		},
	})
	defer eng.Close()

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)
	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return nil
		}}, nil
	}

	ctxFind, cancelFind := context.WithCancel(context.Background())
	findErrCh := make(chan error, 1)
	go func() {
		_, err := eng.MaskJSONContext(ctxFind, "openai", []byte(`{"messages":[{"role":"user","content":"Hello Alice Smith"}]}`))
		findErrCh <- err
	}()
	<-started
	cancelFind()
	select {
	case err := <-findErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected MaskJSONContext to return context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for MaskJSONContext cancellation")
	}

	// DryRun must also abort immediately when parent context is canceled.
	ctxDry, cancelDry := context.WithCancel(context.Background())
	dryErrCh := make(chan error, 1)
	go func() {
		_, err := eng.PreviewWithOptions(ctxDry, PreviewRequest{
			Text: "Check Alice Smith",
			Mode: PreviewModeText,
		})
		dryErrCh <- err
	}()
	cancelDry()
	select {
	case err := <-dryErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected PreviewWithOptions to return context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for PreviewWithOptions cancellation")
	}

	if st := eng.ModelStatus(); st.PartialTimeouts != 0 || st.Behind {
		t.Fatalf("parent cancellation must not trip partial timeout or behind breaker: %+v", st)
	}
}

func TestDiskCacheCodecAndLabelSharing(t *testing.T) {
	lru := newTextLRU(10)
	want := make(map[[32]byte][]redact.Found)
	for i, text := range []string{"alpha", "beta", "gamma"} {
		k := sha256.Sum256([]byte(text))
		fs := []redact.Found{
			{Start: 0, End: 3 + i, Label: string([]byte("private_url")), Score: 0.5},
			{Start: 4, End: 8, Label: string([]byte("private_person")), Score: 1},
			{Start: 9, End: 12 + i, Label: string([]byte("private_url")), Score: 0.25},
		}
		want[k] = fs
		lru.put(k, fs)
	}
	emptyKey := sha256.Sum256([]byte("empty"))
	lru.put(emptyKey, nil)

	encoded := encodeDiskCache(lru.snapshotOldestFirst())
	decoded, err := decodeDiskCache(encoded)
	if err != nil {
		t.Fatalf("decodeDiskCache: %v", err)
	}
	if len(decoded) != 4 {
		t.Fatalf("got %d entries, want 4", len(decoded))
	}

	urlPtrs := make(map[*byte]bool)
	for _, entry := range decoded {
		if !reflect.DeepEqual(entry.fs, want[entry.k]) && !(len(entry.fs) == 0 && want[entry.k] == nil) {
			t.Fatalf("decoded spans mismatch: got=%v want=%v", entry.fs, want[entry.k])
		}
		for _, f := range entry.fs {
			if f.Label == "private_url" {
				urlPtrs[unsafe.StringData(f.Label)] = true
			}
		}
	}
	if len(urlPtrs) != 1 {
		t.Fatalf("expected shared string backing for private_url, got %d distinct allocations", len(urlPtrs))
	}

	if _, err := decodeDiskCache(append(slices.Clone(encoded), 0x00)); err == nil {
		t.Fatal("expected error for trailing bytes")
	}
	if _, err := decodeDiskCache(encoded[:len(encoded)-1]); err == nil {
		t.Fatal("expected error for truncated cache")
	}
}

type closingSpanFinder struct {
	fn      func(text string) []guard.Span
	onClose func()
	closes  atomic.Int32
}

func (f *closingSpanFinder) Find(text string) []guard.Span {
	if f.fn != nil {
		return f.fn(text)
	}
	return nil
}

func (f *closingSpanFinder) Close() {
	f.closes.Add(1)
	if f.onClose != nil {
		f.onClose()
	}
}

func TestModelLifecycleClosesEvictedAndRacedInstances(t *testing.T) {
	dir1 := writeMarkerModelDir(t)
	dir2 := writeMarkerModelDir(t)

	aliceSpans := func(text string) []guard.Span {
		if idx := strings.Index(text, "Alice Smith"); idx >= 0 {
			return []guard.Span{{Start: idx, End: idx + len("Alice Smith"), Label: "private_person", Score: 0.95}}
		}
		return nil
	}

	eng := New(&config.Config{
		Model: config.ModelConfig{
			Enabled:  true,
			Dir:      dir1,
			MinScore: 0.75,
			Strict:   true,
		},
	})

	var totalCloses atomic.Int32
	var instancesMu sync.Mutex
	var instances []*closingSpanFinder
	newFinder := func() *closingSpanFinder {
		f := &closingSpanFinder{
			fn: aliceSpans,
			onClose: func() {
				totalCloses.Add(1)
				// Acquire r.mu via ModelStatus to verify Close() never runs with r.mu held.
				_ = eng.ModelStatus()
			},
		}
		instancesMu.Lock()
		instances = append(instances, f)
		instancesMu.Unlock()
		return f
	}

	eng.model.loader = func(string) (spanFinder, error) {
		return newFinder(), nil
	}

	maskMsg := func(tag string) ([]byte, error) {
		req := []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":"%s Alice Smith"}]}`, tag))
		return eng.MaskJSON("claude", req)
	}

	// 1. Initial load and non-evicting reconfigure keep the instance open.
	if out, err := maskMsg("turn-1"); err != nil || strings.Contains(string(out), "Alice Smith") {
		t.Fatalf("turn-1 MaskJSON: out=%s err=%v", out, err)
	}
	if totalCloses.Load() != 0 || !eng.ModelStatus().Loaded {
		t.Fatalf("expected initial model loaded with 0 closes, closes=%d status=%+v", totalCloses.Load(), eng.ModelStatus())
	}

	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled:  true,
			Dir:      dir1,
			MinScore: 0.80,
			Strict:   true,
		},
	})
	if totalCloses.Load() != 0 || !eng.ModelStatus().Loaded {
		t.Fatalf("non-evicting update should preserve model: closes=%d", totalCloses.Load())
	}

	// 2. Directory change, backend change, and disable each close the evicted model once.
	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir2,
			Strict:  true,
		},
	})
	if totalCloses.Load() != 1 || instances[0].closes.Load() != 1 {
		t.Fatalf("expected dir1 model closed once on dir switch, got total=%d first=%d", totalCloses.Load(), instances[0].closes.Load())
	}
	if _, err := maskMsg("turn-2"); err != nil {
		t.Fatalf("turn-2 MaskJSON: %v", err)
	}

	// Direct HTTP swap in ensureModel also closes any prior loaded spanFinder.
	eng.model.mu.Lock()
	eng.model.cfg = config.ModelConfig{
		Enabled:  true,
		Provider: config.ModelProviderHTTP,
		Endpoint: "http://127.0.0.1:1/ner",
	}
	eng.model.mu.Unlock()
	if _, err := eng.model.ensureModel(eng.model.cfg); err != nil {
		t.Fatalf("ensureModel(http): %v", err)
	}
	if totalCloses.Load() != 2 || instances[1].closes.Load() != 1 {
		t.Fatalf("expected dir2 model closed on HTTP replacement, got total=%d second=%d", totalCloses.Load(), instances[1].closes.Load())
	}

	// Reload local dir1, then disable via Update and verify Close via Engine.Close.
	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir1,
			Strict:  true,
		},
	})
	if _, err := maskMsg("turn-3"); err != nil {
		t.Fatalf("turn-3 MaskJSON: %v", err)
	}
	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled: false,
			Dir:     dir1,
		},
	})
	if totalCloses.Load() != 3 || instances[2].closes.Load() != 1 || eng.ModelStatus().Loaded {
		t.Fatalf("expected model closed on disable, total=%d third=%d", totalCloses.Load(), instances[2].closes.Load())
	}

	eng.Update(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir1,
			Strict:  true,
		},
	})
	if _, err := maskMsg("turn-4"); err != nil {
		t.Fatalf("turn-4 MaskJSON: %v", err)
	}
	eng.Close()
	eng.Close()
	if totalCloses.Load() != 4 || instances[3].closes.Load() != 1 {
		t.Fatalf("expected Engine.Close to close active model exactly once, total=%d fourth=%d", totalCloses.Load(), instances[3].closes.Load())
	}

	// 3. Concurrent cold-start loads deduplicate and close the duplicate loser.
	engRace := New(&config.Config{
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir1,
			Strict:  true,
		},
	})
	defer engRace.Close()

	var raceLoads, raceCloses atomic.Int32
	bothEntered := make(chan struct{})
	releaseRace := make(chan struct{})
	var entered atomic.Int32
	engRace.model.loader = func(string) (spanFinder, error) {
		raceLoads.Add(1)
		if entered.Add(1) == 2 {
			close(bothEntered)
		}
		<-releaseRace
		return &closingSpanFinder{
			fn: aliceSpans,
			onClose: func() {
				raceCloses.Add(1)
				_ = engRace.ModelStatus()
			},
		}, nil
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":"concurrent-%d Alice Smith"}]}`, idx))
			out, err := engRace.MaskJSON("claude", req)
			if err == nil && strings.Contains(string(out), "Alice Smith") {
				err = fmt.Errorf("Alice Smith unmasked: %s", out)
			}
			errs[idx] = err
		}(i)
	}
	select {
	case <-bothEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for concurrent cold-start loaders")
	}
	close(releaseRace)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent caller %d failed: %v", i, err)
		}
	}
	if raceLoads.Load() != 2 || raceCloses.Load() != 1 {
		t.Fatalf("expected 2 concurrent loads and 1 immediate duplicate close, got loads=%d closes=%d", raceLoads.Load(), raceCloses.Load())
	}
	engRace.Close()
	if raceCloses.Load() != 2 {
		t.Fatalf("expected kept winner closed on shutdown, got closes=%d", raceCloses.Load())
	}

	// 4. Load finishing after concurrent disable or Close() immediately closes the stale instance.
	for _, action := range []string{"disable", "close"} {
		t.Run("stale_inflight_load_on_"+action, func(t *testing.T) {
			engStale := New(&config.Config{
				Model: config.ModelConfig{
					Enabled: true,
					Dir:     dir1,
					Strict:  true,
				},
			})
			defer engStale.Close()

			loadStarted := make(chan struct{})
			releaseLoad := make(chan struct{})
			var staleCloses atomic.Int32
			engStale.model.loader = func(string) (spanFinder, error) {
				close(loadStarted)
				<-releaseLoad
				return &closingSpanFinder{
					fn: aliceSpans,
					onClose: func() {
						staleCloses.Add(1)
						_ = engStale.ModelStatus()
					},
				}, nil
			}

			errCh := make(chan error, 1)
			go func() {
				_, err := engStale.MaskJSON("claude", []byte(`{"messages":[{"role":"user","content":"stale Alice Smith"}]}`))
				errCh <- err
			}()

			select {
			case <-loadStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for loader start")
			}

			if action == "disable" {
				engStale.Update(&config.Config{
					Model: config.ModelConfig{
						Enabled: false,
						Dir:     dir1,
					},
				})
			} else {
				engStale.Close()
			}
			close(releaseLoad)

			if err := <-errCh; !errors.Is(err, ErrModelUnavailable) {
				t.Fatalf("expected ErrModelUnavailable after concurrent %s, got %v", action, err)
			}
			if staleCloses.Load() != 1 || engStale.ModelStatus().Loaded {
				t.Fatalf("expected stale loaded model closed immediately (closes=%d, loaded=%v)", staleCloses.Load(), engStale.ModelStatus().Loaded)
			}
		})
	}
}

func TestTextSumMatchesSHA256AndHashesInPlace(t *testing.T) {
	for _, s := range []string{"", "Alice", "hello world\x00日本語"} {
		if got, want := textSum(s), sha256.Sum256([]byte(s)); got != want {
			t.Fatalf("textSum(%q) = %x, want %x", s, got, want)
		}
	}

	dir := writeMarkerModelDir(t)
	runner := newModelRunner(config.ModelConfig{Enabled: true, Dir: dir})
	defer runner.Close()
	runner.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			idx := strings.Index(text, "Alice")
			if idx < 0 {
				return nil
			}
			return []guard.Span{{Start: idx, End: idx + len("Alice"), Label: "private_person", Score: 0.95}}
		}}, nil
	}

	texts := make([]string, 0, 20)
	for i := range 20 {
		texts = append(texts, fmt.Sprintf("turn %c Alice %s", 'A'+i%26, strings.Repeat("words go here ", 1000)))
	}
	want, err := runner.Find(context.Background(), runner.cfg, texts)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	got, miss := runner.known(texts)
	if len(miss) != 0 {
		t.Fatalf("expected 0 misses after priming cache, got %d", len(miss))
	}
	for i := range want {
		if len(got[i]) != len(want[i]) || len(got[i]) == 0 {
			t.Fatalf("text %d: got=%v want=%v", i, got[i], want[i])
		}
	}
}
