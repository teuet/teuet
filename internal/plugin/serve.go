package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/teuet/teuet/internal/domain"
)

const maxLineBytes = 16 << 20 // 16 MiB cap per stdio JSON line.

type wireRequest struct {
	ID     string         `json:"id,omitempty"`
	Op     string         `json:"op"`
	Probe  *ProbeRequest  `json:"probe,omitempty"`
	Start  *StartRequest  `json:"start,omitempty"`
	Login  *LoginRequest  `json:"login,omitempty"`
	Inject *InjectRequest `json:"inject,omitempty"`
}

type wireResponse struct {
	ID    string         `json:"id,omitempty"`
	Type  string         `json:"type"`
	Probe *ProbeResponse `json:"probe,omitempty"`
	Event *Event         `json:"event,omitempty"`
	Login *LoginResponse `json:"login,omitempty"`
	Error string         `json:"error,omitempty"`
}

// ValidateHandshake checks the plugin kind, exact contract version, and capability names.
func ValidateHandshake(h Handshake, expectedKind Kind) error {
	if !slices.Contains([]Kind{KindRuntime, KindObserver, KindNotifier, KindVerifier, KindPublisher}, h.Kind) {
		return fmt.Errorf("%w: unknown plugin kind %q", ErrBadHandshake, h.Kind)
	}
	if expectedKind != "" && h.Kind != expectedKind {
		return fmt.Errorf("%w: expected kind %q, got %q", ErrBadHandshake, expectedKind, h.Kind)
	}
	if h.ContractVersion != ContractVersion {
		return fmt.Errorf("%w: contract_version %q (want %q)", ErrUnsupportedVersion, h.ContractVersion, ContractVersion)
	}
	for _, capName := range h.Capabilities {
		if strings.TrimSpace(capName) == "" {
			return fmt.Errorf("%w: empty capability entry", ErrBadHandshake)
		}
	}
	if h.UsageScope != "" && h.UsageScope != domain.UsageScopeRun && h.UsageScope != domain.UsageScopeSession {
		return fmt.Errorf("%w: unknown usage_scope %q", ErrBadHandshake, h.UsageScope)
	}
	if h.CacheWriteReadRatio != nil && (*h.CacheWriteReadRatio <= 0 || math.IsNaN(*h.CacheWriteReadRatio) || math.IsInf(*h.CacheWriteReadRatio, 0)) {
		return fmt.Errorf("%w: cache_write_read_ratio must be positive", ErrBadHandshake)
	}
	if h.CacheWriteReadRatio1h != nil && (*h.CacheWriteReadRatio1h <= 0 || math.IsNaN(*h.CacheWriteReadRatio1h) || math.IsInf(*h.CacheWriteReadRatio1h, 0)) {
		return fmt.Errorf("%w: cache_write_read_ratio_1h must be positive", ErrBadHandshake)
	}
	if len(h.DefaultModels) > 0 {
		seen := make(map[domain.ModelTier]bool, len(h.DefaultModels))
		for _, d := range h.DefaultModels {
			if strings.TrimSpace(d.Model) == "" {
				return fmt.Errorf("%w: default_models entry requires a non-empty model", ErrBadHandshake)
			}
			switch d.Tier {
			case domain.TierLow, domain.TierMid, domain.TierStrong:
			default:
				return fmt.Errorf("%w: default_models entry for %q has invalid tier %q", ErrBadHandshake, d.Model, d.Tier)
			}
			if seen[d.Tier] {
				return fmt.Errorf("%w: duplicate default_models tier %q", ErrBadHandshake, d.Tier)
			}
			seen[d.Tier] = true
			if d.Cost != nil && *d.Cost < 0 {
				return fmt.Errorf("%w: default_models entry for %q has negative cost %v", ErrBadHandshake, d.Model, *d.Cost)
			}
		}
	}
	return nil
}

func validateEvent(ev Event) error {
	count := 0
	if ev.SessionID != "" {
		count++
	}
	if ev.Output != "" {
		count++
	}
	if ev.Progress != "" {
		count++
	}
	if ev.Usage != nil {
		count++
		if !ev.Usage.TokenParts.Valid() || !ev.Usage.StepUsage.Valid() || (ev.Usage.Tokens != nil && *ev.Usage.Tokens < 0) ||
			(ev.Usage.BeforeFirstWrite != nil && *ev.Usage.BeforeFirstWrite < 0) ||
			(ev.Usage.Context != nil && *ev.Usage.Context < 0) || (ev.Usage.Cost != nil && *ev.Usage.Cost < 0) {
			return errors.New("negative usage value")
		}
		if (ev.Usage.Cost == nil) != (ev.Usage.Basis == nil) {
			return errors.New("usage cost and basis must be paired")
		}
		if ev.Usage.Basis != nil && *ev.Usage.Basis != domain.BasisMeasured && *ev.Usage.Basis != domain.BasisEstimated {
			return fmt.Errorf("invalid usage basis %q", *ev.Usage.Basis)
		}
	}
	if ev.Exit != nil {
		count++
	}
	if ev.Error != nil {
		count++
		if !slices.Contains([]ErrorClass{ErrorQuota, ErrorAuth, ErrorEnvironment, ErrorFailure, ErrorRefused, ErrorUnknownModel}, ev.Error.Class) {
			return fmt.Errorf("invalid error class %q", ev.Error.Class)
		}
	}
	if ev.Attention != "" {
		count++
		if !ev.Attention.Valid() {
			return fmt.Errorf("invalid attention kind %q", ev.Attention)
		}
	}
	if count != 1 {
		return fmt.Errorf("event must set exactly one field, got %d", count)
	}
	return nil
}

func writeJSONLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(data, '\n')); err != nil {
		return err
	}
	if f, ok := w.(interface{ Flush() error }); ok {
		return f.Flush()
	}
	return nil
}

// ServeRuntime serves a RuntimeHandler over stdio and writes the opening handshake.
func ServeRuntime(ctx context.Context, in io.Reader, out io.Writer, hs Handshake, handler RuntimeHandler) error {
	if in == nil || out == nil || handler == nil {
		return errors.New("serve runtime requires non-nil reader, writer, and handler")
	}
	if err := ValidateHandshake(hs, KindRuntime); err != nil {
		return err
	}

	var writeMu, opMu sync.Mutex
	var activeID string
	var activeCancel context.CancelFunc
	send := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeJSONLine(out, v)
	}
	setActive := func(id string, cancel context.CancelFunc) {
		opMu.Lock()
		activeID, activeCancel = id, cancel
		opMu.Unlock()
	}
	cancelActive := func(id string) {
		opMu.Lock()
		cancel := activeCancel
		match := cancel != nil && (id == "" || id == activeID)
		opMu.Unlock()
		if match {
			cancel()
		}
	}
	if err := send(hs); err != nil {
		return fmt.Errorf("write handshake: %w", err)
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	requests := make(chan wireRequest)
	readDone := make(chan error, 1)
	go func() {
		err := readLines(in, func(line []byte) error {
			var req wireRequest
			if err := json.Unmarshal(line, &req); err != nil {
				return fmt.Errorf("decode request: %w", err)
			}
			if req.Op == "cancel" {
				cancelActive(req.ID)
				return nil
			}
			if req.Op == "inject" {
				// Handled inline, off the sequential op loop below, so a live message
				// reaches the handler while a long-running start/resume is still in
				// flight (SPEC §2.7): the same reason cancel is.
				go func() {
					_ = send(handleInject(ctx, req, handler))
				}()
				return nil
			}
			select {
			case requests <- req:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		cancelActive("")
		readDone <- err
	}()

	for {
		select {
		case <-ctx.Done():
			cancelActive("")
			return ctx.Err()
		case err := <-readDone:
			return err
		case req := <-requests:
			opCtx, opCancel := context.WithCancel(ctx)
			setActive(req.ID, opCancel)
			writeErr := handleRuntimeRequest(opCtx, req, handler, send)
			setActive("", nil)
			opCancel()
			if writeErr != nil {
				return writeErr
			}
		}
	}
}

// handleInject answers one "inject" op outside the sequential start/resume/login/probe
// dispatch (SPEC §2.7): an adapter that never declared
// CapabilityInject in its handshake, or one that did but has nothing running right now,
// simply reports it is unsupported, so the caller falls back to the run's next brief.
func handleInject(ctx context.Context, req wireRequest, handler RuntimeHandler) wireResponse {
	if req.Inject == nil {
		return wireResponse{ID: req.ID, Type: "inject_result", Error: "missing inject payload"}
	}
	ih, ok := handler.(InjectHandler)
	if !ok {
		return wireResponse{ID: req.ID, Type: "inject_result", Error: "inject not supported"}
	}
	if err := ih.Inject(ctx, *req.Inject); err != nil {
		return wireResponse{ID: req.ID, Type: "inject_result", Error: err.Error()}
	}
	return wireResponse{ID: req.ID, Type: "inject_result"}
}

func handleRuntimeRequest(ctx context.Context, req wireRequest, handler RuntimeHandler, send func(any) error) error {
	switch req.Op {
	case "probe":
		if req.Probe == nil {
			return send(wireResponse{ID: req.ID, Type: "probe_result", Error: "missing probe payload"})
		}
		req.Probe.Env = canonicalEnv(req.Probe.Env)
		resp, err := handler.Probe(ctx, *req.Probe)
		if err != nil {
			return send(wireResponse{ID: req.ID, Type: "probe_result", Error: err.Error()})
		}
		return send(wireResponse{ID: req.ID, Type: "probe_result", Probe: &resp})
	case "login":
		if req.Login == nil {
			return send(wireResponse{ID: req.ID, Type: "login_result", Error: "missing login payload"})
		}
		lh, ok := handler.(LoginHandler)
		if !ok {
			return send(wireResponse{ID: req.ID, Type: "login_result", Error: "login not supported"})
		}
		req.Login.Env = canonicalEnv(req.Login.Env)
		resp, err := lh.Login(ctx, *req.Login)
		if err != nil {
			return send(wireResponse{ID: req.ID, Type: "login_result", Error: err.Error()})
		}
		return send(wireResponse{ID: req.ID, Type: "login_result", Login: &resp})
	case "start", "resume":
		if req.Start == nil {
			return sendDone(req.ID, fmt.Errorf("missing %s payload", req.Op), send)
		}
		req.Start.Env = canonicalEnv(req.Start.Env)
		run := handler.Start
		if req.Op == "resume" {
			if strings.TrimSpace(req.Start.SessionID) == "" {
				return sendDone(req.ID, ErrMissingSessionID, send)
			}
			run = handler.Resume
		}
		return sendDone(req.ID, run(ctx, *req.Start, func(ev Event) error {
			if err := validateEvent(ev); err != nil {
				return err
			}
			return send(wireResponse{ID: req.ID, Type: "event", Event: &ev})
		}), send)
	default:
		return sendDone(req.ID, fmt.Errorf("unknown op %q", req.Op), send)
	}
}

func sendDone(id string, err error, send func(any) error) error {
	resp := wireResponse{ID: id, Type: "done"}
	if err != nil {
		resp.Error = err.Error()
	}
	return send(resp)
}
