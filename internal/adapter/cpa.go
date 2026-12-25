package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// requestPathMetadataKey matches CLIProxyAPI/sdk/cliproxy/executor.RequestPathMetadataKey.
const requestPathMetadataKey = "request_path"

// statusClientClosedRequest matches CPA's 499 status for canceled requests.
const statusClientClosedRequest = 499

type HostCaller interface {
	Call(method string, request, reply any) error
}

type routeRequest struct {
	pluginapi.ModelRouteRequest
	HostCallbackID string `json:"host_callback_id"`
}

type requestInterceptRequest struct {
	pluginapi.RequestInterceptRequest
	HostCallbackID string `json:"host_callback_id"`
}

type responseInterceptRequest struct {
	pluginapi.ResponseInterceptRequest
	HostCallbackID string `json:"host_callback_id"`
}

type streamChunkInterceptRequest struct {
	pluginapi.StreamChunkInterceptRequest
	HostCallbackID string `json:"host_callback_id"`
}

type requestCompletionRequest struct {
	pluginapi.RequestCompletion
	HostCallbackID string `json:"host_callback_id"`
}

type executorRequest struct {
	pluginapi.ExecutorRequest
	HostCallbackID string `json:"host_callback_id"`
	StreamID       string `json:"stream_id"`
}

type managementRequest struct {
	pluginapi.ManagementRequest
	HostCallbackID string `json:"host_callback_id"`
}

type modelRequest struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string   `json:"host_callback_id"`
	CaptureID      uint64   `json:"-"`
	Given          []string `json:"-"`
}

type streamUpdate struct {
	StreamID    string           `json:"stream_id"`
	Payload     []byte           `json:"payload,omitempty"`
	Error       string           `json:"error,omitempty"`
	ErrorDetail *pluginabi.Error `json:"error_detail,omitempty"`
}

type Plugin struct {
	engine            *engine.Engine
	host              HostCaller
	hostSchemaVersion atomic.Uint32
	sessionsMu        sync.Mutex
	sessions          map[string]*interceptSession
	lifecycleMu       sync.RWMutex
	lifecycleCtx      context.Context
	lifecycleCancel   context.CancelFunc
}

func NewPlugin(eng *engine.Engine, host HostCaller) *Plugin {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Plugin{
		engine:          eng,
		host:            host,
		sessions:        make(map[string]*interceptSession),
		lifecycleCtx:    ctx,
		lifecycleCancel: cancel,
	}
	if eng != nil && host != nil {
		eng.SetLogger(func(level, callbackID, msg string, fields map[string]any) {
			req := map[string]any{
				"level":   level,
				"message": msg,
			}
			if callbackID != "" {
				req["host_callback_id"] = callbackID
			}
			if len(fields) > 0 {
				req["fields"] = fields
			}
			_ = host.Call(pluginabi.MethodHostLog, req, nil)
		})
	}
	return p
}

func (p *Plugin) requestContext() context.Context {
	if p == nil {
		return context.Background()
	}
	p.lifecycleMu.RLock()
	ctx := p.lifecycleCtx
	p.lifecycleMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (p *Plugin) ensureLifecycleContext() {
	if p == nil {
		return
	}
	p.lifecycleMu.Lock()
	if p.lifecycleCtx == nil || p.lifecycleCtx.Err() != nil {
		p.lifecycleCtx, p.lifecycleCancel = context.WithCancel(context.Background())
	}
	p.lifecycleMu.Unlock()
}

// withHostContext links model-enabled request work to CPA v11+ host.context.wait
// cancellation signals without adding RPC overhead to fast rules-only paths.
func (p *Plugin) withHostContext(callbackID string, modelEnabled bool) (context.Context, context.CancelFunc) {
	base := p.requestContext()
	if !modelEnabled || p == nil || p.host == nil || strings.TrimSpace(callbackID) == "" || p.hostSchemaVersion.Load() < pluginabi.SchemaVersionSchedulerPickCancel {
		return base, func() {}
	}
	ctx, cancel := context.WithCancelCause(base)
	go func() {
		var resp pluginapi.HostContextWaitResponse
		err := p.host.Call(pluginabi.MethodHostContextWait, pluginapi.HostContextWaitRequest{
			HostCallbackID: callbackID,
		}, &resp)
		if err == nil && resp.Done {
			if isHostDeadlineExceeded(resp) {
				cancel(context.DeadlineExceeded)
				return
			}
			cancel(context.Canceled)
		}
	}()
	return ctx, func() { cancel(nil) }
}

func isHostDeadlineExceeded(resp pluginapi.HostContextWaitResponse) bool {
	return strings.EqualFold(strings.TrimSpace(resp.Reason), "deadline_exceeded") ||
		strings.Contains(strings.ToLower(resp.Error), "deadline exceeded")
}

func classifyContextOrModelError(ctx context.Context, err error) (status int, code string, ok bool) {
	if errors.Is(err, context.DeadlineExceeded) || (errors.Is(err, context.Canceled) && ctx != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded)) {
		return http.StatusGatewayTimeout, pluginabi.ErrorCodeRequestScoped, true
	}
	if errors.Is(err, context.Canceled) {
		return statusClientClosedRequest, pluginabi.ErrorCodeConnectionLifecycle, true
	}
	if errors.Is(err, engine.ErrModelUnavailable) || errors.Is(err, engine.ErrImageReaderUnavailable) {
		return http.StatusServiceUnavailable, pluginabi.ErrorCodeRequestScoped, true
	}
	return 0, "", false
}

func (p *Plugin) Shutdown() {
	if p == nil {
		return
	}
	p.lifecycleMu.Lock()
	cancel := p.lifecycleCancel
	p.lifecycleCancel = nil
	p.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.sessionsMu.Lock()
	clear(p.sessions)
	p.sessionsMu.Unlock()
	if p.engine != nil {
		p.engine.Close()
	}
}

// Request is one plugin invocation payload: JSON bytes on ABI 1, or the decoder
// of an ABI 2 frame whose byte fields stay raw segments.
type Request struct {
	raw    []byte
	decode func(any) error
}

// JSONRequest wraps an ABI 1 JSON payload.
func JSONRequest(raw []byte) Request { return Request{raw: raw} }

// FrameRequest wraps the decoder of an ABI 2 frame.
func FrameRequest(decode func(any) error) Request { return Request{decode: decode} }

func (r Request) Decode(dst any) error {
	if r.decode != nil {
		return r.decode(dst)
	}
	if len(r.raw) == 0 {
		return nil
	}
	return json.Unmarshal(r.raw, dst)
}

// Dispatch is the ABI 1 entry point: the request is the JSON payload carried by
// the host envelope.
func (p *Plugin) Dispatch(method string, input []byte) (any, error) {
	return p.DispatchRequest(method, JSONRequest(input))
}

// DispatchRequest runs one plugin method for whichever ABI delivered it.
func (p *Plugin) DispatchRequest(method string, request Request) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		p.ensureLifecycleContext()
		var lifecycle struct {
			Config        []byte `json:"config_yaml"`
			SchemaVersion uint32 `json:"schema_version"`
		}
		if err := request.Decode(&lifecycle); err != nil {
			return nil, err
		}
		p.hostSchemaVersion.Store(lifecycle.SchemaVersion)
		cfg, err := config.Parse(lifecycle.Config)
		if err != nil {
			return nil, err
		}
		p.engine.Update(cfg)
		protocols := config.SupportedProtocols()
		return map[string]any{
			"schema_version": negotiatedSchemaVersion(p.hostSchemaVersion.Load()),
			"metadata":       config.Metadata(),
			"capabilities": map[string]any{
				"model_router":                                    true,
				"executor":                                        true,
				"executor_model_scope":                            "static",
				"executor_input_formats":                          protocols,
				"executor_output_formats":                         protocols,
				"request_interceptor":                             true,
				"request_interceptor_omit_body_after":             true,
				"request_lifecycle_plugin":                        true,
				"response_interceptor":                            true,
				"response_interceptor_omit_request_bodies":        true,
				"response_stream_interceptor":                     true,
				"stream_chunk_omit_request_bodies_on_header_init": true,
				"management_api":                                  true,
			},
		}, nil
	case pluginabi.MethodPluginQuiesce:
		return nil, nil
	case pluginabi.MethodPluginShutdown:
		p.Shutdown()
		return nil, nil
	case pluginabi.MethodExecutorIdentifier:
		return map[string]string{"identifier": config.PluginID}, nil
	case pluginabi.MethodModelRoute:
		var req routeRequest
		if err := request.Decode(&req); err != nil {
			return nil, err
		}
		protocol := config.NormalizeProtocol(req.SourceFormat)
		if !p.engine.Config().AllowsModel(protocol, req.RequestedModel) || shouldSkipRoute(protocol, req.Stream, req.Body, req.Metadata) {
			return pluginapi.ModelRouteResponse{}, nil
		}
		return pluginapi.ModelRouteResponse{
			Handled:    true,
			TargetKind: pluginapi.ModelRouteTargetSelf,
		}, nil
	case pluginabi.MethodRequestInterceptBefore:
		var req requestInterceptRequest
		if err := request.Decode(&req); err != nil {
			return nil, err
		}
		return p.handleRequestInterceptBefore(req), nil
	case pluginabi.MethodRequestInterceptAfter:
		return pluginapi.RequestInterceptResponse{}, nil
	case pluginabi.MethodResponseInterceptAfter:
		var req responseInterceptRequest
		if err := request.Decode(&req); err != nil {
			return nil, err
		}
		return p.handleResponseInterceptAfter(req), nil
	case pluginabi.MethodResponseInterceptStreamChunk:
		var req streamChunkInterceptRequest
		if err := request.Decode(&req); err != nil {
			return nil, err
		}
		return p.handleResponseInterceptStreamChunk(req), nil
	case pluginabi.MethodRequestComplete:
		var req requestCompletionRequest
		if err := request.Decode(&req); err != nil {
			return nil, err
		}
		p.handleRequestComplete(req)
		return map[string]any{}, nil
	case pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream:
		var req executorRequest
		if err := request.Decode(&req); err != nil {
			return nil, err
		}
		stream := method == pluginabi.MethodExecutorExecuteStream
		masked, err := p.prepareModelRequest(req, stream)
		if err != nil {
			return nil, err
		}
		if stream {
			if req.StreamID == "" {
				p.engine.CaptureError(masked.CaptureID, fmt.Errorf("missing executor stream ID"))
				return nil, fmt.Errorf("missing executor stream ID")
			}
			var upstream pluginapi.HostModelStreamResponse
			if err := p.host.Call(pluginabi.MethodHostModelExecuteStream, masked, &upstream); err != nil {
				p.engine.CaptureError(masked.CaptureID, err)
				return nil, err
			}
			headers := streamResponseHeaders(upstream.Headers, masked.ExitProtocol, masked.Alt)
			go p.forwardStream(upstream.StreamID, req.StreamID, masked.ExitProtocol, masked.Model, masked.HostCallbackID, masked.CallerScope, masked.Alt, headers, masked.CaptureID, masked.Given)
			return map[string]any{"headers": headers}, nil
		}
		var reply pluginapi.HostModelExecutionResponse
		if err := p.host.Call(pluginabi.MethodHostModelExecute, masked, &reply); err != nil {
			p.engine.CaptureError(masked.CaptureID, err)
			return nil, err
		}
		restored, _ := p.engine.RestoreResponseWithMeta(engine.RequestMeta{
			Protocol:       masked.ExitProtocol,
			Model:          masked.Model,
			HostCallbackID: masked.HostCallbackID,
			CaptureID:      masked.CaptureID,
			CallerScope:    masked.CallerScope,
			Given:          masked.Given,
		}, reply.Headers.Get("Content-Type"), reply.Body)
		return pluginapi.ExecutorResponse{
			Payload: restored,
			Headers: restoredHeaders(reply.Headers),
		}, nil
	case pluginabi.MethodManagementRegister:
		return managementRegistrationResponse(), nil
	case pluginabi.MethodManagementHandle:
		var req managementRequest
		if err := request.Decode(&req); err != nil {
			return nil, err
		}
		return p.handleManagement(req), nil
	case pluginabi.MethodExecutorCountTokens:
		return nil, pluginabi.NewError(
			pluginabi.ErrorCodeNotImplemented,
			"count_tokens is not supported yet",
			http.StatusNotImplemented,
		)
	default:
		return nil, fmt.Errorf("unknown method %q", method)
	}
}

func negotiatedSchemaVersion(hostVersion uint32) uint32 {
	if hostVersion == 0 || hostVersion >= pluginabi.SchemaVersion {
		return pluginabi.SchemaVersion
	}
	return hostVersion
}

// shouldSkipRoute routes all non-streaming requests through CPA's native
// request/response interceptors (avoiding a host.model.execute hop and keeping
// Home mode working) while reserving model_router + executor for streaming
// paths that need writer.Finish() before the downstream SSE stream closes.
func shouldSkipRoute(protocol string, stream bool, body []byte, metadata map[string]any) bool {
	if !stream {
		return true
	}
	if reqPath, _ := metadata[requestPathMetadataKey].(string); strings.HasSuffix(strings.TrimSpace(reqPath), "/count_tokens") {
		return true
	}
	if protocol == config.ProtocolInteractions && isInteractionsAgentRequest(body) {
		return true
	}
	if protocol == config.ProtocolOpenAIDecisions {
		return true
	}
	return false
}

func isInteractionsAgentRequest(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var payload struct {
		Model string `json:"model"`
		Agent string `json:"agent"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	return strings.TrimSpace(payload.Agent) != "" && strings.TrimSpace(payload.Model) == ""
}
