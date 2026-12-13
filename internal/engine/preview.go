package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/yetone/magpie/pkg/redact"
)

const (
	PreviewModeText = "text"
	PreviewModeJSON = "json"
)

// ErrInvalidPreviewRequest indicates a malformed preview mode, JSON body, or policy override.
var ErrInvalidPreviewRequest = errors.New("invalid preview request")

// PreviewRequest describes a dry-run masking request.
type PreviewRequest struct {
	Text     string               `json:"text"`
	Mode     string               `json:"mode,omitempty"`
	Protocol string               `json:"protocol,omitempty"`
	Model    string               `json:"model,omitempty"`
	Override *config.PolicyFields `json:"override,omitempty"`
}

func (e *Engine) Preview(ctx context.Context, text string) (PreviewResult, error) {
	return e.PreviewWithOptions(ctx, PreviewRequest{Text: text})
}

func (e *Engine) PreviewWithOptions(ctx context.Context, req PreviewRequest) (res PreviewResult, err error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = PreviewModeText
	}
	if mode != PreviewModeText && mode != PreviewModeJSON {
		return PreviewResult{}, fmt.Errorf("%w: unsupported mode %q (expected text or json)", ErrInvalidPreviewRequest, req.Mode)
	}
	if mode == PreviewModeJSON && !json.Valid([]byte(req.Text)) {
		return PreviewResult{}, fmt.Errorf("%w: text must be valid JSON when mode=json", ErrInvalidPreviewRequest)
	}

	start := time.Now()
	e.lockKeyPath()
	cfg := e.Config()
	if req.Protocol != "" || req.Model != "" {
		cfg = cfg.ResolvePolicy(req.Protocol, req.Model)
	}
	if req.Override != nil {
		if err := req.Override.Validate(); err != nil {
			return PreviewResult{}, fmt.Errorf("%w: %v", ErrInvalidPreviewRequest, err)
		}
		if cfg != nil && len(cfg.Rules)+len(req.Override.Rules) > redact.MaxRules {
			return PreviewResult{}, fmt.Errorf("%w: combined rules exceed maximum of %d", ErrInvalidPreviewRequest, redact.MaxRules)
		}
		cfg = cfg.ApplyOverride(*req.Override)
	}

	var hits []redact.Hit
	var modelErr error
	blocked := false
	options := e.redactOptionsWithMode(ctx, cfg, strings.TrimSpace(req.Model), func(hit redact.Hit) {
		hits = append(hits, hit)
		if hit.Action == redact.Block {
			blocked = true
		}
	}, &modelErr, true)

	defer func() {
		if rec := recover(); rec != nil {
			res = PreviewResult{}
			err = fmt.Errorf("redaction preview panic: %v", rec)
		}
	}()

	var masked string
	if mode == PreviewModeJSON {
		out := redact.PreviewJSON([]byte(req.Text), options)
		var indented bytes.Buffer
		if err := json.Indent(&indented, out, "", "  "); err == nil {
			masked = indented.String()
		} else {
			masked = string(out)
		}
	} else {
		masked = redact.Preview(req.Text, options)
	}
	if modelErr != nil {
		return PreviewResult{}, modelErr
	}
	return PreviewResult{
		Mode:       mode,
		Blocked:    blocked,
		Masked:     masked,
		Hits:       hits,
		DurationMS: roundMS(float64(time.Since(start).Microseconds()) / 1000.0),
	}, nil
}
