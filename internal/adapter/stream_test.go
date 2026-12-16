package adapter

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestStreamRestoreSplitPlaceholder(t *testing.T) {
	term := "SYNTHETIC-STREAM-SECRET"
	var chunks [][]byte
	var emitted strings.Builder
	readIdx := 0

	host := newFakeHost(func(method string, payload []byte, reply any) error {
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			var req pluginapi.HostModelExecutionRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				return err
			}
			var msg map[string]any
			if err := json.Unmarshal(req.Body, &msg); err != nil {
				return err
			}
			placeholder := msg["messages"].([]any)[0].(map[string]any)["content"].(string)
			mid := len(placeholder) / 2
			chunks = [][]byte{
				[]byte("event: content_block_delta\ndata: " + string(mustJSON(t, map[string]any{
					"type":  "content_block_delta",
					"index": 0,
					"delta": map[string]any{"type": "text_delta", "text": placeholder[:mid]},
				})) + "\n\n"),
				[]byte("event: content_block_delta\ndata: " + string(mustJSON(t, map[string]any{
					"type":  "content_block_delta",
					"index": 0,
					"delta": map[string]any{"type": "text_delta", "text": placeholder[mid:]},
				})) + "\n\n"),
				[]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"),
			}
			*reply.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{StreamID: "up-1"}
		case pluginabi.MethodHostModelStreamRead:
			out := reply.(*pluginapi.HostModelStreamReadResponse)
			if readIdx < len(chunks) {
				out.Payload = chunks[readIdx]
				readIdx++
			}
			if readIdx == len(chunks) {
				out.Done = true
			}
		case pluginabi.MethodHostStreamEmit:
			var u streamUpdate
			if err := json.Unmarshal(payload, &u); err != nil {
				return err
			}
			emitted.Write(u.Payload)
		}
		return nil
	})

	p := NewPlugin(engine.New(&config.Config{
		Words: []string{term},
	}), host)

	rawReq := mustJSON(t, map[string]any{
		"model":    "claude-sonnet-test",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": term}},
	})
	_, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:           "claude-sonnet-test",
			Stream:          true,
			OriginalRequest: rawReq,
		},
		StreamID: "out-1",
	}))
	if err != nil {
		t.Fatalf("execute stream: %v", err)
	}

	select {
	case <-host.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream close")
	}

	got := emitted.String()
	if !strings.Contains(got, term) || !strings.Contains(got, "message_stop") {
		t.Fatalf("expected restored term and message_stop in stream, got:\n%s", got)
	}
	st := p.engine.Status()
	if st.Stats.StreamsTotal != 1 || st.Stats.StreamsRestored != 1 || st.Stats.PlaceholdersRestored < 1 {
		t.Fatalf("expected stream restore telemetry to record restored stream, got %+v", st.Stats)
	}
}

func TestStreamRestoreBareJSONAndResponsesSplit(t *testing.T) {
	term := "SYNTHETIC-QUOTE-\"SECRET\""
	cases := []struct {
		name         string
		format       string
		reqBody      map[string]any
		buildChunks  func(maskedReq []byte) [][]byte
		wantContains []string
	}{
		{
			name:   "openai bare json split placeholder",
			format: config.ProtocolOpenAI,
			reqBody: map[string]any{
				"model":    "gpt-test",
				"stream":   true,
				"messages": []map[string]any{{"role": "user", "content": term}},
			},
			buildChunks: func(maskedReq []byte) [][]byte {
				var m map[string]any
				_ = json.Unmarshal(maskedReq, &m)
				p := m["messages"].([]any)[0].(map[string]any)["content"].(string)
				mid := len(p) / 2
				return [][]byte{
					mustJSON(t, map[string]any{"id": "c1", "choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": p[:mid]}}}}),
					mustJSON(t, map[string]any{"id": "c1", "choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": p[mid:]}}}}),
					mustJSON(t, map[string]any{"id": "c1", "choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}}),
				}
			},
			wantContains: []string{`data: `, `SYNTHETIC-QUOTE-\"SECRET\"`, `"finish_reason":"stop"`},
		},
		{
			name:   "gemini bare json split placeholder",
			format: config.ProtocolGemini,
			reqBody: map[string]any{
				"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": term}}}},
			},
			buildChunks: func(maskedReq []byte) [][]byte {
				var m map[string]any
				_ = json.Unmarshal(maskedReq, &m)
				p := m["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
				mid := len(p) / 2
				return [][]byte{
					mustJSON(t, map[string]any{"candidates": []map[string]any{{"content": map[string]any{"parts": []map[string]any{{"text": p[:mid]}}}}}}),
					mustJSON(t, map[string]any{"candidates": []map[string]any{{"content": map[string]any{"parts": []map[string]any{{"text": p[mid:]}}}, "finishReason": "STOP"}}}),
				}
			},
			wantContains: []string{`data: `, `SYNTHETIC-QUOTE-\"SECRET\"`, `"finishReason":"STOP"`},
		},
		{
			name:   "openai-response sse split placeholder",
			format: config.ProtocolOpenAIResponse,
			reqBody: map[string]any{
				"model":  "codex-test",
				"stream": true,
				"input":  term,
			},
			buildChunks: func(maskedReq []byte) [][]byte {
				var m map[string]any
				_ = json.Unmarshal(maskedReq, &m)
				p := m["input"].(string)
				mid := len(p) / 2
				return [][]byte{
					[]byte("event: response.output_text.delta\ndata: " + string(mustJSON(t, map[string]any{
						"type":          "response.output_text.delta",
						"item_id":       "msg_1",
						"output_index":  0,
						"content_index": 0,
						"delta":         p[:mid],
					})) + "\n\n"),
					[]byte("event: response.output_text.delta\ndata: " + string(mustJSON(t, map[string]any{
						"type":          "response.output_text.delta",
						"item_id":       "msg_1",
						"output_index":  0,
						"content_index": 0,
						"delta":         p[mid:],
					})) + "\n\n"),
					[]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\"}}\n\n"),
				}
			},
			wantContains: []string{`SYNTHETIC-QUOTE-\"SECRET\"`, `response.completed`},
		},
		{
			name:   "openai-response line-by-line sse without newlines",
			format: config.ProtocolOpenAIResponse,
			reqBody: map[string]any{
				"model":  "codex-test",
				"stream": true,
				"input":  term,
			},
			buildChunks: func(maskedReq []byte) [][]byte {
				var m map[string]any
				_ = json.Unmarshal(maskedReq, &m)
				p := m["input"].(string)
				mid := len(p) / 2
				return [][]byte{
					[]byte("event: response.output_text.delta"),
					[]byte("data: " + string(mustJSON(t, map[string]any{
						"type":          "response.output_text.delta",
						"item_id":       "msg_1",
						"output_index":  0,
						"content_index": 0,
						"delta":         p[:mid],
					}))),
					[]byte("event: response.output_text.delta"),
					[]byte("data: " + string(mustJSON(t, map[string]any{
						"type":          "response.output_text.delta",
						"item_id":       "msg_1",
						"output_index":  0,
						"content_index": 0,
						"delta":         p[mid:],
					}))),
					[]byte("event: response.completed"),
					[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
				}
			},
			wantContains: []string{`SYNTHETIC-QUOTE-\"SECRET\"`, `response.completed`},
		},
		{
			name:   "claude partial json split across chunks",
			format: config.ProtocolClaude,
			reqBody: map[string]any{
				"model":    "claude-sonnet-test",
				"stream":   true,
				"messages": []map[string]any{{"role": "user", "content": term}},
			},
			buildChunks: func(maskedReq []byte) [][]byte {
				var m map[string]any
				_ = json.Unmarshal(maskedReq, &m)
				p := m["messages"].([]any)[0].(map[string]any)["content"].(string)
				ev := "event: content_block_delta\ndata: " + string(mustJSON(t, map[string]any{
					"type":  "content_block_delta",
					"index": 0,
					"delta": map[string]any{"type": "text_delta", "text": p},
				})) + "\n\n"
				split := len("event: content_block_delta\ndata: {\"type\":")
				return [][]byte{
					[]byte(ev[:split]),
					[]byte(ev[split:]),
					[]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"),
				}
			},
			wantContains: []string{`SYNTHETIC-QUOTE-\"SECRET\"`, `message_stop`},
		},
		{
			name:   "interactions bare json split placeholder",
			format: config.ProtocolInteractions,
			reqBody: map[string]any{
				"model":  "gemini-2.5-flash",
				"stream": true,
				"input":  term,
			},
			buildChunks: func(maskedReq []byte) [][]byte {
				var m map[string]any
				_ = json.Unmarshal(maskedReq, &m)
				p := m["input"].(string)
				mid := len(p) / 2
				return [][]byte{
					mustJSON(t, map[string]any{"event_type": "step.delta", "index": 0, "delta": map[string]any{"text": p[:mid]}}),
					mustJSON(t, map[string]any{"event_type": "step.delta", "index": 0, "delta": map[string]any{"text": p[mid:]}}),
					mustJSON(t, map[string]any{"event_type": "interaction.completed"}),
				}
			},
			wantContains: []string{`SYNTHETIC-QUOTE-\"SECRET\"`, `interaction.completed`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var chunks [][]byte
			var emitted strings.Builder
			readIdx := 0

			host := newFakeHost(func(method string, payload []byte, reply any) error {
				switch method {
				case pluginabi.MethodHostModelExecuteStream:
					var req pluginapi.HostModelExecutionRequest
					if err := json.Unmarshal(payload, &req); err != nil {
						return err
					}
					chunks = tc.buildChunks(req.Body)
					*reply.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{StreamID: "up-1"}
				case pluginabi.MethodHostModelStreamRead:
					out := reply.(*pluginapi.HostModelStreamReadResponse)
					if readIdx < len(chunks) {
						out.Payload = chunks[readIdx]
						readIdx++
					}
					if readIdx == len(chunks) {
						out.Done = true
					}
				case pluginabi.MethodHostStreamEmit:
					var u streamUpdate
					if err := json.Unmarshal(payload, &u); err != nil {
						return err
					}
					emitted.Write(u.Payload)
				}
				return nil
			})

			p := NewPlugin(engine.New(&config.Config{Words: []string{term}}), host)
			_, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
				ExecutorRequest: pluginapi.ExecutorRequest{
					Model:           "test-model",
					Format:          tc.format,
					SourceFormat:    tc.format,
					Stream:          true,
					OriginalRequest: mustJSON(t, tc.reqBody),
				},
				StreamID: "out-1",
			}))
			if err != nil {
				t.Fatalf("execute stream: %v", err)
			}

			select {
			case <-host.closed:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for stream close")
			}

			got := emitted.String()
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("expected %q in stream output:\n%s", want, got)
				}
			}
		})
	}
}

func extractValidSSEJSONFrames(t *testing.T, chunk []byte) []map[string]any {
	t.Helper()
	var frames []map[string]any
	for _, rawLine := range bytes.Split(chunk, []byte("\n")) {
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 || bytes.HasPrefix(line, []byte("event:")) {
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			t.Fatalf("expected SSE data line, got %q in chunk:\n%s", line, chunk)
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if !json.Valid(data) {
			t.Fatalf("expected valid standalone JSON payload per SSE line, got %q", data)
		}
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			t.Fatalf("unmarshal frame %q: %v", data, err)
		}
		frames = append(frames, obj)
	}
	return frames
}

func TestStreamPayloadNormalizerBareJSON(t *testing.T) {
	t.Run("wraps single, multiline, and ndjson bare json for openai-response", func(t *testing.T) {
		n := streamPayloadNormalizer{exitProtocol: config.ProtocolOpenAIResponse}
		single := n.Normalize([]byte(`{"type":"response.created","response":{"id":"r1"}}`))
		if got, want := string(single), "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\n"; got != want {
			t.Fatalf("single: got %q, want %q", got, want)
		}

		pretty := n.Normalize([]byte("{\n  \"type\": \"response.completed\"\n}"))
		if got, want := string(pretty), "data: {\"type\":\"response.completed\"}\n\n"; got != want {
			t.Fatalf("pretty: got %q, want %q", got, want)
		}

		ndjson := n.Normalize([]byte("{\"type\":\"response.created\"}\n{\"type\":\"response.completed\"}\n"))
		wantNDJSON := "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.completed\"}\n\n"
		if got := string(ndjson); got != wantNDJSON {
			t.Fatalf("ndjson: got %q, want %q", got, wantNDJSON)
		}
	})

	t.Run("does not wrap after seeing sse prefix", func(t *testing.T) {
		n := streamPayloadNormalizer{exitProtocol: config.ProtocolOpenAIResponse, contentType: "text/event-stream"}
		first := n.Normalize([]byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\n"))
		if !strings.HasPrefix(string(first), "event: response.created") {
			t.Fatalf("unexpected first SSE chunk: %q", first)
		}
		// Once SSE mode has been observed, a raw JSON fragment must pass through untouched.
		second := []byte(`{"fragment":true}`)
		if got := n.Normalize(second); !bytes.Equal(got, second) {
			t.Fatalf("expected raw chunk after SSE to pass through unchanged, got %q", got)
		}
	})

	t.Run("preserves protocol restrictions for claude and gemini alt", func(t *testing.T) {
		raw := []byte(`{"type":"content_block_delta"}`)
		claude := streamPayloadNormalizer{exitProtocol: config.ProtocolClaude}
		if got := claude.Normalize(raw); !bytes.Equal(got, raw) {
			t.Fatalf("expected claude bare json unchanged, got %q", got)
		}
		geminiAlt := streamPayloadNormalizer{exitProtocol: config.ProtocolGemini, alt: "json"}
		if got := geminiAlt.Normalize(raw); !bytes.Equal(got, raw) {
			t.Fatalf("expected gemini alt=json unchanged, got %q", got)
		}
	})
}

func TestStreamRestoreOpenAIResponseBareJSON(t *testing.T) {
	term := "SYNTHETIC-WS-\"SECRET\""
	eng := engine.New(&config.Config{Words: []string{term}})

	var chunks [][]byte
	var readIdx int
	var emittedChunks [][]byte
	closeCh := make(chan streamUpdate, 1)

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
			placeholder := body["input"].(string)
			mid := len(placeholder) / 2
			chunks = [][]byte{
				mustJSON(t, map[string]any{
					"type":     "response.created",
					"response": map[string]any{"id": "resp_ws_1", "status": "in_progress"},
				}),
				mustJSON(t, map[string]any{
					"type":          "response.output_text.delta",
					"item_id":       "msg_1",
					"output_index":  0,
					"content_index": 0,
					"delta":         placeholder[:mid],
				}),
				mustJSON(t, map[string]any{
					"type":          "response.output_text.delta",
					"item_id":       "msg_1",
					"output_index":  0,
					"content_index": 0,
					"delta":         placeholder[mid:],
				}),
				mustJSON(t, map[string]any{
					"type":     "response.completed",
					"response": map[string]any{"id": "resp_ws_1", "status": "completed"},
				}),
			}
			*reply.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{
				StatusCode: http.StatusOK,
				StreamID:   "up-ws-1",
			}
		case pluginabi.MethodHostModelStreamRead:
			out := reply.(*pluginapi.HostModelStreamReadResponse)
			if readIdx < len(chunks) {
				out.Payload = chunks[readIdx]
				readIdx++
				return nil
			}
			// Simulate CPA WebSocket handler canceling upstream after receiving response.completed.
			out.Error = "context canceled"
			out.Done = true
		case pluginabi.MethodHostStreamEmit:
			var u streamUpdate
			if err := json.Unmarshal(payload, &u); err != nil {
				return err
			}
			emittedChunks = append(emittedChunks, bytes.Clone(u.Payload))
		case pluginabi.MethodHostStreamClose:
			var u streamUpdate
			if err := json.Unmarshal(payload, &u); err != nil {
				return err
			}
			closeCh <- u
		}
		return nil
	})

	p := NewPlugin(eng, host)
	defer p.Shutdown()

	_, err := p.Dispatch(pluginabi.MethodExecutorExecuteStream, mustJSON(t, executorRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:           "gpt-5-codex",
			Format:          config.ProtocolOpenAIResponse,
			SourceFormat:    config.ProtocolOpenAIResponse,
			Stream:          true,
			OriginalRequest: mustJSON(t, map[string]any{"model": "gpt-5-codex", "stream": true, "input": term}),
		},
		StreamID: "out-ws-1",
	}))
	if err != nil {
		t.Fatalf("execute stream: %v", err)
	}

	select {
	case upd := <-closeCh:
		if upd.Error != "" || upd.ErrorDetail != nil {
			t.Fatalf("expected clean close after bare JSON response.completed, got %+v", upd)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream close")
	}

	// Must emit incrementally (response.created, combined restored deltas, response.completed),
	// never buffered into a single concatenated chunk at Finish().
	if len(emittedChunks) != 3 {
		t.Fatalf("expected 3 incremental emits, got %d: %q", len(emittedChunks), emittedChunks)
	}

	var allFrames []map[string]any
	var deltaText strings.Builder
	for _, chunk := range emittedChunks {
		for _, frame := range extractValidSSEJSONFrames(t, chunk) {
			allFrames = append(allFrames, frame)
			if frame["type"] == "response.output_text.delta" {
				deltaText.WriteString(frame["delta"].(string))
			}
		}
	}
	if len(allFrames) != 4 {
		t.Fatalf("expected 4 valid JSON SSE frames, got %d: %#v", len(allFrames), allFrames)
	}
	if allFrames[0]["type"] != "response.created" || allFrames[3]["type"] != "response.completed" {
		t.Fatalf("unexpected frame sequence: %#v", allFrames)
	}
	if deltaText.String() != term {
		t.Fatalf("restored delta text = %q, want %q", deltaText.String(), term)
	}
	st := eng.Status()
	if st.Stats.StreamsFailed != 0 || st.Stats.StreamsRestored != 1 || st.Stats.PlaceholdersRestored < 1 {
		t.Fatalf("unexpected stream stats: %+v", st.Stats)
	}
}
