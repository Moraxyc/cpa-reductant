package adapter

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestManagementStatusAndPreview(t *testing.T) {
	host := newFakeHost(nil)
	p := NewPlugin(engine.New(nil), host)
	regResp, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("words: [SYNTHETIC-MGMT-SECRET]\nactions:\n  EMAIL: warn\n"),
	}))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	caps := regResp.(map[string]any)["capabilities"].(map[string]any)
	if caps["management_api"] != true {
		t.Fatalf("expected management_api=true capability, got %#v", caps)
	}

	routesResp, err := p.Dispatch(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatalf("management.register: %v", err)
	}
	mgmtReg := routesResp.(pluginapi.ManagementRegistrationResponse)
	if len(mgmtReg.Routes) != 9 || len(mgmtReg.Resources) != 1 {
		t.Fatalf("expected 9 authenticated management routes and 1 resource portal route, got routes=%#v resources=%#v", mgmtReg.Routes, mgmtReg.Resources)
	}
	for _, r := range mgmtReg.Routes {
		if r.Menu != "" {
			t.Fatalf("expected no unauthenticated Menu on management routes, got %#v", r)
		}
	}
	if mgmtReg.Resources[0].Path != "/ui" || mgmtReg.Resources[0].Menu == "" {
		t.Fatalf("unexpected resource menu entry: %#v", mgmtReg.Resources[0])
	}

	// Trigger one mask + restore so stats, dimensions, and recent events are populated.
	masked, err := p.engine.MaskRequest(t.Context(), engine.RequestMeta{
		Route:    "claude-sonnet-test",
		Protocol: config.ProtocolClaude,
		Model:    "claude-sonnet-test",
	}, []byte(`{"text":"secret SYNTHETIC-MGMT-SECRET and mail bob@acme.io"}`))
	if err != nil {
		t.Fatalf("MaskRequest: %v", err)
	}
	if _, n := p.engine.RestoreResponseWithMeta(engine.RequestMeta{
		Protocol: config.ProtocolClaude,
		Model:    "claude-sonnet-test",
	}, "application/json", masked); n != 1 {
		t.Fatalf("expected 1 restored placeholder, got %d", n)
	}

	previewRespRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/cpa-reductant/preview",
		Body:   []byte(`{"text":"SYNTHETIC-MGMT-SECRET"}`),
	}))
	if err != nil {
		t.Fatalf("management preview: %v", err)
	}
	previewResp := previewRespRaw.(pluginapi.ManagementResponse)
	if previewResp.StatusCode != http.StatusOK {
		t.Fatalf("preview status = %d, body=%s", previewResp.StatusCode, previewResp.Body)
	}
	var previewBody engine.PreviewResult
	if err := json.Unmarshal(previewResp.Body, &previewBody); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if strings.Contains(previewBody.Masked, "SYNTHETIC-MGMT-SECRET") || len(previewBody.Hits) != 1 {
		t.Fatalf("unexpected preview body: %+v", previewBody)
	}

	statusRespRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/cpa-reductant/status",
	}))
	if err != nil {
		t.Fatalf("management status: %v", err)
	}
	statusResp := statusRespRaw.(pluginapi.ManagementResponse)
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("status code = %d, body=%s", statusResp.StatusCode, statusResp.Body)
	}
	var st engine.Status
	if err := json.Unmarshal(statusResp.Body, &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.Policy.WordsCount != 1 || st.Stats.RequestsTotal != 1 || st.Stats.HitsWarned != 1 || st.Stats.PlaceholdersRestored != 1 || len(st.RecentEvents) != 2 {
		t.Fatalf("unexpected management status: %+v", st)
	}

	// Machine status supports ?events=0 to omit event feed.
	compactRespRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/cpa-reductant/status",
		Query:  url.Values{"events": {"0"}},
	}))
	if err != nil {
		t.Fatalf("management compact status: %v", err)
	}
	var compactSt engine.Status
	if err := json.Unmarshal(compactRespRaw.(pluginapi.ManagementResponse).Body, &compactSt); err != nil {
		t.Fatalf("decode compact status: %v", err)
	}
	if len(compactSt.RecentEvents) != 0 {
		t.Fatalf("expected 0 events with ?events=0, got %d", len(compactSt.RecentEvents))
	}

	// Resource UI portal loads without leaking any runtime status, model names, or secrets.
	portalRespRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/cpa-reductant/ui",
	}))
	if err != nil {
		t.Fatalf("resource ui portal: %v", err)
	}
	portalResp := portalRespRaw.(pluginapi.ManagementResponse)
	if portalResp.StatusCode != http.StatusOK || !strings.Contains(portalResp.Headers.Get("Content-Type"), "text/html") {
		t.Fatalf("expected 200 text/html for resource portal, got status=%d headers=%v", portalResp.StatusCode, portalResp.Headers)
	}
	portalBody := string(portalResp.Body)
	if !strings.Contains(portalBody, "auth-form") || !strings.Contains(portalBody, "/v0/management/cpa-reductant/status") || !strings.Contains(portalBody, "body.embedded") {
		t.Fatalf("expected login form, status API endpoint, and embedded layout rule in:\n%s", portalBody)
	}
	for _, want := range []string{`data-fold="model"`, `data-fold="kinds"`, `data-fold="finders"`, `data-fold="protocols"`, `data-fold="models"`, `data-fold="events"`, `data-fold="capture"`, `data-fold="preview"`, `fold-btn`, `initCardFolds`} {
		if !strings.Contains(portalBody, want) {
			t.Fatalf("resource portal missing collapsible section marker %q", want)
		}
	}
	for _, forbidden := range []string{"claude-sonnet-test", "SYNTHETIC-MGMT-SECRET", "bob@acme.io", "TERM_"} {
		if strings.Contains(portalBody, forbidden) {
			t.Fatalf("resource portal must not leak runtime/config data %q", forbidden)
		}
	}

	// Visual HTML dashboard works via ?format=html, Accept: text/html, and /ui without leaking plaintext.
	for _, req := range []pluginapi.ManagementRequest{
		{Method: http.MethodGet, Path: "/v0/management/cpa-reductant/status", Query: url.Values{"format": {"html"}}},
		{Method: http.MethodGet, Path: "/v0/management/cpa-reductant/status", Headers: http.Header{"Accept": {"text/html"}}},
		{Method: http.MethodGet, Path: "/v0/management/cpa-reductant/ui", Query: url.Values{"action": {"mask"}}},
	} {
		htmlRespRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, req))
		if err != nil {
			t.Fatalf("management HTML %s: %v", req.Path, err)
		}
		htmlResp := htmlRespRaw.(pluginapi.ManagementResponse)
		if htmlResp.StatusCode != http.StatusOK || !strings.Contains(htmlResp.Headers.Get("Content-Type"), "text/html") {
			t.Fatalf("expected 200 text/html for %s, got status=%d headers=%v", req.Path, htmlResp.StatusCode, htmlResp.Headers)
		}
		htmlBody := string(htmlResp.Body)
		if !strings.Contains(htmlBody, "claude-sonnet-test") || !strings.Contains(htmlBody, "TERM") {
			t.Fatalf("expected dashboard HTML to contain model and kind metrics:\n%s", htmlBody)
		}
		for _, want := range []string{`data-fold="events"`, `data-fold="capture"`, `data-fold="preview"`, `fold-btn`, `initCardFolds`} {
			if !strings.Contains(htmlBody, want) {
				t.Fatalf("dashboard HTML missing collapsible section marker %q", want)
			}
		}
		if strings.Contains(htmlBody, "SYNTHETIC-MGMT-SECRET") || strings.Contains(htmlBody, "bob@acme.io") {
			t.Fatalf("dashboard HTML must never leak plaintext secrets or warned emails")
		}
	}

	badReqRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/cpa-reductant/preview",
		Body:   []byte(`{bad`),
	}))
	if err != nil {
		t.Fatalf("management bad preview: %v", err)
	}
	if badReqRaw.(pluginapi.ManagementResponse).StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad preview JSON, got %#v", badReqRaw)
	}

	notFoundRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/cpa-reductant/unknown",
	}))
	if err != nil {
		t.Fatalf("management unknown route: %v", err)
	}
	if notFoundRaw.(pluginapi.ManagementResponse).StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown route, got %#v", notFoundRaw)
	}
}

func TestDebugCaptureManagementAndStreamCorrelation(t *testing.T) {
	term := "SYNTHETIC-DEBUG-CAPTURE-TERM"
	streamChunks := []pluginapi.HostModelStreamReadResponse{}
	chunkIdx := 0

	var host *fakeHost
	host = newFakeHost(func(method string, payload []byte, reply any) error {
		switch method {
		case pluginabi.MethodHostModelExecute:
			var req pluginapi.HostModelExecutionRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				return err
			}
			var body map[string]any
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return err
			}
			msg := body["messages"].([]any)[0].(map[string]any)["content"].(string)
			resp := pluginapi.HostModelExecutionResponse{
				Headers: http.Header{"Content-Type": {"application/json"}},
				Body:    mustJSON(t, map[string]any{"echo": msg}),
			}
			return json.Unmarshal(mustJSON(t, resp), reply)
		case pluginabi.MethodHostModelExecuteStream:
			var req pluginapi.HostModelExecutionRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				return err
			}
			var body map[string]any
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return err
			}
			msg := body["messages"].([]any)[0].(map[string]any)["content"].(string)
			streamChunks = []pluginapi.HostModelStreamReadResponse{
				{Payload: []byte("data: {\"delta\":" + string(mustJSON(t, msg)) + "}\n\n")},
				{Done: true},
			}
			chunkIdx = 0
			return json.Unmarshal(mustJSON(t, pluginapi.HostModelStreamResponse{
				StreamID: "up-cap-1",
				Headers:  http.Header{"Content-Type": {"text/event-stream"}},
			}), reply)
		case pluginabi.MethodHostModelStreamRead:
			if chunkIdx >= len(streamChunks) {
				return json.Unmarshal(mustJSON(t, pluginapi.HostModelStreamReadResponse{Done: true}), reply)
			}
			c := streamChunks[chunkIdx]
			chunkIdx++
			return json.Unmarshal(mustJSON(t, c), reply)
		case pluginabi.MethodHostStreamEmit, pluginabi.MethodHostStreamClose, pluginabi.MethodHostModelStreamClose:
			return nil
		default:
			t.Fatalf("unexpected host method %s", method)
		}
		return nil
	})

	p := NewPlugin(engine.New(nil), host)
	defer p.Shutdown()

	if _, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("words:\n  - " + term + "\n"),
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Enable debug capture via POST.
	enableRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/cpa-reductant/debug/capture",
		Body:   []byte(`{"enabled":true,"ttl_seconds":120}`),
	}))
	if err != nil {
		t.Fatalf("enable debug capture: %v", err)
	}
	enableResp := enableRaw.(pluginapi.ManagementResponse)
	if enableResp.StatusCode != http.StatusOK || enableResp.Headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected enable response: status=%d headers=%v body=%s", enableResp.StatusCode, enableResp.Headers, enableResp.Body)
	}

	// 1. Non-stream execute.
	execRaw, err := p.Dispatch(pluginabi.MethodExecutorExecute, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:        "claude-sonnet-test",
			SourceFormat: config.ProtocolClaude,
			Format:       config.ProtocolClaude,
			Payload:      mustJSON(t, map[string]any{"messages": []map[string]string{{"role": "user", "content": "secret " + term}}}),
		},
	}))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(string(execRaw.(pluginapi.ExecutorResponse).Payload), term) {
		t.Fatalf("expected restored non-stream response, got %s", execRaw.(pluginapi.ExecutorResponse).Payload)
	}

	// 2. Stream execute.
	if _, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:        "gpt-chat-test",
			SourceFormat: config.ProtocolOpenAI,
			Format:       config.ProtocolOpenAI,
			Payload:      mustJSON(t, map[string]any{"stream": true, "messages": []map[string]string{{"role": "user", "content": "stream " + term}}}),
		},
		StreamID: "out-1",
	})); err != nil {
		t.Fatalf("execute stream: %v", err)
	}
	select {
	case <-host.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream close")
	}
	// Give defer RecordStreamCapture a brief moment to complete after HostStreamClose if needed.
	var snap engine.DebugCaptureSnapshot
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		getRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
			Method: http.MethodGet,
			Path:   "/v0/management/cpa-reductant/debug/capture",
		}))
		if err != nil {
			t.Fatalf("get debug capture: %v", err)
		}
		if err := json.Unmarshal(getRaw.(pluginapi.ManagementResponse).Body, &snap); err != nil {
			t.Fatalf("decode capture snapshot: %v", err)
		}
		if len(snap.Entries) == 2 && snap.Entries[0].RestoredResponse != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !snap.Enabled || len(snap.Entries) != 2 {
		t.Fatalf("expected 2 captured entries while enabled, got %+v", snap)
	}
	streamEntry := snap.Entries[0]
	unaryEntry := snap.Entries[1]
	if !streamEntry.Stream || streamEntry.Status != "done" || streamEntry.RestoredCount != 1 || !strings.Contains(streamEntry.RestoredResponse, term) || strings.Contains(streamEntry.UpstreamResponse, term) {
		t.Fatalf("unexpected stream capture entry: %+v", streamEntry)
	}
	if unaryEntry.Stream || unaryEntry.Status != "done" || unaryEntry.RestoredCount != 1 || !strings.Contains(unaryEntry.RawRequest, term) || strings.Contains(unaryEntry.MaskedRequest, term) || !strings.Contains(unaryEntry.RestoredResponse, term) {
		t.Fatalf("unexpected unary capture entry: %+v", unaryEntry)
	}
	if len(unaryEntry.Replacements) != 1 || unaryEntry.Replacements[0].Original != term {
		t.Fatalf("expected original plaintext in unary replacements, got %+v", unaryEntry.Replacements)
	}

	// Disable and clear.
	disableRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/cpa-reductant/debug/capture",
		Body:   []byte(`{"enabled":false}`),
	}))
	if err != nil {
		t.Fatalf("disable debug capture: %v", err)
	}
	var disabledSnap engine.DebugCaptureSnapshot
	_ = json.Unmarshal(disableRaw.(pluginapi.ManagementResponse).Body, &disabledSnap)
	if disabledSnap.Enabled || len(disabledSnap.Entries) != 2 {
		t.Fatalf("expected disabled snapshot to keep entries until cleared, got %+v", disabledSnap)
	}

	clearRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodDelete,
		Path:   "/v0/management/cpa-reductant/debug/capture",
	}))
	if err != nil {
		t.Fatalf("clear debug capture: %v", err)
	}
	var clearedSnap engine.DebugCaptureSnapshot
	_ = json.Unmarshal(clearRaw.(pluginapi.ManagementResponse).Body, &clearedSnap)
	if len(clearedSnap.Entries) != 0 {
		t.Fatalf("expected 0 entries after DELETE, got %+v", clearedSnap)
	}

	badRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/cpa-reductant/debug/capture",
		Body:   []byte(`{"enabled":true,"ttl_seconds":-5}`),
	}))
	if err != nil {
		t.Fatalf("bad debug capture post: %v", err)
	}
	if badRaw.(pluginapi.ManagementResponse).StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on negative ttl_seconds, got %#v", badRaw)
	}
}

func TestDebugCaptureStreamingInProgressVisible(t *testing.T) {
	term := "SYNTHETIC-STREAM-PROGRESS-TERM"
	firstChunkSent := make(chan struct{})
	releaseSecondChunk := make(chan struct{})
	readCount := 0
	var placeholder string

	host := newFakeHost(func(method string, payload []byte, reply any) error {
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			var req pluginapi.HostModelExecutionRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				return err
			}
			var body map[string]any
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return err
			}
			placeholder = body["messages"].([]any)[0].(map[string]any)["content"].(string)
			return json.Unmarshal(mustJSON(t, pluginapi.HostModelStreamResponse{
				StreamID: "up-prog-1",
				Headers:  http.Header{"Content-Type": {"text/event-stream"}},
			}), reply)
		case pluginabi.MethodHostModelStreamRead:
			readCount++
			switch readCount {
			case 1:
				return json.Unmarshal(mustJSON(t, pluginapi.HostModelStreamReadResponse{
					Payload: []byte("data: {\"delta\":" + string(mustJSON(t, placeholder)) + "}\n\n"),
				}), reply)
			case 2:
				close(firstChunkSent)
				<-releaseSecondChunk
				return json.Unmarshal(mustJSON(t, pluginapi.HostModelStreamReadResponse{
					Payload: []byte("data: {\"delta\":\"tail\"}\n\n"),
					Done:    true,
				}), reply)
			default:
				return json.Unmarshal(mustJSON(t, pluginapi.HostModelStreamReadResponse{Done: true}), reply)
			}
		case pluginabi.MethodHostStreamEmit, pluginabi.MethodHostStreamClose, pluginabi.MethodHostModelStreamClose:
			return nil
		default:
			t.Fatalf("unexpected host method %s", method)
		}
		return nil
	})

	p := NewPlugin(engine.New(nil), host)
	defer p.Shutdown()
	if _, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("words:\n  - " + term + "\n"),
	})); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/cpa-reductant/debug/capture",
		Body:   []byte(`{"enabled":true,"ttl_seconds":120}`),
	})); err != nil {
		t.Fatalf("enable debug capture: %v", err)
	}

	if _, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:        "gpt-chat-test",
			SourceFormat: config.ProtocolOpenAI,
			Format:       config.ProtocolOpenAI,
			Payload:      mustJSON(t, map[string]any{"stream": true, "messages": []map[string]string{{"role": "user", "content": term}}}),
		},
		StreamID: "out-1",
	})); err != nil {
		t.Fatalf("execute stream: %v", err)
	}

	<-firstChunkSent
	// Poll briefly to observe mid-stream progress before the second chunk is released.
	var midSnap engine.DebugCaptureSnapshot
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		getRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
			Method: http.MethodGet,
			Path:   "/v0/management/cpa-reductant/debug/capture",
		}))
		if err != nil {
			t.Fatalf("get mid-stream debug capture: %v", err)
		}
		if err := json.Unmarshal(getRaw.(pluginapi.ManagementResponse).Body, &midSnap); err != nil {
			t.Fatalf("decode mid-stream snapshot: %v", err)
		}
		if len(midSnap.Entries) == 1 && midSnap.Entries[0].RestoredResponse != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(midSnap.Entries) != 1 || midSnap.Entries[0].Status != "streaming" || !strings.Contains(midSnap.Entries[0].RestoredResponse, term) || midSnap.Entries[0].RestoredCount != 1 {
		close(releaseSecondChunk)
		t.Fatalf("expected streaming mid-flight capture with restored chunk 1, got %+v", midSnap)
	}

	close(releaseSecondChunk)
	select {
	case <-host.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream close")
	}

	getRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/cpa-reductant/debug/capture",
	}))
	if err != nil {
		t.Fatalf("get final debug capture: %v", err)
	}
	var finalSnap engine.DebugCaptureSnapshot
	if err := json.Unmarshal(getRaw.(pluginapi.ManagementResponse).Body, &finalSnap); err != nil {
		t.Fatalf("decode final snapshot: %v", err)
	}
	if len(finalSnap.Entries) != 1 || finalSnap.Entries[0].Status != "done" || !strings.Contains(finalSnap.Entries[0].RestoredResponse, "tail") {
		t.Fatalf("expected final done capture with tail chunk, got %+v", finalSnap)
	}
}

func TestManagementImagesDownloadRoute(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"det.onnx", "rec.onnx", "rec.yml"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := NewPlugin(engine.New(&config.Config{Images: config.ImagesConfig{Dir: dir}}), newFakeHost(nil))
	defer p.Shutdown()
	for _, tc := range []struct {
		body string
		want int
	}{{"", 200}, {`{"mirror":"ftp://example.org"}`, 400}, {`{`, 400}} {
		raw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{Method: http.MethodPost, Path: "/v0/management" + managementImagesDownloadPath, Body: []byte(tc.body)}))
		if err != nil {
			t.Fatal(err)
		}
		resp := raw.(pluginapi.ManagementResponse)
		if resp.StatusCode != tc.want || resp.Headers.Get("Cache-Control") != "no-store" {
			t.Fatalf("response=%+v", resp)
		}
		if tc.want == 200 {
			var st engine.ImagesStatus
			if err := json.Unmarshal(resp.Body, &st); err != nil {
				t.Fatal(err)
			}
			if !st.Installed || st.Downloading || st.Layout != "flat" || st.Enabled || st.PPOCRName != "PP-OCRv6" {
				t.Fatalf("status=%+v", st)
			}
		}
	}
}

func TestManagementModelDownloadRoute(t *testing.T) {
	modelDir := t.TempDir()
	for _, name := range []string{"model_int8.onnx", "model_int8.onnx_data", "tokenizer.json"} {
		if err := os.WriteFile(filepath.Join(modelDir, name), []byte("stub"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	host := newFakeHost(nil)
	p := NewPlugin(engine.New(nil), host)
	defer p.Shutdown()

	if _, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("model:\n  enabled: true\n  dir: " + modelDir + "\n"),
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Portal HTML references model download endpoint without leaking modelDir.
	portalRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/cpa-reductant/ui",
	}))
	if err != nil {
		t.Fatalf("portal: %v", err)
	}
	portalBody := string(portalRaw.(pluginapi.ManagementResponse).Body)
	if !strings.Contains(portalBody, "/v0/management/cpa-reductant/model/download") || strings.Contains(portalBody, modelDir) {
		t.Fatalf("portal must reference model download endpoint and must not leak modelDir")
	}

	// Download route succeeds cleanly when weights are already present.
	dlRaw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/cpa-reductant/model/download",
	}))
	if err != nil {
		t.Fatalf("post model download: %v", err)
	}
	dlResp := dlRaw.(pluginapi.ManagementResponse)
	if dlResp.StatusCode != http.StatusOK || dlResp.Headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected 200 no-store on model download, got status=%d headers=%v", dlResp.StatusCode, dlResp.Headers)
	}
	var st engine.ModelStatus
	if err := json.Unmarshal(dlResp.Body, &st); err != nil {
		t.Fatalf("decode model status: %v", err)
	}
	if !st.Enabled || !st.AutoDownload || !st.Installed || st.Layout != "flat" {
		t.Fatalf("unexpected model status: %+v", st)
	}
}

func TestManagementMetricsRoute(t *testing.T) {
	p := NewPlugin(engine.New(nil), &fakeHost{})
	defer p.Shutdown()

	raw, err := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/cpa-reductant/metrics",
	}))
	if err != nil {
		t.Fatalf("metrics route: %v", err)
	}
	resp := raw.(pluginapi.ManagementResponse)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Headers.Get("Content-Type"); ct != engine.PrometheusContentType {
		t.Fatalf("Content-Type = %q, want %q", ct, engine.PrometheusContentType)
	}
	if !strings.Contains(string(resp.Body), "cpa_reductant_requests_total 0") {
		t.Fatalf("unexpected metrics body: %s", resp.Body)
	}
}
