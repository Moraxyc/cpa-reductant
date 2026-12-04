package adapter

import (
	"encoding/json"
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
