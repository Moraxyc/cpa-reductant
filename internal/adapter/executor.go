package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func (p *Plugin) prepareModelRequest(request executorRequest, stream bool) (modelRequest, error) {
	body := request.OriginalRequest
	if len(body) == 0 {
		body = request.Payload
	}
	if !json.Valid(body) {
		return modelRequest{}, pluginabi.NewError("invalid_json", "expected a JSON body", http.StatusBadRequest)
	}
	entryProtocol := config.NormalizeProtocol(request.SourceFormat)
	if entryProtocol == "" {
		entryProtocol = config.NormalizeProtocol(request.Format)
	}
	if entryProtocol == "" {
		entryProtocol = config.DefaultProtocol
	}
	exitProtocol := config.NormalizeProtocol(request.Format)
	if exitProtocol == "" {
		exitProtocol = entryProtocol
	}
	callerScope, _ := request.Metadata[pluginapi.CallerScopeMetadataKey].(string)
	captureID := p.engine.BeginCapture()
	policy := p.engine.Config().ResolvePolicy(entryProtocol, request.Model)
	ctx, cancel := p.withHostContext(request.HostCallbackID, policy.Model.Enabled || policy.Images.Enabled)
	defer cancel()
	masked, given, err := p.engine.MaskRequestWithGiven(ctx, engine.RequestMeta{
		Route:          request.Model,
		Protocol:       entryProtocol,
		Model:          request.Model,
		Stream:         stream,
		HostCallbackID: request.HostCallbackID,
		CaptureID:      captureID,
		CallerScope:    callerScope,
	}, body)
	if err != nil {
		if errors.Is(err, engine.ErrImageUnread) {
			return modelRequest{}, pluginabi.NewError("image_redaction_unread", err.Error(), http.StatusBadRequest)
		}
		if errors.Is(err, engine.ErrBlocked) {
			return modelRequest{}, pluginabi.NewError("redaction_blocked", err.Error(), http.StatusBadRequest)
		}
		if status, code, ok := classifyContextOrModelError(ctx, err); ok {
			return modelRequest{}, pluginabi.NewError(code, err.Error(), status)
		}
		return modelRequest{}, err
	}
	reqPath, _ := request.Metadata[requestPathMetadataKey].(string)
	return modelRequest{
		HostCallbackID: request.HostCallbackID,
		CaptureID:      captureID,
		Given:          given,
		HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
			EntryProtocol: entryProtocol,
			ExitProtocol:  exitProtocol,
			Model:         request.Model,
			Stream:        stream,
			Body:          masked,
			Headers:       request.Headers,
			Query:         request.Query,
			Alt:           request.Alt,
			Path:          strings.TrimSpace(reqPath),
			CallerScope:   callerScope,
		},
	}, nil
}

func (p *Plugin) forwardStream(upstreamID, outputID, exitProtocol, model, callbackID, callerScope, alt string, headers http.Header, captureID uint64, given []string) {
	update := streamUpdate{StreamID: outputID}
	if err := p.restoreStream(upstreamID, outputID, exitProtocol, model, callbackID, callerScope, alt, headers, captureID, given); err != nil {
		update.Error = err.Error()
		var abiErr *pluginabi.Error
		if errors.As(err, &abiErr) && abiErr != nil {
			update.ErrorDetail = abiErr
		}
	}
	_ = p.host.Call(pluginabi.MethodHostStreamClose, update, nil)
}

func (p *Plugin) restoreStream(upstreamID, outputID, exitProtocol, model, callbackID, callerScope, alt string, headers http.Header, captureID uint64, given []string) error {
	start := time.Now()
	stream := pluginapi.HostModelStreamCloseRequest{StreamID: upstreamID}
	defer func() { _ = p.host.Call(pluginabi.MethodHostModelStreamClose, stream, nil) }()

	buffer := &sseBuffer{headers: writerHeadersForStream(headers, exitProtocol, alt)}
	writer := p.engine.NewStreamWriterForScope(buffer, callerScope, exitProtocol, model)
	if len(given) > 0 {
		writer.Given(given)
	}
	contentType := headers.Get("Content-Type")
	normalizer := streamPayloadNormalizer{
		exitProtocol: exitProtocol,
		alt:          alt,
		contentType:  contentType,
	}
	var upstreamCap, restoredCap *engine.CaptureBuffer
	var lastCaptureFlush time.Time
	captureDirty := false
	if captureID != 0 {
		limit := engine.MaxCaptureBodyBytes()
		upstreamCap = engine.NewCaptureBuffer(limit)
		restoredCap = engine.NewCaptureBuffer(limit)
		p.engine.MarkCaptureStreaming(captureID, contentType)
	}
	var bytesOut int
	var streamErr error
	defer func() {
		dur := time.Since(start)
		put := writer.Put()
		unresolved := writer.Unresolved()
		p.engine.RecordStreamRestore(engine.RequestMeta{
			Protocol:       exitProtocol,
			Model:          model,
			Stream:         true,
			HostCallbackID: callbackID,
			CaptureID:      captureID,
		}, bytesOut, put, unresolved, dur, streamErr)
		if captureID != 0 {
			upBytes, upTotal, upTrunc := upstreamCap.Snapshot()
			resBytes, resTotal, resTrunc := restoredCap.Snapshot()
			p.engine.RecordStreamCapture(
				captureID,
				contentType,
				upBytes,
				upTotal,
				upTrunc,
				resBytes,
				resTotal,
				resTrunc,
				put,
				unresolved,
				dur,
				streamErr,
			)
		}
	}()

	terminalEmitted := false
	var terminalBuf []byte

	for {
		var chunk pluginapi.HostModelStreamReadResponse
		if err := p.host.Call(
			pluginabi.MethodHostModelStreamRead,
			pluginapi.HostModelStreamReadRequest{StreamID: stream.StreamID},
			&chunk,
		); err != nil {
			if terminalEmitted && isPostTerminalStreamCloseErr(err) {
				return nil
			}
			streamErr = classifyStreamError(err)
			return streamErr
		}
		if chunk.Error != "" {
			if terminalEmitted && isPostTerminalStreamCloseMsg(chunk.Error) {
				return nil
			}
			streamErr = classifyStreamErrorMsg(chunk.Error)
			return streamErr
		}
		if len(chunk.Payload) != 0 {
			if upstreamCap != nil {
				upstreamCap.Write(chunk.Payload)
				captureDirty = true
			}
			payload := normalizer.Normalize(chunk.Payload)
			if _, err := writer.Write(payload); err != nil {
				streamErr = err
				return err
			}
		}
		if chunk.Done {
			writer.Finish()
		}
		if buffer.Len() > 0 {
			outBytes := buffer.Bytes()
			chunkIsTerminal := !terminalEmitted && observePluginTerminalChunk(outBytes, &terminalBuf)
			if err := p.host.Call(
				pluginabi.MethodHostStreamEmit,
				streamUpdate{StreamID: outputID, Payload: outBytes},
				nil,
			); err != nil {
				if terminalEmitted && isPostTerminalStreamCloseErr(err) {
					return nil
				}
				streamErr = classifyStreamError(err)
				return streamErr
			}
			bytesOut += len(outBytes)
			if restoredCap != nil {
				restoredCap.Write(outBytes)
				captureDirty = true
			}
			if chunkIsTerminal {
				terminalEmitted = true
				terminalBuf = nil
			}
			buffer.Reset()
		}
		if chunk.Done {
			return nil
		}
		if captureID != 0 && captureDirty && (lastCaptureFlush.IsZero() || time.Since(lastCaptureFlush) >= streamCaptureFlushInterval) {
			upBytes, upTotal, upTrunc := upstreamCap.Snapshot()
			resBytes, resTotal, resTrunc := restoredCap.Snapshot()
			p.engine.RecordStreamCaptureProgress(
				captureID,
				contentType,
				upBytes,
				upTotal,
				upTrunc,
				resBytes,
				resTotal,
				resTrunc,
				writer.Put(),
				writer.Unresolved(),
				time.Since(start),
			)
			lastCaptureFlush = time.Now()
			captureDirty = false
		}
	}
}

const maxTerminalLineBuf = 64 << 10

// observePluginTerminalChunk tracks completion frames that allow CPA v8.1.15+
// handlers to cancel the plugin stream early once delivered downstream.
// Bare finish_reason chunks are intentionally excluded so trailing usage chunks
// before data: [DONE] are not masked as post-terminal closes.
func observePluginTerminalChunk(payload []byte, lineBuf *[]byte) bool {
	if len(payload) == 0 {
		return false
	}
	if lineBuf == nil || (len(*lineBuf) == 0 && payload[len(payload)-1] == '\n') {
		return isPluginTerminalChunk(payload)
	}
	*lineBuf = append(*lineBuf, payload...)
	for {
		idx := bytes.IndexByte(*lineBuf, '\n')
		if idx < 0 {
			break
		}
		line := (*lineBuf)[:idx+1]
		*lineBuf = (*lineBuf)[idx+1:]
		if isPluginTerminalChunk(line) {
			return true
		}
	}
	if len(*lineBuf) > 0 {
		trimmed := bytes.TrimSpace(*lineBuf)
		if bytes.Equal(trimmed, []byte("data: [DONE]")) || bytes.Equal(trimmed, []byte("[DONE]")) {
			*lineBuf = nil
			return true
		}
		if rawJSON := extractSSEJSONLine(trimmed); len(rawJSON) > 0 && json.Valid(rawJSON) {
			matched := isTerminalEventJSON(rawJSON)
			*lineBuf = nil
			return matched
		}
		if len(*lineBuf) > maxTerminalLineBuf {
			*lineBuf = nil
		}
	}
	return false
}

func isPluginTerminalChunk(chunk []byte) bool {
	remaining := chunk
	for len(remaining) > 0 {
		var line []byte
		if idx := bytes.IndexByte(remaining, '\n'); idx >= 0 {
			line = remaining[:idx]
			remaining = remaining[idx+1:]
		} else {
			line = remaining
			remaining = nil
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if bytes.Equal(trimmed, []byte("data: [DONE]")) || bytes.Equal(trimmed, []byte("[DONE]")) {
			return true
		}
		if rawJSON := extractSSEJSONLine(trimmed); len(rawJSON) > 0 && isTerminalEventJSON(rawJSON) {
			return true
		}
	}
	return false
}

func extractSSEJSONLine(trimmed []byte) []byte {
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		trimmed = bytes.TrimSpace(trimmed[len("data:"):])
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	return trimmed
}

func isTerminalEventJSON(rawJSON []byte) bool {
	if !bytes.Contains(rawJSON, []byte("response.completed")) &&
		!bytes.Contains(rawJSON, []byte("response.done")) &&
		!bytes.Contains(rawJSON, []byte("response.incomplete")) &&
		!bytes.Contains(rawJSON, []byte("message_stop")) &&
		!bytes.Contains(rawJSON, []byte("interaction.complet")) &&
		!bytes.Contains(rawJSON, []byte("interaction.done")) {
		return false
	}
	var ev struct {
		Type      string `json:"type"`
		EventType string `json:"event_type"`
	}
	if err := json.Unmarshal(rawJSON, &ev); err != nil {
		return false
	}
	switch ev.Type {
	case "response.completed", "response.done", "response.incomplete", "message_stop",
		"interaction.complete", "interaction.completed", "interaction.done":
		return true
	}
	switch ev.EventType {
	case "interaction.complete", "interaction.completed", "interaction.done":
		return true
	}
	return false
}

func isPostTerminalStreamCloseErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return isPostTerminalStreamCloseMsg(err.Error())
}

func isPostTerminalStreamCloseMsg(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	return strings.Contains(lower, "context canceled") ||
		strings.Contains(lower, "is not open") ||
		strings.Contains(lower, "callback instance is closed")
}

func classifyStreamError(err error) error {
	if err == nil {
		return nil
	}
	var abiErr *pluginabi.Error
	if errors.As(err, &abiErr) && abiErr != nil {
		return err
	}
	lower := strings.ToLower(err.Error())
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(lower, "deadline exceeded") {
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, err.Error(), http.StatusGatewayTimeout)
	}
	if errors.Is(err, context.Canceled) || strings.Contains(lower, "context canceled") {
		return pluginabi.NewError(pluginabi.ErrorCodeConnectionLifecycle, err.Error(), statusClientClosedRequest)
	}
	return err
}

func classifyStreamErrorMsg(msg string) error {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "deadline exceeded") {
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("upstream stream: %s", msg), http.StatusGatewayTimeout)
	}
	if strings.Contains(lower, "context canceled") {
		return pluginabi.NewError(pluginabi.ErrorCodeConnectionLifecycle, fmt.Sprintf("upstream stream: %s", msg), statusClientClosedRequest)
	}
	return fmt.Errorf("upstream stream: %s", msg)
}
