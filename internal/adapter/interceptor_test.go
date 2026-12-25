package adapter

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"github.com/yetone/magpie/pkg/imgmask"
	"image"
	"image/png"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const adapterOCRTerm = "syntheticAdapterImageTerm"

type adapterOCRReader struct{}

func (adapterOCRReader) Name() string { return "test OCR" }
func (adapterOCRReader) Read(*image.RGBA) ([]imgmask.Line, error) {
	return []imgmask.Line{{{Text: adapterOCRTerm, Box: image.Rect(2, 2, 200, 26)}}}, nil
}

func adapterImageBody(t *testing.T, data string) []byte {
	t.Helper()
	return []byte(`{"model":"vision","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}]}]}`)
}

func adapterPNG(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 220, 30))); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func adapterImageCases(t *testing.T) []struct {
	name   string
	strict bool
	reader imgmask.Engine
	data   string
	status int
	code   string
} {
	return []struct {
		name   string
		strict bool
		reader imgmask.Engine
		data   string
		status int
		code   string
	}{
		{"masked", true, adapterOCRReader{}, adapterPNG(t), 0, ""},
		{"passthrough", false, nil, "broken", 0, ""},
		{"no reader", true, nil, "broken", 503, pluginabi.ErrorCodeRequestScoped},
		{"unread", true, adapterOCRReader{}, "broken", 400, "image_redaction_unread"},
	}
}

func adapterImageConfig(t *testing.T, strict bool) *config.Config {
	no := false
	return &config.Config{Words: []string{adapterOCRTerm}, Images: config.ImagesConfig{Enabled: true, Strict: strict, AutoDownload: &no, Dir: t.TempDir()}}
}

func TestInterceptorImageOCR(t *testing.T) {
	for _, tc := range adapterImageCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(imgmask.SetEngine(tc.reader))
			e := engine.New(adapterImageConfig(t, tc.strict))
			p := NewPlugin(e, newFakeHost(nil))
			defer p.Shutdown()
			body := adapterImageBody(t, tc.data)
			raw, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{RequestInterceptRequest: pluginapi.RequestInterceptRequest{
				RequestID: "image-request", SourceFormat: config.ProtocolOpenAI, Model: "vision", RequestedModel: "vision", Body: body, Metadata: map[string]any{requestPathMetadataKey: "/v1/chat/completions"},
			}}))
			if err != nil {
				t.Fatal(err)
			}
			before := raw.(pluginapi.RequestInterceptResponse)
			if tc.status != 0 {
				if !before.Terminate || before.StatusCode != tc.status || !bytes.Contains(before.ResponseBody, []byte(tc.code)) {
					t.Fatalf("response=%+v", before)
				}
				return
			}
			if before.Terminate {
				t.Fatalf("response=%+v", before)
			}
			if tc.reader == nil {
				if len(before.Body) > 0 && !bytes.Equal(body, before.Body) {
					t.Fatal("unread image changed")
				}
				return
			}
			if len(before.Body) == 0 || bytes.Contains(before.Body, []byte(tc.data)) {
				t.Fatal("image not masked")
			}
			hit := e.Status().RecentEvents[0].Hits[0]
			raw, err = p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
				Kind: pluginapi.ResponseInterceptKindExecution, RequestID: "image-request", SourceFormat: config.ProtocolOpenAI, Model: "vision", ResponseHeaders: http.Header{"Content-Type": {"application/json"}}, Body: mustJSON(t, map[string]string{"text": hit.Placeholder}),
			}}))
			if err != nil {
				t.Fatal(err)
			}
			if out := raw.(pluginapi.ResponseInterceptResponse).Body; !bytes.Contains(out, []byte(adapterOCRTerm)) {
				t.Fatalf("not restored: %s", out)
			}
		})
	}
}

func TestInterceptorFallbackCountTokensGeminiAndNoOps(t *testing.T) {
	term := "SYNTHETIC-INTERCEPT-TERM"
	host := newFakeHost(nil)
	p := NewPlugin(engine.New(nil), host)
	defer p.Shutdown()

	if _, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("models: [claude-sonnet-test, gemini-2.5-flash, agents/test-agent]\nwords: [" + term + "]\n"),
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	// 1. Streaming model_router request must be a no-op in interceptor hooks.
	noopBefore, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-routed-stream",
			SourceFormat:   config.ProtocolClaude,
			Model:          "claude-sonnet-test",
			RequestedModel: "claude-sonnet-test",
			Stream:         true,
			Body:           mustJSON(t, map[string]any{"model": "claude-sonnet-test", "stream": true, "messages": []any{map[string]any{"role": "user", "content": term}}}),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1/messages"},
		},
	}))
	if err != nil {
		t.Fatalf("noop intercept before: %v", err)
	}
	if resp := noopBefore.(pluginapi.RequestInterceptResponse); resp.Terminate || len(resp.Body) != 0 {
		t.Fatalf("expected routed stream request to be a no-op in intercept_before, got %+v", resp)
	}
	if p.getSession("req-routed-stream") != nil {
		t.Fatal("expected no interceptor session for routed stream request")
	}

	// 1b. Non-streaming Claude and Responses compaction requests are handled natively via interceptors.
	beforeClaude, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-claude-nonstream",
			SourceFormat:   config.ProtocolClaude,
			Model:          "claude-sonnet-test",
			RequestedModel: "claude-sonnet-test",
			Stream:         false,
			Body:           mustJSON(t, map[string]any{"model": "claude-sonnet-test", "messages": []any{map[string]any{"role": "user", "content": term}}}),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1/messages"},
		},
	}))
	if err != nil {
		t.Fatalf("claude non-stream intercept before: %v", err)
	}
	maskedClaude := beforeClaude.(pluginapi.RequestInterceptResponse)
	if maskedClaude.Terminate || len(maskedClaude.Body) == 0 || strings.Contains(string(maskedClaude.Body), term) {
		t.Fatalf("expected masked claude non-stream body, got %+v", maskedClaude)
	}
	var claudeMap map[string]any
	if err := json.Unmarshal(maskedClaude.Body, &claudeMap); err != nil {
		t.Fatalf("decode masked claude: %v", err)
	}
	claudePlaceholder := claudeMap["messages"].([]any)[0].(map[string]any)["content"].(string)
	afterClaude, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindExecution,
			RequestID:       "req-claude-nonstream",
			SourceFormat:    config.ProtocolClaude,
			Model:           "claude-sonnet-test",
			RequestedModel:  "claude-sonnet-test",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body:            mustJSON(t, map[string]any{"content": []any{map[string]any{"type": "text", "text": claudePlaceholder}}}),
		},
	}))
	if err != nil {
		t.Fatalf("claude non-stream intercept after: %v", err)
	}
	if !strings.Contains(string(afterClaude.(pluginapi.ResponseInterceptResponse).Body), term) {
		t.Fatalf("expected restored claude non-stream response with %q, got %s", term, afterClaude.(pluginapi.ResponseInterceptResponse).Body)
	}

	beforeCompact, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-responses-compact",
			SourceFormat:   config.ProtocolOpenAIResponse,
			Model:          "claude-sonnet-test",
			RequestedModel: "claude-sonnet-test",
			Stream:         false,
			Body:           mustJSON(t, map[string]any{"model": "claude-sonnet-test", "input": term}),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1/responses/compact"},
		},
	}))
	if err != nil {
		t.Fatalf("responses compact intercept before: %v", err)
	}
	maskedCompact := beforeCompact.(pluginapi.RequestInterceptResponse)
	if maskedCompact.Terminate || len(maskedCompact.Body) == 0 || strings.Contains(string(maskedCompact.Body), term) {
		t.Fatalf("expected masked responses compact body, got %+v", maskedCompact)
	}
	var compactMap map[string]any
	if err := json.Unmarshal(maskedCompact.Body, &compactMap); err != nil {
		t.Fatalf("decode masked compact: %v", err)
	}
	compactPlaceholder := compactMap["input"].(string)
	afterCompact, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindExecution,
			RequestID:       "req-responses-compact",
			SourceFormat:    config.ProtocolOpenAIResponse,
			Model:           "claude-sonnet-test",
			RequestedModel:  "claude-sonnet-test",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body:            mustJSON(t, map[string]any{"object": "response.compaction", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": compactPlaceholder}}}}}),
		},
	}))
	if err != nil {
		t.Fatalf("responses compact intercept after: %v", err)
	}
	if !strings.Contains(string(afterCompact.(pluginapi.ResponseInterceptResponse).Body), term) {
		t.Fatalf("expected restored compact response with %q, got %s", term, afterCompact.(pluginapi.ResponseInterceptResponse).Body)
	}

	// 2. model_list response must be a no-op.
	modelListResp, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:         pluginapi.ResponseInterceptKindModelList,
			RequestID:    "req-models",
			SourceFormat: config.ProtocolOpenAI,
			Body:         []byte(`{"data":[]}`),
		},
	}))
	if err != nil || len(modelListResp.(pluginapi.ResponseInterceptResponse).Body) != 0 {
		t.Fatalf("expected model_list to be untouched, got %#v err=%v", modelListResp, err)
	}

	// 3. Claude /v1/messages/count_tokens is masked before auth and cleaned up on response.
	beforeCount, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-claude-count",
			SourceFormat:   config.ProtocolClaude,
			Model:          "claude-sonnet-test",
			RequestedModel: "claude-sonnet-test",
			Body:           mustJSON(t, map[string]any{"model": "claude-sonnet-test", "messages": []any{map[string]any{"role": "user", "content": term}}}),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1/messages/count_tokens"},
		},
	}))
	if err != nil {
		t.Fatalf("claude count intercept before: %v", err)
	}
	maskedCount := beforeCount.(pluginapi.RequestInterceptResponse)
	if maskedCount.Terminate || len(maskedCount.Body) == 0 || strings.Contains(string(maskedCount.Body), term) {
		t.Fatalf("expected masked claude count_tokens body without %q, got %s", term, maskedCount.Body)
	}
	afterCount, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindCountTokens,
			RequestID:       "req-claude-count",
			SourceFormat:    config.ProtocolClaude,
			Model:           "claude-sonnet-test",
			RequestedModel:  "claude-sonnet-test",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body:            []byte(`{"input_tokens":42}`),
		},
	}))
	if err != nil {
		t.Fatalf("claude count intercept after: %v", err)
	}
	if len(afterCount.(pluginapi.ResponseInterceptResponse).Body) != 0 {
		t.Fatalf("expected unchanged count_tokens response body, got %s", afterCount.(pluginapi.ResponseInterceptResponse).Body)
	}
	if p.getSession("req-claude-count") != nil {
		t.Fatal("expected session popped after response_intercept_after")
	}

	// 4. Gemini non-stream generateContent (and countTokens) masked & restored.
	beforeGem, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-gemini-nonstream",
			SourceFormat:   config.ProtocolGemini,
			Model:          "gemini-2.5-flash",
			RequestedModel: "gemini-2.5-flash",
			Stream:         false,
			Body:           mustJSON(t, map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": term}}}}}),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1beta/models/*action"},
		},
	}))
	if err != nil {
		t.Fatalf("gemini intercept before: %v", err)
	}
	maskedGem := string(beforeGem.(pluginapi.RequestInterceptResponse).Body)
	if strings.Contains(maskedGem, term) {
		t.Fatalf("expected masked gemini body, got %s", maskedGem)
	}
	var gemMap map[string]any
	if err := json.Unmarshal([]byte(maskedGem), &gemMap); err != nil {
		t.Fatalf("decode masked gemini: %v", err)
	}
	placeholder := gemMap["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)

	afterGem, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindExecution,
			RequestID:       "req-gemini-nonstream",
			SourceFormat:    config.ProtocolGemini,
			Model:           "gemini-2.5-flash",
			RequestedModel:  "gemini-2.5-flash",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body:            mustJSON(t, map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": placeholder}}}}}}),
		},
	}))
	if err != nil {
		t.Fatalf("gemini intercept after: %v", err)
	}
	restoredGem := string(afterGem.(pluginapi.ResponseInterceptResponse).Body)
	if !strings.Contains(restoredGem, term) {
		t.Fatalf("expected restored gemini response with %q, got %s", term, restoredGem)
	}

	// 4b. OpenAI Decisions (/v1/decisions) masked & restored via interceptor fallback.
	beforeDecisions, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-openai-decisions",
			SourceFormat:   config.ProtocolOpenAIDecisions,
			Model:          "claude-sonnet-test",
			RequestedModel: "claude-sonnet-test",
			Body: mustJSON(t, map[string]any{
				"model":     "claude-sonnet-test",
				"input":     term,
				"questions": []any{map[string]any{"type": "predicate", "name": "has_secret", "instructions": "Check text"}},
			}),
			Metadata: map[string]any{requestPathMetadataKey: "/v1/decisions"},
		},
	}))
	if err != nil {
		t.Fatalf("openai-decisions intercept before: %v", err)
	}
	maskedDecisions := string(beforeDecisions.(pluginapi.RequestInterceptResponse).Body)
	if strings.Contains(maskedDecisions, term) {
		t.Fatalf("expected masked openai-decisions body, got %s", maskedDecisions)
	}
	var decisionsMap map[string]any
	if err := json.Unmarshal([]byte(maskedDecisions), &decisionsMap); err != nil {
		t.Fatalf("decode masked openai-decisions: %v", err)
	}
	decisionsPlaceholder := decisionsMap["input"].(string)

	afterDecisions, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindExecution,
			RequestID:       "req-openai-decisions",
			SourceFormat:    config.ProtocolOpenAIDecisions,
			Model:           "claude-sonnet-test",
			RequestedModel:  "claude-sonnet-test",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body: mustJSON(t, map[string]any{
				"model": "claude-sonnet-test",
				"answers": []any{map[string]any{
					"type":   "predicate",
					"name":   "has_secret",
					"reason": decisionsPlaceholder,
				}},
			}),
		},
	}))
	if err != nil {
		t.Fatalf("openai-decisions intercept after: %v", err)
	}
	restoredDecisions := string(afterDecisions.(pluginapi.ResponseInterceptResponse).Body)
	if !strings.Contains(restoredDecisions, term) {
		t.Fatalf("expected restored openai-decisions response with %q, got %s", term, restoredDecisions)
	}

	// 5. Blocked terms terminate with HTTP 400 JSON without creating a session.
	if _, err := p.Dispatch(pluginabi.MethodPluginReconfigure, mustJSON(t, map[string]any{
		"config_yaml": []byte("models: [claude-sonnet-test, gemini-2.5-flash, agents/test-agent]\nwords: [" + term + "]\nblock_terms: true\n"),
	})); err != nil {
		t.Fatalf("reconfigure: %v", err)
	}
	blockedRespRaw, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-blocked",
			SourceFormat:   config.ProtocolInteractions,
			Model:          "agents/test-agent",
			RequestedModel: "agents/test-agent",
			Body:           mustJSON(t, map[string]any{"agent": "agents/test-agent", "input": term}),
		},
	}))
	if err != nil {
		t.Fatalf("blocked intercept before: %v", err)
	}
	blockedResp := blockedRespRaw.(pluginapi.RequestInterceptResponse)
	if !blockedResp.Terminate || blockedResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(blockedResp.ResponseBody), "request blocked by redaction policy") {
		t.Fatalf("expected 400 terminate response, got %+v", blockedResp)
	}
	if p.getSession("req-blocked") != nil {
		t.Fatal("expected no session created on terminated request")
	}

	// 6. Strict unavailable local model terminates with HTTP 503.
	missingDir := filepath.Join(t.TempDir(), "missing-model")
	if _, err := p.Dispatch(pluginabi.MethodPluginReconfigure, mustJSON(t, map[string]any{
		"config_yaml": []byte("models: [claude-sonnet-test]\nmodel:\n  enabled: true\n  auto_download: false\n  strict: true\n  dir: " + missingDir + "\n"),
	})); err != nil {
		t.Fatalf("reconfigure strict: %v", err)
	}
	unavailRaw, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-unavail",
			SourceFormat:   config.ProtocolClaude,
			Model:          "claude-sonnet-test",
			RequestedModel: "claude-sonnet-test",
			Body:           []byte(`{"model":"claude-sonnet-test","messages":[{"role":"user","content":"hello"}]}`),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1/messages/count_tokens"},
		},
	}))
	if err != nil {
		t.Fatalf("strict unavail intercept before: %v", err)
	}
	unavailResp := unavailRaw.(pluginapi.RequestInterceptResponse)
	if !unavailResp.Terminate || unavailResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 terminate response, got %+v", unavailResp)
	}

	// 7. Native top-level CallerScope field isolates placeholder restoration even when Metadata omits caller_scope.
	if _, err := p.Dispatch(pluginabi.MethodPluginReconfigure, mustJSON(t, map[string]any{
		"config_yaml": []byte("models: [gemini-2.5-flash]\nwords: [" + term + "]\nscope_isolation: true\n"),
	})); err != nil {
		t.Fatalf("reconfigure scope_isolation: %v", err)
	}
	beforeScoped, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-native-caller-scope",
			SourceFormat:   config.ProtocolGemini,
			Model:          "gemini-2.5-flash",
			RequestedModel: "gemini-2.5-flash",
			Stream:         false,
			CallerScope:    "tenant-native",
			Body:           mustJSON(t, map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": term}}}}}),
		},
	}))
	if err != nil {
		t.Fatalf("native caller scope intercept before: %v", err)
	}
	var scopedMap map[string]any
	if err := json.Unmarshal(beforeScoped.(pluginapi.RequestInterceptResponse).Body, &scopedMap); err != nil {
		t.Fatalf("decode masked scoped gemini: %v", err)
	}
	scopedPlaceholder := scopedMap["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if sess := p.getSession("req-native-caller-scope"); sess == nil || sess.callerScope != "tenant-native" {
		t.Fatalf("expected session callerScope=tenant-native, got %+v", sess)
	}
	afterScoped, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindExecution,
			RequestID:       "req-native-caller-scope",
			SourceFormat:    config.ProtocolGemini,
			Model:           "gemini-2.5-flash",
			RequestedModel:  "gemini-2.5-flash",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body:            mustJSON(t, map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": scopedPlaceholder}}}}}}),
		},
	}))
	if err != nil {
		t.Fatalf("native caller scope intercept after: %v", err)
	}
	if !strings.Contains(string(afterScoped.(pluginapi.ResponseInterceptResponse).Body), term) {
		t.Fatalf("expected native caller scope response restored with %q, got %s", term, afterScoped.(pluginapi.ResponseInterceptResponse).Body)
	}
}

func TestInterceptorFallbackInteractionsAgentStreamAndCleanup(t *testing.T) {
	term := "SYNTHETIC-AGENT-STREAM-SECRET"
	host := newFakeHost(nil)
	p := NewPlugin(engine.New(&config.Config{
		Words: []string{term},
	}), host)
	defer p.Shutdown()

	p.engine.ConfigureDebugCapture(true, time.Minute, 10, false)

	reqID := "req-agent-stream-1"
	beforeRaw, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      reqID,
			SourceFormat:   config.ProtocolInteractions,
			Model:          "agents/researcher",
			RequestedModel: "agents/researcher",
			Stream:         true,
			Body:           mustJSON(t, map[string]any{"agent": "agents/researcher", "stream": true, "input": term}),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1beta/interactions"},
		},
	}))
	if err != nil {
		t.Fatalf("intercept before: %v", err)
	}
	before := beforeRaw.(pluginapi.RequestInterceptResponse)
	if before.Terminate || strings.Contains(string(before.Body), term) {
		t.Fatalf("expected masked interactions agent request, got %+v", before)
	}
	var maskedPayload map[string]any
	if err := json.Unmarshal(before.Body, &maskedPayload); err != nil {
		t.Fatalf("decode masked payload: %v", err)
	}
	placeholder := maskedPayload["input"].(string)
	mid := len(placeholder) / 2

	// Header init
	initRaw, err := p.Dispatch(pluginabi.MethodResponseInterceptStreamChunk, mustJSON(t, streamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			RequestID:       reqID,
			SourceFormat:    config.ProtocolInteractions,
			Model:           "agents/researcher",
			RequestedModel:  "agents/researcher",
			ResponseHeaders: http.Header{"Content-Type": {"text/event-stream"}},
			ChunkIndex:      pluginapi.StreamChunkHeaderInitIndex,
		},
	}))
	if err != nil || initRaw.(pluginapi.StreamChunkInterceptResponse).DropChunk {
		t.Fatalf("header init: %#v err=%v", initRaw, err)
	}

	// Chunk 0: first half of split placeholder -> held (DropChunk=true)
	c0Raw, err := p.Dispatch(pluginabi.MethodResponseInterceptStreamChunk, mustJSON(t, streamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			RequestID:  reqID,
			ChunkIndex: 0,
			Body: []byte("event: step.delta\ndata: " + string(mustJSON(t, map[string]any{
				"type":       "step.delta",
				"event_type": "step.delta",
				"index":      0,
				"delta":      map[string]any{"type": "text", "text": placeholder[:mid]},
			})) + "\n\n"),
		},
	}))
	if err != nil {
		t.Fatalf("chunk 0: %v", err)
	}
	c0 := c0Raw.(pluginapi.StreamChunkInterceptResponse)
	if !c0.DropChunk || len(c0.Body) != 0 {
		t.Fatalf("expected chunk 0 to be held with DropChunk=true, got %+v", c0)
	}

	// Chunk 1: second half -> restored combined events
	c1Raw, err := p.Dispatch(pluginabi.MethodResponseInterceptStreamChunk, mustJSON(t, streamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			RequestID:  reqID,
			ChunkIndex: 1,
			Body: []byte("event: step.delta\ndata: " + string(mustJSON(t, map[string]any{
				"type":       "step.delta",
				"event_type": "step.delta",
				"index":      0,
				"delta":      map[string]any{"type": "text", "text": placeholder[mid:]},
			})) + "\n\n"),
		},
	}))
	if err != nil {
		t.Fatalf("chunk 1: %v", err)
	}
	c1 := c1Raw.(pluginapi.StreamChunkInterceptResponse)
	if c1.DropChunk || !strings.Contains(string(c1.Body), term) {
		t.Fatalf("expected chunk 1 to emit restored %q, got drop=%t body=%s", term, c1.DropChunk, c1.Body)
	}

	// Chunk 2: interaction.completed
	c2Raw, err := p.Dispatch(pluginabi.MethodResponseInterceptStreamChunk, mustJSON(t, streamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			RequestID:  reqID,
			ChunkIndex: 2,
			Body:       []byte("event: interaction.completed\ndata: {\"type\":\"interaction.completed\",\"event_type\":\"interaction.completed\"}\n\n"),
		},
	}))
	if err != nil {
		t.Fatalf("chunk 2: %v", err)
	}
	if !strings.Contains(string(c2Raw.(pluginapi.StreamChunkInterceptResponse).Body), "interaction.completed") {
		t.Fatalf("expected interaction.completed in chunk 2, got %s", c2Raw.(pluginapi.StreamChunkInterceptResponse).Body)
	}

	// Request complete records telemetry & capture and removes session.
	if _, err := p.Dispatch(pluginabi.MethodRequestComplete, mustJSON(t, requestCompletionRequest{
		RequestCompletion: pluginapi.RequestCompletion{
			RequestID:    reqID,
			SourceFormat: config.ProtocolInteractions,
			Model:        "agents/researcher",
			Stream:       true,
			Outcome:      pluginapi.RequestCompletionSucceeded,
			StatusCode:   http.StatusOK,
		},
	})); err != nil {
		t.Fatalf("request complete: %v", err)
	}
	if p.getSession(reqID) != nil {
		t.Fatal("expected session removed on request.complete")
	}
	st := p.engine.Status()
	if st.Stats.StreamsTotal != 1 || st.Stats.StreamsRestored != 1 || st.Stats.PlaceholdersRestored < 1 {
		t.Fatalf("expected stream restore telemetry, got %+v", st.Stats)
	}
	snap := p.engine.DebugCaptureSnapshot(10, 0, "", "")
	if len(snap.Entries) != 1 || snap.Entries[0].Status != "done" || !strings.Contains(snap.Entries[0].RestoredResponse, term) {
		t.Fatalf("expected capture done with restored response, got %+v", snap.Entries)
	}

	// Failed non-stream session records capture error on request.complete.
	failID := "req-gemini-fail"
	if _, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      failID,
			SourceFormat:   config.ProtocolGemini,
			Model:          "gemini-2.5-flash",
			RequestedModel: "gemini-2.5-flash",
			Body:           []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		},
	})); err != nil {
		t.Fatalf("fail intercept before: %v", err)
	}
	if _, err := p.Dispatch(pluginabi.MethodRequestComplete, mustJSON(t, requestCompletionRequest{
		RequestCompletion: pluginapi.RequestCompletion{
			RequestID:  failID,
			Outcome:    pluginapi.RequestCompletionFailed,
			StatusCode: http.StatusBadGateway,
			Error:      "upstream 502",
		},
	})); err != nil {
		t.Fatalf("fail request complete: %v", err)
	}
	if p.getSession(failID) != nil {
		t.Fatal("expected failed session removed")
	}
	snap = p.engine.DebugCaptureSnapshot(10, 0, "", "")
	if len(snap.Entries) != 2 || snap.Entries[0].Status != "error" || !strings.Contains(snap.Entries[0].Error, "upstream 502") {
		t.Fatalf("expected error capture entry on failed request, got %+v", snap.Entries)
	}
}

func TestInterceptorGivenAndMediaKeepURLs(t *testing.T) {
	const (
		secretA = "XKJQWNPLM-ADPT-GIVEN-A-4102"
		secretB = "ZMRTVBCHF-ADPT-GIVEN-B-8209"
	)
	host := newFakeHost(nil)
	p := NewPlugin(engine.New(&config.Config{
		Words: []string{secretA, secretB},
	}), host)
	defer p.Shutdown()

	// Mask request A and request B (non-streaming Claude).
	maskReq := func(reqID, protocol, model, body string) string {
		t.Helper()
		raw, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
			RequestInterceptRequest: pluginapi.RequestInterceptRequest{
				RequestID:      reqID,
				SourceFormat:   protocol,
				Model:          model,
				RequestedModel: model,
				Stream:         false,
				Body:           []byte(body),
			},
		}))
		if err != nil {
			t.Fatalf("intercept before %s: %v", reqID, err)
		}
		return string(raw.(pluginapi.RequestInterceptResponse).Body)
	}

	maskedA := maskReq("req-given-a", config.ProtocolClaude, "claude-sonnet-test", `{"messages":[{"role":"user","content":"`+secretA+`"}]}`)
	var docA map[string]any
	if err := json.Unmarshal([]byte(maskedA), &docA); err != nil {
		t.Fatalf("decode maskedA: %v", err)
	}
	phA := docA["messages"].([]any)[0].(map[string]any)["content"].(string)

	maskedB := maskReq("req-given-b", config.ProtocolClaude, "claude-sonnet-test", `{"messages":[{"role":"user","content":"`+secretB+`"}]}`)
	var docB map[string]any
	if err := json.Unmarshal([]byte(maskedB), &docB); err != nil {
		t.Fatalf("decode maskedB: %v", err)
	}
	phB := docB["messages"].([]any)[0].(map[string]any)["content"].(string)

	miscopy := func(ph string) string {
		b := []byte(ph)
		pos := len(b) - 3
		if b[pos] == 'a' {
			b[pos] = 'b'
		} else {
			b[pos] = 'a'
		}
		return string(b)
	}
	typoA := miscopy(phA)
	typoB := miscopy(phB)

	// Response for req-given-a restores its own miscopied placeholder and leaves req-given-b's miscopied placeholder untouched.
	afterA, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindExecution,
			RequestID:       "req-given-a",
			SourceFormat:    config.ProtocolClaude,
			Model:           "claude-sonnet-test",
			RequestedModel:  "claude-sonnet-test",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body:            []byte(`{"content":[{"type":"text","text":"a=` + typoA + ` b=` + typoB + `"}]}`),
		},
	}))
	if err != nil {
		t.Fatalf("intercept after A: %v", err)
	}
	bodyA := string(afterA.(pluginapi.ResponseInterceptResponse).Body)
	if !strings.Contains(bodyA, "a="+secretA) || strings.Contains(bodyA, secretB) {
		t.Fatalf("expected req-given-a to restore only typoA, got %s", bodyA)
	}

	// Media protocol (openai-image) keeps URLs un-restored with %5F while restoring revised_prompt.
	maskedImg := maskReq("req-img-urls", config.ProtocolOpenAIImage, "gpt-image-1", `{"prompt":"draw `+secretA+`"}`)
	var imgDoc map[string]any
	if err := json.Unmarshal([]byte(maskedImg), &imgDoc); err != nil {
		t.Fatalf("decode maskedImg: %v", err)
	}
	imgPrompt := imgDoc["prompt"].(string)
	imgPH := strings.TrimPrefix(imgPrompt, "draw ")
	escapedImgPH := strings.ReplaceAll(imgPH, "_", "%5F")

	afterImg, err := p.Dispatch(pluginabi.MethodResponseInterceptAfter, mustJSON(t, responseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			Kind:            pluginapi.ResponseInterceptKindExecution,
			RequestID:       "req-img-urls",
			SourceFormat:    config.ProtocolOpenAIImage,
			Model:           "gpt-image-1",
			RequestedModel:  "gpt-image-1",
			ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
			Body:            []byte(`{"data":[{"url":"https://cdn.example/img.png?k=` + imgPH + `","revised_prompt":"draw ` + imgPH + `"}]}`),
		},
	}))
	if err != nil {
		t.Fatalf("intercept after image: %v", err)
	}
	imgBody := string(afterImg.(pluginapi.ResponseInterceptResponse).Body)
	var imgResp struct {
		Data []struct {
			URL           string `json:"url"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(imgBody), &imgResp); err != nil || len(imgResp.Data) != 1 {
		t.Fatalf("decode image response: err=%v body=%s", err, imgBody)
	}
	if imgResp.Data[0].RevisedPrompt != "draw "+secretA {
		t.Fatalf("expected revised_prompt restored, got %q", imgResp.Data[0].RevisedPrompt)
	}
	if strings.Contains(imgResp.Data[0].URL, secretA) || !strings.Contains(imgResp.Data[0].URL, escapedImgPH) {
		t.Fatalf("expected image URL to stay un-restored with %%5F, got %q", imgResp.Data[0].URL)
	}
}
