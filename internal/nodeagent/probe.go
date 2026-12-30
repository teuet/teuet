package nodeagent

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// probeTimeout bounds one periodic probe pass (adapter start, probe, and any
// non-interactive login attempt). It is a var so tests can shorten it.
var probeTimeout = 2 * time.Minute

// probeReportTimeout bounds sending a periodic probe's report to the kernel so
// a hanging server cannot stop the pool's probe loop. It is a var so tests can
// shorten it.
var probeReportTimeout = 30 * time.Second

type poolProbeWake struct {
	resetAt time.Time
	ch      chan struct{}
	busy    chan struct{} // held by guardPool
}

// probePool runs one periodic probe pass for spec in its own short-lived adapter
// process so an in-flight run on the qualified adapter never blocks quota readings
// (SPEC §8.1, §12.2). One deadline (probeTimeout) covers start, probe, and any login
// attempt; reporting uses its own short deadline (probeReportTimeout).
func (a *agent) probePool(ctx context.Context, spec RuntimeSpec) error {
	defer a.guardPool(spec.PoolID)()
	return a.unlessReserved(ctx, spec.Name, func() error { return a.probeQualified(ctx, spec) })
}

func (a *agent) probeQualified(ctx context.Context, spec RuntimeSpec) error {
	if a.client == nil || a.host == nil {
		return nil
	}
	a.mu.Lock()
	qualified := a.runtimes[spec.Name] != nil
	a.mu.Unlock()
	if !qualified {
		return nil
	}

	probeCtx, cancelProbe := context.WithTimeout(ctx, probeTimeout)
	defer cancelProbe()

	rt, err := a.host.StartRuntime(probeCtx, spec.Command, spec.Args...)
	if err == nil {
		defer rt.Close()
	} else if ctx.Err() != nil {
		return ctx.Err()
	}

	_, err = a.probeSpecCtx(probeCtx, ctx, spec, rt, true, nil)
	return err
}

// probeSpec reports one live credential pool probe for spec through the kernel's
// existing ReportProbe path and returns the pool's circuit retry time, if any, from
// the response snapshot. rt is nil when the runtime's adapter process never started
// (e.g. qualification failed before or during StartRuntime); that is reported as an
// environment failure without attempting a live probe.
func (a *agent) probeSpec(ctx context.Context, spec RuntimeSpec, rt plugin.Runtime, qualified bool, failure *plugin.RuntimeError) (*time.Time, error) {
	return a.probeSpecCtx(ctx, ctx, spec, rt, qualified, failure)
}

func (a *agent) probeSpecCtx(probeCtx, reportCtx context.Context, spec RuntimeSpec, rt plugin.Runtime, qualified bool, failure *plugin.RuntimeError) (*time.Time, error) {
	spec = a.effectiveSpec(spec, rt)
	var resp plugin.ProbeResponse
	var probeErr error
	if failure != nil && failure.Class == plugin.ErrorQuota {
		resp = plugin.ProbeResponse{Error: failure, RemainingPercent: new(0.0), ResetsAt: failure.RetryAt}
	} else if rt != nil {
		for {
			probe := spec.probeRequest()
			probe.Models = spec.Models
			resp, probeErr = rt.Probe(probeCtx, probe)
			if probeErr == nil && !resp.OK && resp.Error != nil && resp.Error.Class == plugin.ErrorAuth {
				// SPEC §8.1: before the kernel ever sees this auth failure, try the adapter's
				// own non-interactive login. If it recovers on its own, re-probe and report
				// that instead, so no device-login Ask is ever opened.
				if a.recoverAuthFailure(probeCtx, rt, nil, spec.PoolID) {
					resp, probeErr = rt.Probe(probeCtx, probe)
				}
			}
			if probeErr == nil && !resp.OK && resp.Error != nil && resp.Error.Class == plugin.ErrorUnknownModel && probe.Model != "" {
				p := normalizeProfile(probe.Model, probe.Effort)
				a.markUnusableModels(spec.Name, p)
				spec = dropProfile(spec, p)
				if len(spec.Models) > 0 {
					continue
				}
			}
			break
		}
		if probeCtx.Err() != nil {
			probeErr = probeCtx.Err()
		}
	} else {
		probeErr = errors.New("adapter unavailable")
	}
	req := a.probeReport(spec)
	if rt != nil {
		hs := rt.Handshake()
		req.InstructionSurfaceDigest = hs.InstructionSurfaceDigest
		req.EffortInModel = slices.Contains(hs.Capabilities, plugin.CapabilityEffortInModel)
	}
	// Preserve live quota and auth failures for backoff even when qualification
	// failed. A passing credential probe alone cannot open the pool for routing.
	if probeErr != nil || (resp.OK && !qualified) {
		req.OK = false
		req.ErrorClass = string(plugin.ErrorEnvironment)
	} else {
		req.OK = resp.OK
		req.RemainingUnits = resp.RemainingUnits
		req.CapacityUnits = resp.CapacityUnits
		req.RemainingPercent = resp.RemainingPercent
		req.QuotaUnavailable = resp.QuotaUnavailable
		req.QuotaWindow = domain.QuotaWindow{Window: resp.Window, ResetsAt: resp.ResetsAt, QuotaFamily: resp.QuotaFamily}
		if resp.Error != nil {
			req.ErrorClass = string(resp.Error.Class)
			req.RetryAt = resp.Error.RetryAt
		}
		applyQuotaWindows(&req, resp.Windows)
		if spec.Reserve != nil {
			applyQuotaReserve(&req, *spec.Reserve)
		}
	}
	if reportCtx != probeCtx {
		if reportCtx.Err() != nil {
			return nil, reportCtx.Err()
		}
		var cancel context.CancelFunc
		reportCtx, cancel = context.WithTimeout(reportCtx, probeReportTimeout)
		defer cancel()
	}
	if a.superseded() { // the other process took over during the call to the vendor
		return nil, nil
	}
	snapshot, err := a.client.ReportProbe(reportCtx, req)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.pools[spec.PoolID] = snapshot
	a.wakePoll()
	a.mu.Unlock()
	if reset := quotaResetFromProbe(req, snapshot); reset != nil {
		a.noteQuotaReset(spec.PoolID, *reset)
	}
	return snapshot.RetryAt, nil
}

// probeReport is the declared part of a probe report, without any reading.
func (a *agent) probeReport(spec RuntimeSpec) kernel.ReportProbeRequest {
	return kernel.ReportProbeRequest{
		PoolID:            spec.PoolID,
		NodeID:            a.cfg.NodeID,
		Runtime:           spec.Name,
		Vendor:            spec.Vendor,
		Models:            slices.Clone(spec.Models),
		ModelCapabilities: domain.CloneModelCapabilities(spec.ModelCapabilities),
		AllowedRepos:      a.allowedRepos(),
	}
}

func quotaResetFromProbe(req kernel.ReportProbeRequest, snapshot domain.PoolSnapshot) *time.Time {
	quotaExhausted := broker.IsQuotaClass(req.ErrorClass) ||
		(req.RemainingPercent != nil && *req.RemainingPercent == 0) ||
		(req.RemainingUnits != nil && *req.RemainingUnits == 0)
	if snapshot.Circuit == domain.CircuitOpen {
		if snapshot.ResetsAt != nil {
			return snapshot.ResetsAt
		}
		if quotaExhausted && snapshot.RetryAt != nil {
			return snapshot.RetryAt
		}
		return nil
	}
	if snapshot.Circuit == "" && quotaExhausted {
		if snapshot.ResetsAt != nil {
			return snapshot.ResetsAt
		}
		if req.ResetsAt != nil {
			return req.ResetsAt
		}
		return snapshot.RetryAt
	}
	return nil
}

func (a *agent) poolProbeWakeLocked(poolID domain.ID) *poolProbeWake {
	if a.probeWakes == nil {
		a.probeWakes = make(map[domain.ID]*poolProbeWake)
	}
	w := a.probeWakes[poolID]
	if w == nil {
		w = &poolProbeWake{ch: make(chan struct{}, 1), busy: make(chan struct{}, 1)}
		a.probeWakes[poolID] = w
	}
	return w
}

// guardPool lets one qualification or probe at a time ask about a pool, until its report ended.
// Otherwise an older reading could reach L0 last and stand.
func (a *agent) guardPool(poolID domain.ID) (release func()) {
	a.mu.Lock()
	busy := a.poolProbeWakeLocked(poolID).busy
	a.mu.Unlock()
	busy <- struct{}{}
	return func() { <-busy }
}

func (a *agent) poolProbeWake(poolID domain.ID) <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.poolProbeWakeLocked(poolID).ch
}

func (a *agent) pendingQuotaReset(poolID domain.ID) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w := a.probeWakes[poolID]; w != nil {
		return w.resetAt
	}
	return time.Time{}
}

func (a *agent) clearQuotaReset(poolID domain.ID, resetAt time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w := a.probeWakes[poolID]; w != nil && w.resetAt.Equal(resetAt) {
		w.resetAt = time.Time{}
	}
}

func (a *agent) noteQuotaReset(poolID domain.ID, resetAt time.Time) {
	if poolID == "" || resetAt.IsZero() {
		return
	}
	resetAt = domain.UTC(resetAt)
	a.mu.Lock()
	w := a.poolProbeWakeLocked(poolID)
	changed := !w.resetAt.Equal(resetAt)
	if changed {
		w.resetAt = resetAt
	}
	a.mu.Unlock()
	if changed {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

// probeLoop runs periodic probes for one pool and wakes once right at a known quota
// reset time (learned from its own probes or from a quota-failed run) instead of
// waiting for the next fixed interval (SPEC §8.5).
func (a *agent) probeLoop(ctx context.Context, spec RuntimeSpec) {
	interval := a.cfg.ProbeInterval
	nextPeriodic := a.now().Add(interval)
	var probedReset time.Time
	wake := a.poolProbeWake(spec.PoolID)
	for {
		now := a.now()
		resetAt := a.pendingQuotaReset(spec.PoolID)
		target := nextPeriodic
		forReset := false
		if !resetAt.IsZero() && !resetAt.Equal(probedReset) && !resetAt.After(nextPeriodic) {
			target = resetAt
			forReset = true
		}
		delay := max(0, target.Sub(now))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
			continue
		case <-timer.C:
		}
		if forReset {
			probedReset = resetAt
			a.clearQuotaReset(spec.PoolID, resetAt)
		}
		current := spec
		a.mu.Lock()
		if s, ok := a.specs[spec.Name]; ok {
			current = s
		}
		a.mu.Unlock()
		_ = a.probePool(ctx, current)
		nextPeriodic = a.now().Add(interval)
	}
}

func (a *agent) notifyProbeLoops() {
	if a.probeSync == nil {
		return
	}
	select {
	case a.probeSync <- struct{}{}:
	default:
	}
}

// runProbeLoops maintains one probeLoop per runtime spec with a pool, starting and
// stopping loops as node.json reloads change a.specs (SPEC §8.5, §9.3).
func (a *agent) runProbeLoops(ctx context.Context) {
	type runningProbe struct {
		poolID domain.ID
		cancel context.CancelFunc
	}
	active := make(map[string]runningProbe)
	var wg sync.WaitGroup
	defer func() {
		for _, lp := range active {
			lp.cancel()
		}
		wg.Wait()
	}()

	reconcile := func() {
		a.mu.Lock()
		specs := maps.Clone(a.specs)
		a.mu.Unlock()
		for name, lp := range active {
			if spec, ok := specs[name]; !ok || spec.PoolID == "" || spec.PoolID != lp.poolID {
				lp.cancel()
				delete(active, name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(specs)) {
			spec := specs[name]
			if spec.PoolID == "" {
				continue
			}
			if _, ok := active[name]; ok {
				continue
			}
			loopCtx, cancel := context.WithCancel(ctx)
			active[name] = runningProbe{poolID: spec.PoolID, cancel: cancel}
			wg.Go(func() { a.probeLoop(loopCtx, spec) })
		}
	}

	reconcile()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.probeSync:
			reconcile()
		}
	}
}

func applyQuotaWindows(req *kernel.ReportProbeRequest, windows []domain.QuotaReading) {
	best := -1
	for _, window := range windows {
		window.Name = strings.TrimSpace(window.Name)
		percent := window.RemainingPercent
		if window.Name == "" || percent == nil || !(*percent >= 0 && *percent <= 100) {
			continue
		}
		window.Governing = false
		req.Windows = append(req.Windows, window)
		if !window.Informational && (best < 0 || *percent < *req.Windows[best].RemainingPercent) {
			best = len(req.Windows) - 1
		}
	}
	if best < 0 {
		return
	}
	window := &req.Windows[best]
	window.Governing = true
	req.Window, req.ResetsAt, req.RemainingPercent = window.Name, window.ResetsAt, window.RemainingPercent
	req.QuotaUnavailable = ""
	// Keep the same capacity scale as the single-window percent probes.
	req.RemainingUnits, req.CapacityUnits = new(int(math.Round(*req.RemainingPercent*100))), new(10000)
	if broker.IsQuotaClass(req.ErrorClass) {
		req.RetryAt = window.ResetsAt
	}
}

func applyQuotaReserve(req *kernel.ReportProbeRequest, reserve float64) {
	req.ReservePercent = new(reserve)
	if req.QuotaUnavailable != "" {
		return
	}
	if percent := req.RemainingPercent; percent != nil && *percent >= 0 && *percent <= 100 {
		req.ActualRemainingPercent = new(*percent)
		req.RemainingPercent = new(max(0, *percent-reserve))
	}
	if units, capacity := req.RemainingUnits, req.CapacityUnits; units != nil && capacity != nil && *units >= 0 && *capacity > 0 {
		if req.RemainingPercent == nil {
			req.ActualRemainingPercent = new(float64(*units) * 100 / float64(*capacity))
		}
		// Round the reserved share up to keep fractional units out of fleet capacity.
		req.RemainingUnits = new(max(0, *units-int(math.Ceil(float64(*capacity)*reserve/100))))
	}
}

// recoverAuthFailure tries an adapter's optional non-interactive login before the kernel ever
// sees a pool's auth failure (SPEC §8.1). It reports true only when login completed without a
// human, telling the caller to re-probe; the kernel then never learns of the original failure.
// When it cannot complete without a human, the adapter's device-login URL and expiry are handed
// to L0 once (ReportLoginChallenge), which tells the owner. Secrets never
// leave the node (K5): only that URL crosses this one call, and the node never persists it either.
func (a *agent) recoverAuthFailure(ctx context.Context, rt plugin.Runtime, env map[string]string, poolID domain.ID) bool {
	if !slices.Contains(rt.Handshake().Capabilities, plugin.CapabilityLogin) {
		return false
	}
	lc, ok := rt.(plugin.LoginCapable)
	if !ok {
		return false
	}
	resp, err := lc.Login(ctx, plugin.LoginRequest{Env: env})
	if err != nil {
		return false
	}
	if resp.OK {
		return true
	}
	if resp.DeviceURL == "" || resp.ExpiresAt == nil || a.client == nil {
		return false
	}
	_, _ = a.client.ReportLoginChallenge(ctx, kernel.ReportLoginChallengeRequest{
		PoolID: poolID, NodeID: a.cfg.NodeID, DeviceURL: resp.DeviceURL, ExpiresAt: *resp.ExpiresAt,
	})
	return false
}

// poolUnavailableLocked applies dispatch's own circuit rule to L0's last answers, so the node never
// waits on a pool L0 would let recover.
func (a *agent) poolUnavailableLocked() bool {
	for _, spec := range a.specs {
		if !spec.fullyReserved() && !broker.CircuitBlocked(a.pools[spec.PoolID], a.now()) {
			return false
		}
	}
	return len(a.specs) > 0
}
