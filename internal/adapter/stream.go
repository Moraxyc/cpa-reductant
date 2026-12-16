package adapter

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
)

const streamCaptureFlushInterval = 250 * time.Millisecond

type streamPayloadNormalizer struct {
	exitProtocol string
	alt          string
	contentType  string
	sawSSE       bool
}

func (n *streamPayloadNormalizer) Normalize(payload []byte) []byte {
	if len(payload) == 0 || engine.IsBinaryContentType(n.contentType) {
		return payload
	}
	if n.exitProtocol == config.ProtocolGemini && strings.TrimSpace(n.alt) != "" {
		return payload
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return payload
	}
	if startsWithSSEPrefix(trimmed) {
		n.sawSSE = true
		return normalizeSSELineChunk(payload, trimmed)
	}
	if !allowsBareJSONStreamWrap(n.exitProtocol, n.alt) || n.sawSSE {
		return payload
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return payload
	}
	if json.Valid(trimmed) {
		return wrapSSEDataFrame(trimmed)
	}
	if bytes.IndexByte(trimmed, '\n') < 0 {
		return payload
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	var out bytes.Buffer
	for _, rawLine := range lines {
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 {
			continue
		}
		if (line[0] != '{' && line[0] != '[') || !json.Valid(line) {
			return payload
		}
		out.Write(wrapSSEDataFrame(line))
	}
	if out.Len() == 0 {
		return payload
	}
	return out.Bytes()
}

// normalizeSSELineChunk ensures line-delimited SSE chunks (such as Codex/xAI
// scanner lines emitted without trailing newlines) carry valid line and event
// boundaries for redact.Writer while leaving partial multi-chunk payloads intact.
func normalizeSSELineChunk(payload, trimmed []byte) []byte {
	if bytes.HasSuffix(payload, []byte("\n\n")) || bytes.HasSuffix(payload, []byte("\r\n\r\n")) {
		return payload
	}
	if bytes.IndexByte(trimmed, '\n') < 0 {
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			data := bytes.TrimSpace(trimmed[len("data:"):])
			if bytes.Equal(data, []byte("[DONE]")) || ((len(data) > 0 && (data[0] == '{' || data[0] == '[')) && json.Valid(data)) {
				out := make([]byte, 0, len(trimmed)+2)
				out = append(out, trimmed...)
				out = append(out, '\n', '\n')
				return out
			}
			return payload
		}
		// Single header/comment line (event:, id:, retry:, :) emitted without '\n'.
		out := make([]byte, 0, len(trimmed)+1)
		out = append(out, trimmed...)
		out = append(out, '\n')
		return out
	}
	// Multi-line chunk (e.g. "event: ...\ndata: {...}") missing its blank-line terminator.
	lastNL := bytes.LastIndexByte(trimmed, '\n')
	lastLine := bytes.TrimSpace(trimmed[lastNL+1:])
	if bytes.HasPrefix(lastLine, []byte("data:")) {
		data := bytes.TrimSpace(lastLine[len("data:"):])
		if bytes.Equal(data, []byte("[DONE]")) || ((len(data) > 0 && (data[0] == '{' || data[0] == '[')) && json.Valid(data)) {
			if bytes.HasSuffix(payload, []byte("\n")) {
				return append(bytes.Clone(payload), '\n')
			}
			return append(bytes.Clone(payload), '\n', '\n')
		}
	}
	return payload
}

// allowsBareJSONStreamWrap only permits protocols whose CPA downstream consumer or same-format translator accepts SSE data frames.
func allowsBareJSONStreamWrap(exitProtocol, alt string) bool {
	switch exitProtocol {
	case config.ProtocolOpenAI, config.ProtocolOpenAIResponse, config.ProtocolInteractions:
		return true
	case config.ProtocolGemini:
		return strings.TrimSpace(alt) == ""
	default:
		return false
	}
}

func startsWithSSEPrefix(b []byte) bool {
	return bytes.HasPrefix(b, []byte("data:")) ||
		bytes.HasPrefix(b, []byte("event:")) ||
		bytes.HasPrefix(b, []byte(":")) ||
		bytes.HasPrefix(b, []byte("id:")) ||
		bytes.HasPrefix(b, []byte("retry:"))
}

func wrapSSEDataFrame(rawJSON []byte) []byte {
	var data []byte
	if bytes.ContainsAny(rawJSON, "\r\n") {
		var compact bytes.Buffer
		if err := json.Compact(&compact, rawJSON); err == nil {
			data = compact.Bytes()
		}
	}
	if data == nil {
		data = rawJSON
	}
	out := make([]byte, 0, len("data: ")+len(data)+len("\n\n"))
	out = append(out, "data: "...)
	out = append(out, data...)
	out = append(out, "\n\n"...)
	return out
}

func streamResponseHeaders(upstream http.Header, exitProtocol, alt string) http.Header {
	headers := restoredHeaders(upstream)
	if headers == nil {
		headers = make(http.Header)
	}
	ct := headers.Get("Content-Type")
	if ct == "" && !engine.IsBinaryContentType(ct) {
		if !(exitProtocol == config.ProtocolGemini && strings.TrimSpace(alt) != "") {
			headers.Set("Content-Type", "text/event-stream")
		}
	}
	return headers
}

func writerHeadersForStream(headers http.Header, exitProtocol, alt string) http.Header {
	out := make(http.Header)
	if enc := headers.Get("Content-Encoding"); enc != "" {
		out.Set("Content-Encoding", enc)
	}
	ct := headers.Get("Content-Type")
	if engine.IsBinaryContentType(ct) {
		out.Set("Content-Type", ct)
		return out
	}
	if exitProtocol == config.ProtocolGemini && strings.TrimSpace(alt) != "" {
		if strings.Contains(strings.ToLower(ct), "event-stream") {
			out.Set("Content-Type", "text/event-stream")
		} else {
			out.Set("Content-Type", "application/json")
		}
		return out
	}
	out.Set("Content-Type", "text/event-stream")
	return out
}

func restoredHeaders(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	out := headers.Clone()
	out.Del("Content-Length")
	return out
}

type sseBuffer struct {
	bytes.Buffer
	headers http.Header
}

func (b *sseBuffer) Header() http.Header { return b.headers }
func (*sseBuffer) WriteHeader(int)       {}
