package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/moraxyc/cpa-reductant/internal/engine"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	managementBasePath           = "/v0/management"
	managementStatusPath         = "/cpa-reductant/status"
	managementMetricsPath        = "/cpa-reductant/metrics"
	managementUIPath             = "/cpa-reductant/ui"
	managementPreviewPath        = "/cpa-reductant/preview"
	managementDebugCapturePath   = "/cpa-reductant/debug/capture"
	managementImagesDownloadPath = "/cpa-reductant/images/download"
	managementModelDownloadPath  = "/cpa-reductant/model/download"

	resourceBasePath   = "/v0/resource/plugins/" + config.PluginID
	resourceUIPath     = "/ui"
	resourceUIFullPath = resourceBasePath + resourceUIPath
)

// managementRegistration carries json tags because ABI 2 names plugin response
// fields from the host's rpcManagementRegistrationResponse ("routes",
// "resources"), while pluginapi.ManagementRegistrationResponse has no tags.
type managementRegistration struct {
	Routes    []pluginapi.ManagementRoute `json:"routes,omitempty"`
	Resources []pluginapi.ResourceRoute   `json:"resources,omitempty"`
}

func managementRegistrationResponse() managementRegistration {
	return managementRegistration{
		Routes: []pluginapi.ManagementRoute{
			{
				Method:      http.MethodGet,
				Path:        managementStatusPath,
				Description: "Inspect cpa-reductant redaction policy, telemetry, recent events, and local model status (JSON or ?format=html)",
			},
			{
				Method:      http.MethodGet,
				Path:        managementMetricsPath,
				Description: "Export cpa-reductant telemetry in Prometheus text exposition format",
			},
			{
				Method:      http.MethodGet,
				Path:        managementUIPath,
				Description: "Visual observability dashboard for cpa-reductant (HTML)",
			},
			{
				Method:      http.MethodPost,
				Path:        managementPreviewPath,
				Description: "Preview redaction on sample text using the active policy without storing placeholders",
			},
			{
				Method:      http.MethodGet,
				Path:        managementDebugCapturePath,
				Description: "Inspect temporary in-memory debug capture state and captured raw/masked payloads",
			},
			{
				Method:      http.MethodPost,
				Path:        managementDebugCapturePath,
				Description: "Enable or disable temporary in-memory debug capture with TTL",
			},
			{
				Method:      http.MethodDelete,
				Path:        managementDebugCapturePath,
				Description: "Clear all in-memory debug capture entries",
			},
			{
				Method:      http.MethodPost,
				Path:        managementModelDownloadPath,
				Description: "Trigger async download of local PII model weights into configured model directory",
			},
			{Method: http.MethodPost, Path: managementImagesDownloadPath, Description: "Trigger async download of PP-OCRv6 weights"},
		},
		Resources: []pluginapi.ResourceRoute{
			{
				Path:        resourceUIPath,
				Menu:        config.PluginDisplayName,
				Description: "Observability dashboard and redaction preview",
			},
		},
	}
}

func (p *Plugin) handleManagement(req managementRequest) pluginapi.ManagementResponse {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method == http.MethodGet && isResourceUIPath(req.Path) {
		return renderPortalHTML(resolveLocale(req.ManagementRequest))
	}
	path := normalizeManagementPath(req.Path)
	switch {
	case method == http.MethodGet && (path == managementStatusPath || path == managementUIPath):
		eventLimit := 50
		if rawEvents := strings.TrimSpace(req.Query.Get("events")); rawEvents != "" {
			if n, err := strconv.Atoi(rawEvents); err == nil {
				if n < 0 {
					n = 0
				} else if n > 100 {
					n = 100
				}
				eventLimit = n
			}
		}
		actionFilter := strings.TrimSpace(req.Query.Get("action"))
		refreshSec := 0
		if rawRefresh := strings.TrimSpace(req.Query.Get("refresh")); rawRefresh != "" {
			if n, err := strconv.Atoi(rawRefresh); err == nil && n > 0 {
				refreshSec = max(n, 5)
			}
		}
		st := p.engine.StatusWithOptions(eventLimit, actionFilter)
		if path == managementUIPath || wantsHTML(req.ManagementRequest) {
			baseURL := managementBasePath + managementUIPath
			if path == managementStatusPath {
				baseURL = managementBasePath + managementStatusPath + "?format=html"
			}
			explicitLang, _ := normalizeLocale(req.Query.Get("lang"))
			routes := dashboardRoutes{
				Base:         baseURL,
				JSON:         managementBasePath + managementStatusPath + "?format=json",
				Metrics:      managementBasePath + managementMetricsPath,
				Preview:      managementBasePath + managementPreviewPath,
				DebugCapture: managementBasePath + managementDebugCapturePath,
			}
			return renderDashboardHTML(st, routes, actionFilter, eventLimit, refreshSec, resolveLocale(req.ManagementRequest), explicitLang)
		}
		return jsonManagementResponse(http.StatusOK, st)
	case method == http.MethodGet && path == managementMetricsPath:
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":  {engine.PrometheusContentType},
				"Cache-Control": {"no-store"},
			},
			Body: []byte(p.engine.PrometheusMetrics()),
		}
	case method == http.MethodPost && path == managementPreviewPath:
		var body engine.PreviewRequest
		if len(bytes.TrimSpace(req.Body)) == 0 {
			return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": "request body is required"})
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		}
		resolved := p.engine.Config().ResolvePolicy(body.Protocol, body.Model)
		modelEnabled := resolved.Model.Enabled
		if body.Override != nil && body.Override.Model != nil && body.Override.Model.Enabled != nil {
			modelEnabled = *body.Override.Model.Enabled
		}
		ctx, cancel := p.withHostContext(req.HostCallbackID, modelEnabled)
		defer cancel()
		res, err := p.engine.PreviewWithOptions(ctx, body)
		if err != nil {
			if errors.Is(err, engine.ErrInvalidPreviewRequest) {
				return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			if status, _, ok := classifyContextOrModelError(ctx, err); ok {
				return jsonManagementResponse(status, map[string]string{"error": err.Error()})
			}
			return jsonManagementResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return jsonManagementResponse(http.StatusOK, res)
	case method == http.MethodGet && path == managementDebugCapturePath:
		limit := 0
		if rawLimit := strings.TrimSpace(req.Query.Get("limit")); rawLimit != "" {
			if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
				limit = n
			}
		}
		var idFilter uint64
		if rawID := strings.TrimSpace(req.Query.Get("id")); rawID != "" {
			if n, err := strconv.ParseUint(rawID, 10, 64); err == nil {
				idFilter = n
			}
		}
		snap := p.engine.DebugCaptureSnapshot(
			limit,
			idFilter,
			req.Query.Get("protocol"),
			req.Query.Get("model"),
		)
		return noStoreJSONManagementResponse(http.StatusOK, snap)
	case method == http.MethodPost && path == managementDebugCapturePath:
		if len(bytes.TrimSpace(req.Body)) == 0 {
			return noStoreJSONManagementResponse(http.StatusBadRequest, map[string]string{"error": "request body is required"})
		}
		var body struct {
			Enabled    bool `json:"enabled"`
			TTLSeconds int  `json:"ttl_seconds"`
			MaxEntries int  `json:"max_entries"`
			Clear      bool `json:"clear"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return noStoreJSONManagementResponse(http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		}
		if body.TTLSeconds < 0 {
			return noStoreJSONManagementResponse(http.StatusBadRequest, map[string]string{"error": "ttl_seconds must be >= 0"})
		}
		if body.MaxEntries < 0 {
			return noStoreJSONManagementResponse(http.StatusBadRequest, map[string]string{"error": "max_entries must be >= 0"})
		}
		snap := p.engine.ConfigureDebugCapture(
			body.Enabled,
			time.Duration(body.TTLSeconds)*time.Second,
			body.MaxEntries,
			body.Clear,
		)
		return noStoreJSONManagementResponse(http.StatusOK, snap)
	case method == http.MethodDelete && path == managementDebugCapturePath:
		return noStoreJSONManagementResponse(http.StatusOK, p.engine.ClearDebugCapture())
	case method == http.MethodPost && (path == managementModelDownloadPath || path == managementImagesDownloadPath):
		var body struct {
			Mirror string `json:"mirror"`
		}
		if len(bytes.TrimSpace(req.Body)) > 0 {
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return noStoreJSONManagementResponse(http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			}
		}
		if path == managementImagesDownloadPath {
			st, err := p.engine.TriggerOCRDownload(body.Mirror)
			if err != nil {
				return noStoreJSONManagementResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return noStoreJSONManagementResponse(http.StatusOK, st)
		}
		st, err := p.engine.TriggerModelDownload(body.Mirror)
		if err != nil {
			return noStoreJSONManagementResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return noStoreJSONManagementResponse(http.StatusOK, st)
	default:
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "route not found"})
	}
}

func isResourceUIPath(raw string) bool {
	path := strings.TrimSpace(raw)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	path = strings.TrimRight(path, "/")
	return path == resourceUIFullPath
}

func normalizeManagementPath(raw string) string {
	path := strings.TrimSpace(raw)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.HasPrefix(path, managementBasePath+"/") {
		path = strings.TrimPrefix(path, managementBasePath)
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		return "/"
	}
	return path
}

func wantsHTML(req pluginapi.ManagementRequest) bool {
	switch strings.ToLower(strings.TrimSpace(req.Query.Get("format"))) {
	case "html":
		return true
	case "json":
		return false
	}
	accept := strings.ToLower(req.Headers.Get("Accept"))
	return strings.Contains(accept, "text/html") && !strings.Contains(accept, "application/json")
}

func jsonManagementResponse(status int, payload any) pluginapi.ManagementResponse {
	body, err := json.Marshal(payload)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"failed to marshal response"}`)
	}
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		Body:       body,
	}
}

func noStoreJSONManagementResponse(status int, payload any) pluginapi.ManagementResponse {
	resp := jsonManagementResponse(status, payload)
	resp.Headers.Set("Cache-Control", "no-store")
	return resp
}
