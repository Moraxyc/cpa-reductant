package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/yetone/magpie/pkg/imgmask"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestModelRouteAndExecuteRestore(t *testing.T) {
	term := "SYNTHETIC-TEST-PROJECT-ALPHA"
	var upstreamSeen string
	host := newFakeHost(func(method string, payload []byte, reply any) error {
		if method != pluginabi.MethodHostModelExecute {
			t.Fatalf("unexpected host method %s", method)
		}
		var req pluginapi.HostModelExecutionRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			return err
		}
		upstreamSeen = string(req.Body)
		if strings.Contains(upstreamSeen, term) {
			t.Fatalf("upstream saw unmasked term: %s", upstreamSeen)
		}
		var msg map[string]any
		if err := json.Unmarshal(req.Body, &msg); err != nil {
			return err
		}
		msgs := msg["messages"].([]any)
		content := msgs[0].(map[string]any)["content"].(string)

		resp := pluginapi.HostModelExecutionResponse{
			Body:    mustJSON(t, map[string]any{"content": []map[string]any{{"type": "text", "text": content}}}),
			Headers: http.Header{"Content-Length": {"999"}, "X-Test": {"ok"}},
		}
		*reply.(*pluginapi.HostModelExecutionResponse) = resp
		return nil
	})

	p := NewPlugin(engine.New(nil), host)
	_, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("models: [claude-sonnet-test]\nwords: [" + term + "]\n"),
	}))
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	routeSelected, err := p.Dispatch(pluginabi.MethodModelRoute, mustJSON(t, routeRequest{
		ModelRouteRequest: pluginapi.ModelRouteRequest{
			SourceFormat:   config.DefaultProtocol,
			RequestedModel: "claude-sonnet-test",
			Stream:         true,
		},
	}))
	if err != nil || !routeSelected.(pluginapi.ModelRouteResponse).Handled {
		t.Fatalf("expected selected streaming model to be handled, got %#v, err=%v", routeSelected, err)
	}

	routeSkipped, err := p.Dispatch(pluginabi.MethodModelRoute, mustJSON(t, routeRequest{
		ModelRouteRequest: pluginapi.ModelRouteRequest{
			SourceFormat:   config.DefaultProtocol,
			RequestedModel: "claude-haiku-other",
			Stream:         true,
		},
	}))
	if err != nil || routeSkipped.(pluginapi.ModelRouteResponse).Handled {
		t.Fatalf("expected unselected model to pass through, got %#v, err=%v", routeSkipped, err)
	}

	rawReq := mustJSON(t, map[string]any{
		"model":    "claude-sonnet-test",
		"messages": []map[string]any{{"role": "user", "content": term}},
	})
	execResp, err := p.Dispatch(pluginabi.MethodExecutorExecute, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:           "claude-sonnet-test",
			OriginalRequest: rawReq,
		},
	}))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	res := execResp.(pluginapi.ExecutorResponse)
	if !strings.Contains(string(res.Payload), term) {
		t.Fatalf("expected restored response to contain %q, got %s", term, res.Payload)
	}
	if res.Headers.Get("Content-Length") != "" {
		t.Fatalf("expected Content-Length to be stripped, got %q", res.Headers.Get("Content-Length"))
	}
	if host.count() != 1 {
		t.Fatalf("expected 1 host call, got %d", host.count())
	}
}

func TestBlockTermsRejectsWithoutUpstreamCall(t *testing.T) {
	term := "SYNTHETIC-BLOCKED-WORD"
	host := newFakeHost(nil)
	p := NewPlugin(engine.New(&config.Config{
		Models:     []string{"claude-sonnet-test"},
		Words:      []string{term},
		BlockTerms: true,
	}), host)

	rawReq := mustJSON(t, map[string]any{
		"model":    "claude-sonnet-test",
		"messages": []map[string]any{{"role": "user", "content": term}},
	})
	for _, method := range []string{pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream} {
		_, err := p.Dispatch(method, mustJSON(t, executorRequest{
			ExecutorRequest: pluginapi.ExecutorRequest{
				Model:           "claude-sonnet-test",
				OriginalRequest: rawReq,
			},
			StreamID: "out-1",
		}))
		abiErr, ok := err.(*pluginabi.Error)
		if !ok || abiErr.StatusCode() != http.StatusBadRequest || abiErr.Code != "redaction_blocked" {
			t.Fatalf("expected 400 redaction_blocked on %s, got %#v", method, err)
		}
	}
	if host.count() != 0 {
		t.Fatalf("expected 0 upstream host calls on blocked requests, got %d", host.count())
	}
	if host.logCount() != 2 {
		t.Fatalf("expected 2 host.log calls on blocked requests, got %d", host.logCount())
	}
}

func TestExecuteNonStreamAcrossProtocols(t *testing.T) {
	term := "SYNTHETIC-MULTI-PROTO-TERM"
	cases := []struct {
		name       string
		format     string
		reqPath    string
		reqBody    map[string]any
		respHeader http.Header
		makeResp   func(maskedBody []byte) []byte
		verify     func(t *testing.T, resp []byte)
	}{
		{
			name:   "openai chat",
			format: config.ProtocolOpenAI,
			reqBody: map[string]any{
				"model":    "gpt-test",
				"messages": []map[string]any{{"role": "user", "content": term}},
			},
			makeResp: func(maskedBody []byte) []byte {
				var m map[string]any
				_ = json.Unmarshal(maskedBody, &m)
				p := m["messages"].([]any)[0].(map[string]any)["content"].(string)
				return mustJSON(t, map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": p}}}})
			},
			verify: func(t *testing.T, resp []byte) {
				if !strings.Contains(string(resp), term) {
					t.Fatalf("expected %q in %s", term, resp)
				}
			},
		},
		{
			name:   "openai-response",
			format: config.ProtocolOpenAIResponse,
			reqBody: map[string]any{
				"model": "codex-test",
				"input": term,
			},
			makeResp: func(maskedBody []byte) []byte {
				var m map[string]any
				_ = json.Unmarshal(maskedBody, &m)
				p := m["input"].(string)
				return mustJSON(t, map[string]any{"output": []map[string]any{{"type": "message", "content": []map[string]any{{"type": "output_text", "text": p}}}}})
			},
			verify: func(t *testing.T, resp []byte) {
				if !strings.Contains(string(resp), term) {
					t.Fatalf("expected %q in %s", term, resp)
				}
			},
		},
		{
			name:   "gemini",
			format: config.ProtocolGemini,
			reqBody: map[string]any{
				"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": term}}}},
			},
			makeResp: func(maskedBody []byte) []byte {
				var m map[string]any
				_ = json.Unmarshal(maskedBody, &m)
				p := m["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
				return mustJSON(t, map[string]any{"candidates": []map[string]any{{"content": map[string]any{"parts": []map[string]any{{"text": p}}}}}})
			},
			verify: func(t *testing.T, resp []byte) {
				if !strings.Contains(string(resp), term) {
					t.Fatalf("expected %q in %s", term, resp)
				}
			},
		},
		{
			name:   "interactions",
			format: config.ProtocolInteractions,
			reqBody: map[string]any{
				"model": "gemini-2.5-flash",
				"input": term,
			},
			makeResp: func(maskedBody []byte) []byte {
				var m map[string]any
				_ = json.Unmarshal(maskedBody, &m)
				p := m["input"].(string)
				return mustJSON(t, map[string]any{"steps": []map[string]any{{"type": "model", "content": []map[string]any{{"text": p}}}}})
			},
			verify: func(t *testing.T, resp []byte) {
				if !strings.Contains(string(resp), term) {
					t.Fatalf("expected %q in %s", term, resp)
				}
			},
		},
		{
			name:    "openai-image edits path forwarded",
			format:  config.ProtocolOpenAIImage,
			reqPath: "/v1/images/edits",
			reqBody: map[string]any{
				"model":  "grok-imagine-image",
				"prompt": term,
			},
			makeResp: func(maskedBody []byte) []byte {
				var m map[string]any
				_ = json.Unmarshal(maskedBody, &m)
				p := m["prompt"].(string)
				return mustJSON(t, map[string]any{"data": []map[string]any{{"url": "https://example.com/1.png", "revised_prompt": p}}})
			},
			verify: func(t *testing.T, resp []byte) {
				if !strings.Contains(string(resp), term) {
					t.Fatalf("expected %q in %s", term, resp)
				}
			},
		},
		{
			name:   "openai-speech binary preserved",
			format: config.ProtocolOpenAISpeech,
			reqBody: map[string]any{
				"text":     term,
				"voice_id": "eve",
			},
			respHeader: http.Header{"Content-Type": {"audio/mpeg"}, "Content-Length": {"4"}},
			makeResp: func([]byte) []byte {
				return []byte{0xff, 0xfb, 0x90, 0x64}
			},
			verify: func(t *testing.T, resp []byte) {
				if !bytes.Equal(resp, []byte{0xff, 0xfb, 0x90, 0x64}) {
					t.Fatalf("expected binary audio unchanged, got %x", resp)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq pluginapi.HostModelExecutionRequest
			host := newFakeHost(func(method string, payload []byte, reply any) error {
				if method != pluginabi.MethodHostModelExecute {
					t.Fatalf("unexpected method %s", method)
				}
				if err := json.Unmarshal(payload, &gotReq); err != nil {
					return err
				}
				if strings.Contains(string(gotReq.Body), term) {
					t.Fatalf("upstream saw unmasked term: %s", gotReq.Body)
				}
				hdr := tc.respHeader
				if hdr == nil {
					hdr = http.Header{"Content-Type": {"application/json"}}
				}
				*reply.(*pluginapi.HostModelExecutionResponse) = pluginapi.HostModelExecutionResponse{
					Body:    tc.makeResp(gotReq.Body),
					Headers: hdr,
				}
				return nil
			})
			p := NewPlugin(engine.New(&config.Config{Words: []string{term}}), host)

			var meta map[string]any
			if tc.reqPath != "" {
				meta = map[string]any{requestPathMetadataKey: tc.reqPath}
			}
			execResp, err := p.Dispatch(pluginabi.MethodExecutorExecute, mustJSON(t, executorRequest{
				ExecutorRequest: pluginapi.ExecutorRequest{
					Model:           "test-model",
					Format:          tc.format,
					SourceFormat:    tc.format,
					OriginalRequest: mustJSON(t, tc.reqBody),
					Metadata:        meta,
				},
			}))
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			if gotReq.EntryProtocol != tc.format || gotReq.ExitProtocol != tc.format {
				t.Fatalf("protocols = (%q, %q), want (%q, %q)", gotReq.EntryProtocol, gotReq.ExitProtocol, tc.format, tc.format)
			}
			if gotReq.Path != tc.reqPath {
				t.Fatalf("path = %q, want %q", gotReq.Path, tc.reqPath)
			}
			tc.verify(t, execResp.(pluginapi.ExecutorResponse).Payload)
		})
	}
}

func TestStreamExecutePropagatesInitialHostError(t *testing.T) {
	wantErr := pluginabi.NewError("rate_limit", "upstream limited", http.StatusTooManyRequests)
	host := newFakeHost(func(method string, payload []byte, reply any) error {
		if method == pluginabi.MethodHostModelExecuteStream {
			return wantErr
		}
		return nil
	})
	p := NewPlugin(engine.New(&config.Config{Words: []string{"SECRET"}}), host)
	_, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:           "test-model",
			Format:          config.ProtocolOpenAI,
			SourceFormat:    config.ProtocolOpenAI,
			Stream:          true,
			OriginalRequest: []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		},
		StreamID: "out-1",
	}))
	abiErr, ok := err.(*pluginabi.Error)
	if !ok || abiErr.StatusCode() != http.StatusTooManyRequests || abiErr.Code != "rate_limit" {
		t.Fatalf("expected 429 rate_limit error, got %#v", err)
	}
}

func TestExecutorImageOCR(t *testing.T) {
	for _, tc := range adapterImageCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(imgmask.SetEngine(tc.reader))
			e := engine.New(adapterImageConfig(t, tc.strict))
			body := adapterImageBody(t, tc.data)
			host := newFakeHost(func(method string, payload []byte, reply any) error {
				var req pluginapi.HostModelExecutionRequest
				if err := json.Unmarshal(payload, &req); err != nil {
					return err
				}
				if tc.reader == nil {
					if !bytes.Equal(req.Body, body) {
						t.Fatal("unread image changed")
					}
					*reply.(*pluginapi.HostModelExecutionResponse) = pluginapi.HostModelExecutionResponse{Body: []byte(`{"text":"ok"}`)}
				} else {
					if bytes.Contains(req.Body, []byte(tc.data)) {
						t.Fatal("image not masked")
					}
					hit := e.Status().RecentEvents[0].Hits[0]
					*reply.(*pluginapi.HostModelExecutionResponse) = pluginapi.HostModelExecutionResponse{Body: mustJSON(t, map[string]string{"text": hit.Placeholder})}
				}
				return nil
			})
			p := NewPlugin(e, host)
			defer p.Shutdown()
			raw, err := p.Dispatch(pluginabi.MethodExecutorExecute, mustJSON(t, executorRequest{ExecutorRequest: pluginapi.ExecutorRequest{Model: "vision", Format: config.ProtocolOpenAI, SourceFormat: config.ProtocolOpenAI, OriginalRequest: body}}))
			if tc.status != 0 {
				abiErr, ok := err.(*pluginabi.Error)
				if !ok || abiErr.StatusCode() != tc.status || abiErr.Code != tc.code || host.count() != 0 {
					t.Fatalf("error=%#v upstream calls=%d", err, host.count())
				}
				return
			}
			if err != nil || host.count() != 1 {
				t.Fatalf("error=%v upstream calls=%d", err, host.count())
			}
			if tc.reader != nil && !bytes.Contains(raw.(pluginapi.ExecutorResponse).Payload, []byte(adapterOCRTerm)) {
				t.Fatal("image placeholder not restored")
			}
		})
	}
}

func TestModelUnavailableStrictReturns503WithoutUpstream(t *testing.T) {
	host := newFakeHost(nil)
	p := NewPlugin(engine.New(nil), host)
	_, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("model:\n  enabled: true\n  auto_download: false\n  strict: true\n  dir: " + t.TempDir() + "\n"),
	}))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	_, err = p.Dispatch(pluginabi.MethodExecutorExecute, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:           "test-model",
			Format:          config.ProtocolOpenAI,
			SourceFormat:    config.ProtocolOpenAI,
			OriginalRequest: []byte(`{"model":"test-model","messages":[{"role":"user","content":"Contact Alice Smith"}]}`),
		},
	}))
	abiErr, ok := err.(*pluginabi.Error)
	if !ok || abiErr.StatusCode() != http.StatusServiceUnavailable || abiErr.Code != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("expected 503 request_scoped error, got %#v", err)
	}
	if host.count() != 0 {
		t.Fatalf("expected 0 upstream calls when strict model unavailable, got %d", host.count())
	}
	if host.logCount() != 2 {
		t.Fatalf("expected 2 host.log calls (missing weights warning + strict unavailable), got %d", host.logCount())
	}
	if _, err := p.Dispatch(pluginabi.MethodPluginShutdown, nil); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestObservePluginTerminalChunk(t *testing.T) {
	cases := []struct {
		name  string
		chunk string
		want  bool
	}{
		{name: "done_sse", chunk: "data: [DONE]\n\n", want: true},
		{name: "done_bare", chunk: "[DONE]", want: true},
		{name: "responses_completed", chunk: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\"}}\n\n", want: true},
		{name: "responses_done", chunk: "{\"type\":\"response.done\"}", want: true},
		{name: "responses_incomplete", chunk: "data: {\"type\":\"response.incomplete\"}\n", want: true},
		{name: "claude_message_stop", chunk: "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", want: true},
		{name: "interaction_completed", chunk: "data: {\"event_type\":\"interaction.completed\"}\n", want: true},
		{name: "delta_mentioning_completed", chunk: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"response.completed\"}\n\n", want: false},
		{name: "openai_finish_reason_not_terminal", chunk: "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf []byte
			if got := observePluginTerminalChunk([]byte(tc.chunk), &buf); got != tc.want {
				t.Fatalf("observePluginTerminalChunk(%q) = %v, want %v", tc.chunk, got, tc.want)
			}
		})
	}

	var splitBuf []byte
	if observePluginTerminalChunk([]byte("data: {\"type\":\"response."), &splitBuf) {
		t.Fatal("partial prefix must not match terminal")
	}
	if !observePluginTerminalChunk([]byte("completed\",\"response\":{\"id\":\"r1\"}}\n"), &splitBuf) {
		t.Fatal("completed split line must match terminal")
	}
}

func TestStreamRestorePostTerminalEarlyCancelReconciliation(t *testing.T) {
	t.Run("emit_closed_after_response_completed_records_success", func(t *testing.T) {
		term := "SYNTHETIC-EARLY-CANCEL-SECRET"
		eng := engine.New(&config.Config{Words: []string{term}})
		eng.ConfigureDebugCapture(true, time.Minute, 16, false)

		var placeholder string
		var readIdx int
		var emitCount int
		closeCh := make(chan streamUpdate, 1)
		host := newFakeHost(func(method string, payload []byte, reply any) error {
			switch method {
			case pluginabi.MethodHostModelExecuteStream:
				var req modelRequest
				_ = json.Unmarshal(payload, &req)
				var bodyMap map[string]any
				_ = json.Unmarshal(req.Body, &bodyMap)
				placeholder, _ = bodyMap["input"].(string)
				*reply.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{
					StatusCode: http.StatusOK,
					Headers:    http.Header{"Content-Type": {"text/event-stream"}},
					StreamID:   "up-1",
				}
				return nil
			case pluginabi.MethodHostModelStreamRead:
				readIdx++
				switch readIdx {
				case 1:
					*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
						Payload: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"output\":\"" + placeholder + "\"}}\n\n"),
					}
				case 2:
					*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
						Payload: []byte("data: [DONE]\n\n"),
						Done:    true,
					}
				}
				return nil
			case pluginabi.MethodHostStreamEmit:
				emitCount++
				if emitCount == 2 {
					return errors.New("stream out-1 is not open")
				}
				return nil
			case pluginabi.MethodHostStreamClose:
				var upd streamUpdate
				_ = json.Unmarshal(payload, &upd)
				closeCh <- upd
				return nil
			case pluginabi.MethodHostModelStreamClose:
				return nil
			default:
				return nil
			}
		})

		p := NewPlugin(eng, host)
		defer p.Shutdown()
		if _, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
			ExecutorRequest: pluginapi.ExecutorRequest{
				Model:           "gpt-5-codex-test",
				SourceFormat:    config.ProtocolOpenAIResponse,
				Format:          config.ProtocolOpenAIResponse,
				OriginalRequest: mustJSON(t, map[string]any{"model": "gpt-5-codex-test", "stream": true, "input": term}),
			},
			StreamID: "out-1",
		})); err != nil {
			t.Fatalf("execute_stream: %v", err)
		}
		upd := <-closeCh
		if upd.Error != "" || upd.ErrorDetail != nil {
			t.Fatalf("expected clean stream close after post-terminal early cancel, got %+v", upd)
		}
		st := eng.Status()
		if st.Stats.StreamsFailed != 0 || st.Stats.StreamsRestored != 1 {
			t.Fatalf("expected StreamsFailed=0 StreamsRestored=1, got %+v", st.Stats)
		}
		snap := eng.DebugCaptureSnapshot(10, 0, "", "")
		if len(snap.Entries) != 1 || snap.Entries[0].Status != "done" || snap.Entries[0].Error != "" {
			t.Fatalf("expected done debug capture without error, got %+v", snap.Entries)
		}
	})

	t.Run("read_canceled_after_response_completed_records_success", func(t *testing.T) {
		eng := engine.New(&config.Config{})
		var readIdx int
		closeCh := make(chan streamUpdate, 1)
		host := newFakeHost(func(method string, payload []byte, reply any) error {
			switch method {
			case pluginabi.MethodHostModelExecuteStream:
				*reply.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{
					StatusCode: http.StatusOK,
					Headers:    http.Header{"Content-Type": {"text/event-stream"}},
					StreamID:   "up-2",
				}
				return nil
			case pluginabi.MethodHostModelStreamRead:
				readIdx++
				if readIdx == 1 {
					*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
						Payload: []byte("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"),
					}
					return nil
				}
				*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
					Error: "context canceled",
					Done:  true,
				}
				return nil
			case pluginabi.MethodHostStreamEmit, pluginabi.MethodHostModelStreamClose:
				return nil
			case pluginabi.MethodHostStreamClose:
				var upd streamUpdate
				_ = json.Unmarshal(payload, &upd)
				closeCh <- upd
				return nil
			default:
				return nil
			}
		})
		p := NewPlugin(eng, host)
		defer p.Shutdown()
		if _, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
			ExecutorRequest: pluginapi.ExecutorRequest{
				Model:           "gpt-5-codex-test",
				SourceFormat:    config.ProtocolOpenAIResponse,
				Format:          config.ProtocolOpenAIResponse,
				OriginalRequest: []byte(`{"model":"gpt-5-codex-test","stream":true,"input":"hi"}`),
			},
			StreamID: "out-2",
		})); err != nil {
			t.Fatalf("execute_stream: %v", err)
		}
		upd := <-closeCh
		if upd.Error != "" || eng.Status().Stats.StreamsFailed != 0 {
			t.Fatalf("expected clean close on post-terminal read cancel, got upd=%+v failed=%d", upd, eng.Status().Stats.StreamsFailed)
		}
	})

	t.Run("pre_terminal_cancel_reports_499_connection_lifecycle", func(t *testing.T) {
		eng := engine.New(&config.Config{})
		closeCh := make(chan streamUpdate, 1)
		host := newFakeHost(func(method string, payload []byte, reply any) error {
			switch method {
			case pluginabi.MethodHostModelExecuteStream:
				*reply.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{
					StatusCode: http.StatusOK,
					Headers:    http.Header{"Content-Type": {"text/event-stream"}},
					StreamID:   "up-3",
				}
				return nil
			case pluginabi.MethodHostModelStreamRead:
				*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
					Error: "context canceled",
					Done:  true,
				}
				return nil
			case pluginabi.MethodHostStreamClose:
				var upd streamUpdate
				_ = json.Unmarshal(payload, &upd)
				closeCh <- upd
				return nil
			case pluginabi.MethodHostModelStreamClose:
				return nil
			default:
				return nil
			}
		})
		p := NewPlugin(eng, host)
		defer p.Shutdown()
		if _, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
			ExecutorRequest: pluginapi.ExecutorRequest{
				Model:           "gpt-5-codex-test",
				SourceFormat:    config.ProtocolOpenAIResponse,
				Format:          config.ProtocolOpenAIResponse,
				OriginalRequest: []byte(`{"model":"gpt-5-codex-test","stream":true,"input":"hi"}`),
			},
			StreamID: "out-3",
		})); err != nil {
			t.Fatalf("execute_stream: %v", err)
		}
		upd := <-closeCh
		if upd.ErrorDetail == nil || upd.ErrorDetail.HTTPStatus != statusClientClosedRequest || upd.ErrorDetail.Code != pluginabi.ErrorCodeConnectionLifecycle {
			t.Fatalf("expected 499 connection_lifecycle detail on pre-terminal cancel, got %+v", upd)
		}
		if eng.Status().Stats.StreamsFailed != 1 {
			t.Fatalf("expected StreamsFailed=1, got %d", eng.Status().Stats.StreamsFailed)
		}
	})

	t.Run("openai_finish_reason_without_done_and_post_terminal_upstream_error_still_fail", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			firstPayload string
			secondErr    string
			emitErrOn2   bool
		}{
			{
				name:         "finish_reason_before_usage_not_exempt",
				firstPayload: "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n",
				emitErrOn2:   true,
			},
			{
				name:         "post_terminal_real_upstream_500_not_swallowed",
				firstPayload: "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n",
				secondErr:    "upstream HTTP 500 internal error",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eng := engine.New(&config.Config{})
				var readIdx, emitCount int
				closeCh := make(chan streamUpdate, 1)
				host := newFakeHost(func(method string, payload []byte, reply any) error {
					switch method {
					case pluginabi.MethodHostModelExecuteStream:
						*reply.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{
							StatusCode: http.StatusOK,
							Headers:    http.Header{"Content-Type": {"text/event-stream"}},
							StreamID:   "up-case",
						}
						return nil
					case pluginabi.MethodHostModelStreamRead:
						readIdx++
						if readIdx == 1 {
							*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
								Payload: []byte(tc.firstPayload),
							}
							return nil
						}
						if tc.secondErr != "" {
							*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
								Error: tc.secondErr,
								Done:  true,
							}
							return nil
						}
						*reply.(*pluginapi.HostModelStreamReadResponse) = pluginapi.HostModelStreamReadResponse{
							Payload: []byte("data: {\"usage\":{\"total_tokens\":5}}\n\n"),
							Done:    true,
						}
						return nil
					case pluginabi.MethodHostStreamEmit:
						emitCount++
						if tc.emitErrOn2 && emitCount == 2 {
							return errors.New("stream out-case is not open")
						}
						return nil
					case pluginabi.MethodHostStreamClose:
						var upd streamUpdate
						_ = json.Unmarshal(payload, &upd)
						closeCh <- upd
						return nil
					case pluginabi.MethodHostModelStreamClose:
						return nil
					default:
						return nil
					}
				})
				p := NewPlugin(eng, host)
				defer p.Shutdown()
				if _, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
					ExecutorRequest: pluginapi.ExecutorRequest{
						Model:           "gpt-chat-test",
						SourceFormat:    config.ProtocolOpenAI,
						Format:          config.ProtocolOpenAI,
						OriginalRequest: []byte(`{"model":"gpt-chat-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
					},
					StreamID: "out-case",
				})); err != nil {
					t.Fatalf("execute_stream: %v", err)
				}
				upd := <-closeCh
				if upd.Error == "" || eng.Status().Stats.StreamsFailed != 1 {
					t.Fatalf("expected failure preserved, got upd=%+v failed=%d", upd, eng.Status().Stats.StreamsFailed)
				}
			})
		}
	})
}
