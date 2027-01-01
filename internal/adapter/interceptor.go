package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type interceptSession struct {
	mu             sync.Mutex
	protocol       string
	model          string
	stream         bool
	captureID      uint64
	hostCallbackID string
	callerScope    string
	given          []string
	startedAt      time.Time

	streamInit   bool
	writer       engine.StreamWriter
	buffer       *sseBuffer
	normalizer   streamPayloadNormalizer
	contentType  string
	upstreamCap  *engine.CaptureBuffer
	restoredCap  *engine.CaptureBuffer
	bytesOut     int
	lastCapFlush time.Time
	captureDirty bool
}

func (p *Plugin) putSession(requestID string, sess *interceptSession) {
	if requestID == "" || sess == nil {
		return
	}
	p.sessionsMu.Lock()
	defer p.sessionsMu.Unlock()
	if p.sessions == nil {
		p.sessions = make(map[string]*interceptSession)
	}
	// Safety cap if a host omits request.complete callbacks.
	if len(p.sessions) >= 1024 {
		cutoff := time.Now().Add(-30 * time.Minute)
		for id, existing := range p.sessions {
			if existing.startedAt.Before(cutoff) {
				delete(p.sessions, id)
			}
		}
	}
	p.sessions[requestID] = sess
}

func (p *Plugin) getSession(requestID string) *interceptSession {
	if requestID == "" {
		return nil
	}
	p.sessionsMu.Lock()
	defer p.sessionsMu.Unlock()
	return p.sessions[requestID]
}

func (p *Plugin) popSession(requestID string) *interceptSession {
	if requestID == "" {
		return nil
	}
	p.sessionsMu.Lock()
	defer p.sessionsMu.Unlock()
	sess := p.sessions[requestID]
	if sess != nil {
		delete(p.sessions, requestID)
	}
	return sess
}

func jsonTerminationResponse(status int, errType, code, msg string) pluginapi.RequestInterceptResponse {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"code":    code,
		},
	})
	return pluginapi.RequestInterceptResponse{
		Terminate:       true,
		StatusCode:      status,
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
		ResponseBody:    body,
	}
}

func (p *Plugin) handleRequestInterceptBefore(req requestInterceptRequest) pluginapi.RequestInterceptResponse {
	protocol := config.NormalizeProtocol(req.SourceFormat)
	requestedModel := strings.TrimSpace(req.RequestedModel)
	if requestedModel == "" {
		requestedModel = strings.TrimSpace(req.Model)
	}
	if !p.engine.Config().AllowsModel(protocol, requestedModel) || !shouldSkipRoute(protocol, req.Stream, req.Body, req.Metadata) {
		return pluginapi.RequestInterceptResponse{}
	}
	if !json.Valid(req.Body) {
		return jsonTerminationResponse(http.StatusBadRequest, "invalid_request_error", "invalid_json", "expected a JSON body")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = requestedModel
	}
	callerScope := strings.TrimSpace(req.CallerScope)
	if callerScope == "" {
		callerScope, _ = req.Metadata[pluginapi.CallerScopeMetadataKey].(string)
	}
	captureID := p.engine.BeginCapture()
	policy := p.engine.Config().ResolvePolicy(protocol, model)
	ctx, cancel := p.withHostContext(req.HostCallbackID, policy.Model.Enabled || policy.Images.Enabled)
	defer cancel()
	masked, given, err := p.engine.MaskRequestWithGiven(ctx, engine.RequestMeta{
		Route:          model,
		Protocol:       protocol,
		Model:          model,
		Stream:         req.Stream,
		HostCallbackID: req.HostCallbackID,
		CaptureID:      captureID,
		CallerScope:    callerScope,
	}, req.Body)
	if err != nil {
		if errors.Is(err, engine.ErrImageUnread) {
			return jsonTerminationResponse(http.StatusBadRequest, "invalid_request_error", "image_redaction_unread", err.Error())
		}
		if errors.Is(err, engine.ErrBlocked) {
			return jsonTerminationResponse(http.StatusBadRequest, "invalid_request_error", "redaction_blocked", err.Error())
		}
		if status, code, ok := classifyContextOrModelError(ctx, err); ok {
			return jsonTerminationResponse(status, "api_error", code, err.Error())
		}
		return jsonTerminationResponse(http.StatusInternalServerError, "api_error", "redaction_error", err.Error())
	}
	p.putSession(req.RequestID, &interceptSession{
		protocol:       protocol,
		model:          model,
		stream:         req.Stream,
		captureID:      captureID,
		hostCallbackID: req.HostCallbackID,
		callerScope:    callerScope,
		given:          given,
		startedAt:      time.Now(),
	})
	return pluginapi.RequestInterceptResponse{Body: masked}
}

func (p *Plugin) handleResponseInterceptAfter(req responseInterceptRequest) pluginapi.ResponseInterceptResponse {
	if req.Kind == pluginapi.ResponseInterceptKindModelList {
		return pluginapi.ResponseInterceptResponse{}
	}
	sess := p.popSession(req.RequestID)
	if sess == nil {
		return pluginapi.ResponseInterceptResponse{}
	}
	callbackID := req.HostCallbackID
	if callbackID == "" {
		callbackID = sess.hostCallbackID
	}
	restored, restoredCount := p.engine.RestoreResponseWithMeta(engine.RequestMeta{
		Protocol:       sess.protocol,
		Model:          sess.model,
		HostCallbackID: callbackID,
		CaptureID:      sess.captureID,
		CallerScope:    sess.callerScope,
		Given:          sess.given,
	}, req.ResponseHeaders.Get("Content-Type"), req.Body)
	if restoredCount == 0 && bytes.Equal(restored, req.Body) {
		return pluginapi.ResponseInterceptResponse{}
	}
	return pluginapi.ResponseInterceptResponse{Body: restored}
}

func (s *interceptSession) initStream(eng *engine.Engine, respHeaders http.Header) {
	if s.streamInit {
		return
	}
	s.streamInit = true
	s.contentType = respHeaders.Get("Content-Type")
	s.buffer = &sseBuffer{headers: writerHeadersForStream(respHeaders, s.protocol, "")}
	s.writer = eng.NewStreamWriterForScope(s.buffer, s.callerScope, s.protocol, s.model)
	if len(s.given) > 0 {
		s.writer.Given(s.given)
	}
	s.normalizer = streamPayloadNormalizer{
		exitProtocol: s.protocol,
		contentType:  s.contentType,
	}
	if s.captureID != 0 {
		limit := engine.MaxCaptureBodyBytes()
		s.upstreamCap = engine.NewCaptureBuffer(limit)
		s.restoredCap = engine.NewCaptureBuffer(limit)
		eng.MarkCaptureStreaming(s.captureID, s.contentType)
	}
}

func (p *Plugin) handleResponseInterceptStreamChunk(req streamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	sess := p.getSession(req.RequestID)
	if sess == nil {
		return pluginapi.StreamChunkInterceptResponse{}
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
		sess.initStream(p.engine, req.ResponseHeaders)
		return pluginapi.StreamChunkInterceptResponse{}
	}
	if !sess.streamInit {
		sess.initStream(p.engine, req.ResponseHeaders)
	}
	if len(req.Body) == 0 {
		return pluginapi.StreamChunkInterceptResponse{}
	}
	if sess.upstreamCap != nil {
		sess.upstreamCap.Write(req.Body)
		sess.captureDirty = true
	}
	payload := sess.normalizer.Normalize(req.Body)
	if _, err := sess.writer.Write(payload); err != nil {
		return pluginapi.StreamChunkInterceptResponse{}
	}
	if sess.buffer.Len() == 0 {
		return pluginapi.StreamChunkInterceptResponse{DropChunk: true}
	}
	outBytes := bytes.Clone(sess.buffer.Bytes())
	sess.bytesOut += len(outBytes)
	if sess.restoredCap != nil {
		sess.restoredCap.Write(outBytes)
		sess.captureDirty = true
	}
	sess.buffer.Reset()
	if sess.captureID != 0 && sess.captureDirty && (sess.lastCapFlush.IsZero() || time.Since(sess.lastCapFlush) >= streamCaptureFlushInterval) {
		upBytes, upTotal, upTrunc := sess.upstreamCap.Snapshot()
		resBytes, resTotal, resTrunc := sess.restoredCap.Snapshot()
		p.engine.RecordStreamCaptureProgress(
			sess.captureID,
			sess.contentType,
			upBytes,
			upTotal,
			upTrunc,
			resBytes,
			resTotal,
			resTrunc,
			sess.writer.Put(),
			sess.writer.Unresolved(),
			time.Since(sess.startedAt),
		)
		sess.lastCapFlush = time.Now()
		sess.captureDirty = false
	}
	return pluginapi.StreamChunkInterceptResponse{Body: outBytes}
}

func (p *Plugin) handleRequestComplete(req requestCompletionRequest) {
	sess := p.popSession(req.RequestID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	callbackID := req.HostCallbackID
	if callbackID == "" {
		callbackID = sess.hostCallbackID
	}
	var completionErr error
	if req.Outcome != pluginapi.RequestCompletionSucceeded {
		msg := strings.TrimSpace(req.Error)
		if msg == "" {
			msg = fmt.Sprintf("request %s", req.Outcome)
		}
		completionErr = errors.New(msg)
	}
	if sess.stream && sess.streamInit && sess.writer != nil {
		sess.writer.Finish()
		if sess.buffer.Len() > 0 {
			outBytes := bytes.Clone(sess.buffer.Bytes())
			sess.bytesOut += len(outBytes)
			if sess.restoredCap != nil {
				sess.restoredCap.Write(outBytes)
			}
			sess.buffer.Reset()
		}
		dur := time.Since(sess.startedAt)
		put := sess.writer.Put()
		unresolved := sess.writer.Unresolved()
		p.engine.RecordStreamRestore(engine.RequestMeta{
			Protocol:       sess.protocol,
			Model:          sess.model,
			Stream:         true,
			HostCallbackID: callbackID,
			CaptureID:      sess.captureID,
		}, sess.bytesOut, put, unresolved, dur, completionErr)
		if sess.captureID != 0 {
			upBytes, upTotal, upTrunc := sess.upstreamCap.Snapshot()
			resBytes, resTotal, resTrunc := sess.restoredCap.Snapshot()
			p.engine.RecordStreamCapture(
				sess.captureID,
				sess.contentType,
				upBytes,
				upTotal,
				upTrunc,
				resBytes,
				resTotal,
				resTrunc,
				put,
				unresolved,
				dur,
				completionErr,
			)
		}
		return
	}
	if completionErr != nil && sess.captureID != 0 {
		p.engine.CaptureError(sess.captureID, completionErr)
	}
}
