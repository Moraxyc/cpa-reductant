package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/yetone/magpie/pkg/imgmask"
)

type hostCall struct {
	method  string
	payload []byte
}

type fakeHost struct {
	mu      sync.Mutex
	calls   []hostCall
	handler func(method string, payload []byte, reply any) error
	closed  chan struct{}
}

func newFakeHost(handler func(method string, payload []byte, reply any) error) *fakeHost {
	return &fakeHost{
		handler: handler,
		closed:  make(chan struct{}),
	}
}

func (f *fakeHost) Call(method string, request, reply any) error {
	raw, err := json.Marshal(request)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.calls = append(f.calls, hostCall{method: method, payload: raw})
	f.mu.Unlock()

	if f.handler != nil && method != pluginabi.MethodHostLog {
		if err := f.handler(method, raw, reply); err != nil {
			return err
		}
	}
	if method == pluginabi.MethodHostStreamClose {
		var u streamUpdate
		if json.Unmarshal(raw, &u) == nil && u.StreamID == "out-1" {
			select {
			case <-f.closed:
			default:
				close(f.closed)
			}
		}
	}
	return nil
}

func (f *fakeHost) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.method != pluginabi.MethodHostLog {
			n++
		}
	}
	return n
}

func (f *fakeHost) logCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.method == pluginabi.MethodHostLog {
			n++
		}
	}
	return n
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestModelRouteSupportedAndSkippedCases(t *testing.T) {
	p := NewPlugin(engine.New(nil), newFakeHost(nil))
	reg, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"config_yaml": []byte("words: [SYNTHETIC-TEST]\n"),
	}))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	caps := reg.(map[string]any)["capabilities"].(map[string]any)
	inputs := caps["executor_input_formats"].([]string)
	outputs := caps["executor_output_formats"].([]string)
	if len(inputs) != len(config.SupportedProtocols()) || len(outputs) != len(config.SupportedProtocols()) {
		t.Fatalf("unexpected formats: in=%v out=%v", inputs, outputs)
	}

	for _, capKey := range []string{"request_interceptor", "request_interceptor_omit_body_after", "request_lifecycle_plugin", "response_interceptor", "response_interceptor_omit_request_bodies", "response_stream_interceptor", "stream_chunk_omit_request_bodies_on_header_init"} {
		if caps[capKey] != true {
			t.Fatalf("expected capability %s=true, got %#v", capKey, caps[capKey])
		}
	}

	for _, format := range config.SupportedProtocols() {
		if format == config.ProtocolOpenAIDecisions {
			continue
		}
		resp, err := p.Dispatch(pluginabi.MethodModelRoute, mustJSON(t, routeRequest{
			ModelRouteRequest: pluginapi.ModelRouteRequest{
				SourceFormat:   format,
				RequestedModel: "any-model",
				Stream:         true,
				Body:           []byte(`{"model":"any-model"}`),
			},
		}))
		if err != nil || !resp.(pluginapi.ModelRouteResponse).Handled {
			t.Fatalf("expected streaming %q to be handled, got %#v, err=%v", format, resp, err)
		}
	}

	skipCases := []struct {
		name string
		req  routeRequest
	}{
		{
			name: "claude non-stream",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   config.ProtocolClaude,
					RequestedModel: "claude-sonnet-test",
					Stream:         false,
					Body:           []byte(`{"model":"claude-sonnet-test","messages":[]}`),
				},
			},
		},
		{
			name: "openai responses compact",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   config.ProtocolOpenAIResponse,
					RequestedModel: "gpt-5-codex",
					Stream:         false,
					Alt:            "responses/compact",
					Body:           []byte(`{"model":"gpt-5-codex","input":[]}`),
				},
			},
		},
		{
			name: "claude count_tokens",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   config.ProtocolClaude,
					RequestedModel: "claude-sonnet-test",
					Body:           []byte(`{"model":"claude-sonnet-test","messages":[]}`),
					Metadata:       map[string]any{requestPathMetadataKey: "/v1/messages/count_tokens"},
				},
			},
		},
		{
			name: "interactions agent stream",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   config.ProtocolInteractions,
					RequestedModel: "deep-research-agent",
					Stream:         true,
					Body:           []byte(`{"agent":"deep-research-agent","input":"hi"}`),
				},
			},
		},
		{
			name: "gemini non-stream generateContent",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   config.ProtocolGemini,
					RequestedModel: "gemini-2.5-flash",
					Stream:         false,
					Body:           []byte(`{"contents":[]}`),
				},
			},
		},
		{
			name: "gemini generateContentRequest",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   config.ProtocolGemini,
					RequestedModel: "gemini-2.5-flash",
					Stream:         false,
					Body:           []byte(`{"generateContentRequest":{"contents":[]}}`),
				},
			},
		},
		{
			name: "openai decisions",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   config.ProtocolOpenAIDecisions,
					RequestedModel: "gpt-5-decisions",
					Stream:         true,
					Body:           []byte(`{"model":"gpt-5-decisions","input":"hi","questions":[]}`),
					Metadata:       map[string]any{requestPathMetadataKey: "/v1/decisions"},
				},
			},
		},
		{
			name: "codex alpha search",
			req: routeRequest{
				ModelRouteRequest: pluginapi.ModelRouteRequest{
					SourceFormat:   "codex-alpha-search",
					RequestedModel: "gpt-5-codex",
					Stream:         true,
					Body:           []byte(`{"model":"gpt-5-codex"}`),
				},
			},
		},
	}

	for _, tc := range skipCases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := p.Dispatch(pluginabi.MethodModelRoute, mustJSON(t, tc.req))
			if err != nil {
				t.Fatalf("route: %v", err)
			}
			if resp.(pluginapi.ModelRouteResponse).Handled {
				t.Fatalf("expected %s to pass through unhandled", tc.name)
			}
		})
	}
}

func TestSchemaVersionNegotiation(t *testing.T) {
	p := NewPlugin(engine.New(nil), newFakeHost(nil))
	defer p.Shutdown()

	cases := []struct {
		name    string
		payload map[string]any
		want    uint32
	}{
		{name: "omitted defaults to plugin version", payload: map[string]any{}, want: pluginabi.SchemaVersion},
		{name: "older host negotiates down", payload: map[string]any{"schema_version": pluginabi.SchemaVersionSchedulerPickCancel}, want: pluginabi.SchemaVersionSchedulerPickCancel},
		{name: "matching host uses v12", payload: map[string]any{"schema_version": pluginabi.SchemaVersionCompaction}, want: pluginabi.SchemaVersionCompaction},
		{name: "newer host caps at plugin version", payload: map[string]any{"schema_version": pluginabi.SchemaVersion + 5}, want: pluginabi.SchemaVersion},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, tc.payload))
			if err != nil {
				t.Fatalf("register: %v", err)
			}
			got, ok := reg.(map[string]any)["schema_version"].(uint32)
			if !ok || got != tc.want {
				t.Fatalf("schema_version = %#v, want %d", reg.(map[string]any)["schema_version"], tc.want)
			}
		})
	}
}

func TestLifecycleContextCancellationOnShutdown(t *testing.T) {
	p := NewPlugin(engine.New(nil), &fakeHost{})
	ctx := p.requestContext()
	if ctx.Err() != nil {
		t.Fatalf("expected active lifecycle context before shutdown, got %v", ctx.Err())
	}

	p.Shutdown()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected lifecycle context to be cancelled on Shutdown")
	}

	// Re-registering resets the lifecycle context cleanly.
	if _, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{})); err != nil {
		t.Fatalf("re-register after shutdown: %v", err)
	}
	if err := p.requestContext().Err(); err != nil {
		t.Fatalf("expected fresh lifecycle context after register, got %v", err)
	}
	p.Shutdown()
}

func TestImageOnlyPolicyWaitsForHost(t *testing.T) {
	t.Cleanup(imgmask.SetEngine(nil))
	on, off := true, false
	cfg := &config.Config{
		Models: []string{"vision"},
		Images: config.ImagesConfig{Dir: t.TempDir(), AutoDownload: &off},
		Policies: []config.PolicyOverride{{Models: []string{"vision"}, PolicyFields: config.PolicyFields{
			Images: &config.ImagesPolicyOverride{Enabled: &on},
		}}},
	}
	host := newFakeHost(func(method string, _ []byte, _ any) error {
		if method != pluginabi.MethodHostContextWait {
			t.Errorf("unexpected host call: %s", method)
		}
		return nil
	})
	body := []byte(`{"image_url":"data:image/png;base64,broken"}`)
	synctest.Test(t, func(t *testing.T) {
		p := NewPlugin(engine.New(cfg), host)
		defer p.Shutdown()
		p.hostSchemaVersion.Store(pluginabi.SchemaVersionSchedulerPickCancel)
		_, err := p.prepareModelRequest(executorRequest{
			ExecutorRequest: pluginapi.ExecutorRequest{Model: "vision", Payload: body},
			HostCallbackID:  "exec",
		}, true)
		if err != nil {
			t.Fatal(err)
		}
		p.handleRequestInterceptBefore(requestInterceptRequest{
			RequestInterceptRequest: pluginapi.RequestInterceptRequest{Model: "vision", SourceFormat: config.ProtocolClaude, Body: body},
			HostCallbackID:          "intercept",
		})
		synctest.Wait()
		if n := host.count(); n != 2 {
			t.Fatalf("expected host.context.wait for executor and interceptor, got %d calls", n)
		}
	})
}

func TestHostContextCancellationPropagation(t *testing.T) {
	nerStarted := make(chan struct{}, 4)
	stopNER := make(chan struct{})
	nerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case nerStarted <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-stopNER:
		}
	}))
	defer nerServer.Close()
	defer close(stopNER)

	var waitCalls sync.Mutex
	var waitCount int
	releaseWait := make(chan pluginapi.HostContextWaitResponse, 4)
	host := newFakeHost(func(method string, payload []byte, reply any) error {
		switch method {
		case pluginabi.MethodHostContextWait:
			waitCalls.Lock()
			waitCount++
			waitCalls.Unlock()
			*reply.(*pluginapi.HostContextWaitResponse) = <-releaseWait
			return nil
		default:
			t.Errorf("unexpected host call %s", method)
			return nil
		}
	})

	p := NewPlugin(engine.New(nil), host)
	defer p.Shutdown()

	// Legacy host (schema_version < 11) must not call host.context.wait.
	cfgYAML := []byte("models: [claude-sonnet-test]\nmodel:\n  enabled: true\n  provider: http\n  endpoint: " + nerServer.URL + "\n  wait_ms: 50\n")
	if _, err := p.Dispatch(pluginabi.MethodPluginRegister, mustJSON(t, map[string]any{
		"schema_version": pluginabi.SchemaVersionMultiAuthProviders,
		"config_yaml":    cfgYAML,
	})); err != nil {
		t.Fatalf("register legacy: %v", err)
	}
	_, err := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			RequestID:      "req-legacy",
			SourceFormat:   config.ProtocolClaude,
			Model:          "claude-sonnet-test",
			RequestedModel: "claude-sonnet-test",
			Body:           []byte(`{"model":"claude-sonnet-test","messages":[{"role":"user","content":"legacy check"}]}`),
			Metadata:       map[string]any{requestPathMetadataKey: "/v1/messages/count_tokens"},
		},
		HostCallbackID: "cb-legacy",
	}))
	if err != nil {
		t.Fatalf("legacy intercept: %v", err)
	}
	<-nerStarted
	waitCalls.Lock()
	legacyWaits := waitCount
	waitCalls.Unlock()
	if legacyWaits != 0 {
		t.Fatalf("expected 0 host.context.wait calls for schema_version < 11, got %d", legacyWaits)
	}

	// Host with schema_version >= 11 propagates cancellation across executor, interceptor, and preview.
	cfgLongWaitYAML := []byte("models: [claude-sonnet-test]\nmodel:\n  enabled: true\n  provider: http\n  endpoint: " + nerServer.URL + "\n  wait_ms: 5000\n")
	if _, err := p.Dispatch(pluginabi.MethodPluginReconfigure, mustJSON(t, map[string]any{
		"schema_version": pluginabi.SchemaVersionSchedulerPickCancel,
		"config_yaml":    cfgLongWaitYAML,
	})); err != nil {
		t.Fatalf("reconfigure v11: %v", err)
	}

	canceledWait := pluginapi.HostContextWaitResponse{
		Done:   true,
		Reason: "canceled",
		Error:  context.Canceled.Error(),
	}
	deadlineWait := pluginapi.HostContextWaitResponse{
		Done:   true,
		Reason: "deadline_exceeded",
		Error:  context.DeadlineExceeded.Error(),
	}

	// 1. Executor path returns 499 connection_lifecycle error on host cancellation.
	execErrCh := make(chan error, 1)
	go func() {
		_, err := p.Dispatch(pluginabi.MethodExecutorExecute, mustJSON(t, executorRequest{
			ExecutorRequest: pluginapi.ExecutorRequest{
				Model:           "claude-sonnet-test",
				OriginalRequest: []byte(`{"model":"claude-sonnet-test","messages":[{"role":"user","content":"cancel executor"}]}`),
			},
			HostCallbackID: "cb-exec",
		}))
		execErrCh <- err
	}()
	<-nerStarted
	releaseWait <- canceledWait
	select {
	case err := <-execErrCh:
		abiErr, ok := err.(*pluginabi.Error)
		if !ok || abiErr.StatusCode() != statusClientClosedRequest || abiErr.Code != pluginabi.ErrorCodeConnectionLifecycle {
			t.Fatalf("expected 499 connection_lifecycle error on executor cancel, got %#v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for executor cancellation")
	}

	// 2. Interceptor path terminates with 499 connection_lifecycle on host cancellation.
	interceptCh := make(chan pluginapi.RequestInterceptResponse, 1)
	go func() {
		resp, _ := p.Dispatch(pluginabi.MethodRequestInterceptBefore, mustJSON(t, requestInterceptRequest{
			RequestInterceptRequest: pluginapi.RequestInterceptRequest{
				RequestID:      "req-cancel-intercept",
				SourceFormat:   config.ProtocolClaude,
				Model:          "claude-sonnet-test",
				RequestedModel: "claude-sonnet-test",
				Body:           []byte(`{"model":"claude-sonnet-test","messages":[{"role":"user","content":"cancel intercept"}]}`),
				Metadata:       map[string]any{requestPathMetadataKey: "/v1/messages/count_tokens"},
			},
			HostCallbackID: "cb-intercept",
		}))
		interceptCh <- resp.(pluginapi.RequestInterceptResponse)
	}()
	<-nerStarted
	releaseWait <- canceledWait
	select {
	case resp := <-interceptCh:
		if !resp.Terminate || resp.StatusCode != statusClientClosedRequest || !strings.Contains(string(resp.ResponseBody), pluginabi.ErrorCodeConnectionLifecycle) {
			t.Fatalf("expected 499 connection_lifecycle terminate on intercept cancel, got %+v", resp)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for intercept cancellation")
	}

	// 3. Management preview path returns 499 on host cancellation.
	previewCh := make(chan pluginapi.ManagementResponse, 1)
	go func() {
		resp, _ := p.Dispatch(pluginabi.MethodManagementHandle, mustJSON(t, managementRequest{
			ManagementRequest: pluginapi.ManagementRequest{
				Method: http.MethodPost,
				Path:   "/v0/management/cpa-reductant/preview",
				Body:   []byte(`{"text":"cancel preview","model":"claude-sonnet-test"}`),
			},
			HostCallbackID: "cb-preview",
		}))
		previewCh <- resp.(pluginapi.ManagementResponse)
	}()
	<-nerStarted
	releaseWait <- canceledWait
	select {
	case resp := <-previewCh:
		if resp.StatusCode != statusClientClosedRequest {
			t.Fatalf("expected 499 on preview cancel, got %+v", resp)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for preview cancellation")
	}

	// 4. Executor path returns 504 request_scoped error on host deadline_exceeded.
	deadlineErrCh := make(chan error, 1)
	go func() {
		_, err := p.Dispatch(pluginabi.MethodExecutorExecute, mustJSON(t, executorRequest{
			ExecutorRequest: pluginapi.ExecutorRequest{
				Model:           "claude-sonnet-test",
				OriginalRequest: []byte(`{"model":"claude-sonnet-test","messages":[{"role":"user","content":"deadline executor"}]}`),
			},
			HostCallbackID: "cb-deadline",
		}))
		deadlineErrCh <- err
	}()
	<-nerStarted
	releaseWait <- deadlineWait
	select {
	case err := <-deadlineErrCh:
		abiErr, ok := err.(*pluginabi.Error)
		if !ok || abiErr.StatusCode() != http.StatusGatewayTimeout || abiErr.Code != pluginabi.ErrorCodeRequestScoped {
			t.Fatalf("expected 504 request_scoped error on executor deadline, got %#v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for executor deadline")
	}

	waitCalls.Lock()
	gotWaits := waitCount
	waitCalls.Unlock()
	if gotWaits != 4 {
		t.Fatalf("expected 4 host.context.wait calls, got %d", gotWaits)
	}
}
