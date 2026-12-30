package nodeagent

import (
	"context"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) trackLease(run domain.Run) func() {
	a.mu.Lock()
	a.activeLeases[run.ID] = run.LeaseEpoch
	if a.lastEvent == nil {
		a.lastEvent = make(map[domain.ID]time.Time)
	}
	// Keep the kernel's grant timestamp until this lease observes progress.
	delete(a.lastEvent, run.ID)
	delete(a.checks, run.ID)
	if a.runtimeOf == nil {
		a.runtimeOf = make(map[domain.ID]string)
	}
	a.runtimeOf[run.ID] = run.Runtime
	a.mu.Unlock()
	return func() { a.untrackLease(run.ID) }
}

func (a *agent) untrackLease(id domain.ID) {
	a.mu.Lock()
	delete(a.activeLeases, id)
	delete(a.lastEvent, id)
	delete(a.checks, id)
	delete(a.sessionID, id)
	delete(a.runtimeOf, id)
	a.mu.Unlock()
}

// touchSessionID records the adapter's runtime session id for an active lease so the next
// heartbeat reports it (SPEC §8.3, §8.7). A run untracked between the event and
// this call is silently dropped, the same as touchLastEvent.
func (a *agent) touchSessionID(id domain.ID, session string) {
	a.mu.Lock()
	if _, active := a.activeLeases[id]; active {
		if a.sessionID == nil {
			a.sessionID = make(map[domain.ID]string)
		}
		a.sessionID[id] = session
	}
	a.mu.Unlock()
}

// touchLastEvent records progress on the lease that observed it.
func (a *agent) touchLastEvent(id domain.ID, epoch int64, at time.Time) {
	a.mu.Lock()
	if activeEpoch, active := a.activeLeases[id]; active && activeEpoch == epoch && at.After(a.lastEvent[id]) {
		a.lastEvent[id] = at
	}
	a.mu.Unlock()
}

func (a *agent) snapshotLeases() []domain.LeaseHeartbeat {
	a.mu.Lock()
	leases := make([]domain.LeaseHeartbeat, 0, len(a.activeLeases))
	var adapters []plugin.Runtime
	for _, id := range slices.Sorted(maps.Keys(a.activeLeases)) {
		var checks []domain.CheckProgress
		for _, check := range a.checks[id] {
			checks = append(checks, *check)
		}
		leases = append(leases, domain.LeaseHeartbeat{
			Checks: checks,
			RunID:  id, LeaseEpoch: a.activeLeases[id], LastEventAt: a.lastEvent[id], SessionID: a.sessionID[id],
		})
		var adapter plugin.Runtime
		if a.hadProcess[id] {
			adapter = a.activeAdapter[id]
		}
		adapters = append(adapters, adapter)
	}
	a.mu.Unlock()
	for i, adapter := range adapters {
		if adapter != nil {
			_, alive := adapter.Pgid()
			leases[i].ProcessGone = !alive
		}
	}
	return leases
}

// heartbeatRuntimesLocked reports the runtimes advertised on the node's heartbeat:
// every qualified runtime, plus any configured runtime still awaiting its first
// qualification check so the first heartbeat reports configured runtimes and
// never marks existing pools unavailable during a rolling restart (SPEC §8.1, §12.2).
// A completely reserved runtime stays listed, so that work waits for its quota (SPEC §8.5).
func (a *agent) heartbeatRuntimesLocked() []string {
	names := append([]string{}, a.uncheckedRuntimesLocked()...)
	for name, spec := range a.specs {
		if a.runtimes[name] != nil || spec.fullyReserved() {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func (a *agent) sendHeartbeat(ctx context.Context) error {
	if a.hostOnly() {
		return a.sendHostHeartbeat(ctx)
	}
	return a.sendHeartbeatReport(ctx, nil)
}

func (a *agent) sendHostHeartbeat(ctx context.Context) error {
	return a.sendHeartbeatReport(ctx, a.hostL3)
}

func (a *agent) sendHeartbeatReport(ctx context.Context, h *hostL3Supervisor) error {
	if a.client == nil {
		return nil
	}
	var hostedL3 *domain.HostedL3Report
	var hostRuntime *string
	var register bool
	if h != nil {
		h.heartbeatMu.Lock()
		defer h.heartbeatMu.Unlock()
		if h.handingOff {
			return nil
		}
		if a.hostOnly() {
			_ = a.checkHeartbeatConfig(ctx)
		}
		hostRuntime = &h.spec.Runtime
		// A refused pull asks for another registration, which reads the selection again.
		register = h.instance == "" && h.leaseEpoch == 0
		if register && a.hostOnly() {
			if err := h.resumeLease(ctx); err != nil {
				h.logError(err)
				return err
			}
			if h.leaseEpoch > 0 {
				register = false
				a.mu.Lock()
				a.instance = h.instance
				a.mu.Unlock()
			}
		}
		if !register {
			restartAttempted, restartOK, rotated, err := h.tick(ctx)
			h.logError(err)
			report := h.report(restartAttempted, restartOK, rotated)
			if h.stopErr != nil && !a.hostOnly() {
				reason := problemText(h.stopErr)
				a.mu.Lock()
				a.hostError = reason
				a.mu.Unlock()
			}
			if report.Epoch > 0 {
				hostedL3 = &report
			}
		}
	}
	draining := a.Draining() || a.upgradePending.Load()
	a.mu.Lock()
	a.heartbeats++
	heartbeat := a.heartbeats
	var poolIDs []domain.ID
	var runtimes []string
	if h == nil {
		poolIDs = make([]domain.ID, 0, len(a.specs))
		for _, name := range slices.Sorted(maps.Keys(a.specs)) {
			if id := a.specs[name].PoolID; id != "" {
				poolIDs = append(poolIDs, id)
			}
		}
		// Keep both the current pools and the ones a reload may already have probed.
		for _, spec := range a.joining {
			if spec.PoolID != "" && !slices.Contains(poolIDs, spec.PoolID) {
				poolIDs = append(poolIDs, spec.PoolID)
			}
		}
		runtimes = a.heartbeatRuntimesLocked()
	}
	configErr := a.configError
	if a.leaseError != "" {
		configErr = strings.TrimPrefix(configErr+"; "+a.leaseError, "; ")
	}
	if a.worktreeError != "" {
		configErr = strings.TrimPrefix(configErr+"; "+a.worktreeError, "; ")
	}
	if a.hostError != "" {
		configErr = strings.TrimPrefix(configErr+"; "+a.hostError, "; ")
	}
	if a.supersededLocked() {
		configErr = "" // the process that took over reports its own
	}
	failure := a.upgradeFailure
	var upgrade *domain.NodeUpgradeReport
	if a.cfg.Version != "" {
		upgrade = &domain.NodeUpgradeReport{
			Version: a.cfg.Version, Policy: a.cfg.UpgradePolicy.String(), Available: a.upgradeAvailable,
		}
		if h != nil {
			upgrade.Available = a.upgradeTargetLocked()
			upgrade.HostWithoutTmux = !h.useTmux && (!h.startedAt.IsZero() || !hasTmux())
			if a.cfg.UpgradePolicy.Mode == UpgradeModeAuto && !upgrade.HostWithoutTmux {
				upgrade.Available = ""
			}
		}
		if failure != nil {
			upgrade.RollbackReason = *failure
		}
	}
	var room *domain.NodeCapacity
	if h == nil && !draining {
		_, room = a.capacityLocked()
	}
	a.mu.Unlock()
	var leases []domain.LeaseHeartbeat
	if h == nil {
		leases = a.snapshotLeases()
		if a.cfg.ReadNamedResources != nil {
			if resources := a.cfg.ReadNamedResources(); len(resources) > 0 {
				if room == nil {
					room = &domain.NodeCapacity{}
				}
				room.NamedResources = resources
			}
		}
	}
	req := kernel.HeartbeatRequest{
		PoolIDs:     poolIDs,
		NodeID:      a.cfg.NodeID,
		Build:       buildID(),
		Leases:      leases,
		NodeNow:     a.now(),
		Runtimes:    runtimes,
		Instance:    a.instance,
		Draining:    draining,
		Hosting:     register,
		HostRuntime: hostRuntime,
		HostedL3:    hostedL3,
		Upgrade:     upgrade,
		ConfigError: configErr,
		Capacity:    room,
		WantMemory:  h == nil,
	}
	if roots := a.roots.Load(); roots != nil {
		req.Roots = roots
	}
	// Allow several attempts within a lease even when replies are slow.
	requestCtx, cancel := context.WithTimeout(ctx, dispatch.LeaseTTL/4)
	res, err := a.client.Heartbeat(requestCtx, req)
	cancel()
	if err != nil {
		if register {
			h.logError(err)
		}
		return err
	}
	if hostedL3 != nil {
		h.finishedUsage = nil
	}
	// Finish reporting the retired grant before registering again.
	if h != nil && h.instance == "" && h.stopErr != nil {
		h.mu.Lock()
		h.leaseEpoch, h.stopErr = 0, nil
		h.mu.Unlock()
	}
	if register {
		h.instance = a.instance
		h.selectionEpoch = res.L3Epoch
		_, _, _, err := h.tick(ctx)
		h.logError(err)
	}
	if h != nil && !a.hostOnly() {
		return nil // the worker heartbeat owns the worker response
	}
	a.mu.Lock()
	if heartbeat > a.externalFrom {
		a.targetVersion = res.TargetVersion
		a.observedInstance = res.Instance
		a.external, a.externalFrom = res.External, heartbeat
		if req.WantMemory && !req.Draining {
			a.memoryEstimates = res.Memory
			a.notifyCheckCapacityLocked()
		}
		if a.upgradeFailure == failure {
			a.upgradeFailure = nil
		}
	}
	a.mu.Unlock()
	a.wakePoll()
	return nil
}

// deliverLiveMessages pulls pending `teuet say` notes for the node's active leases and
// hands each to its runtime via Inject, when the adapter declared CapabilityInject and
// the lease is still active; it reports delivery on the next call rather than this one,
// since L0 only needs to know once the node is sure (SPEC §2.7). A
// message whose runtime lacks the capability, or whose lease has already ended, is left
// alone: L0 folds it into the dossier's next run brief itself. Called on the node's own
// heartbeat cadence, alongside Heartbeat.
func (a *agent) deliverLiveMessages(ctx context.Context) error {
	if a.client == nil {
		return nil
	}
	a.mu.Lock()
	runIDs := slices.Sorted(maps.Keys(a.activeLeases))
	ack := a.pendingAck
	a.pendingAck = nil
	a.mu.Unlock()
	if len(runIDs) == 0 && len(ack) == 0 {
		return nil
	}
	res, err := a.client.LiveMessages(ctx, kernel.LiveMessagesRequest{NodeID: a.cfg.NodeID, RunIDs: runIDs, Ack: ack})
	if err != nil {
		a.mu.Lock()
		a.pendingAck = append(a.pendingAck, ack...)
		a.mu.Unlock()
		return err
	}
	a.mu.Lock()
	for _, id := range res.EndedRunIDs {
		if active, ok := a.activeRuntimes[id]; ok {
			active.stop(errRunEnded)
		}
	}
	a.mu.Unlock()
	var delivered []domain.ID
	for runID, messages := range res.Messages {
		a.mu.Lock()
		rt := a.activeAdapter[runID]
		if rt == nil {
			rt = a.runtimes[a.runtimeOf[runID]]
		}
		epoch := a.activeLeases[runID]
		a.mu.Unlock()
		if rt == nil || !slices.Contains(rt.Handshake().Capabilities, plugin.CapabilityInject) {
			continue
		}
		ic, ok := rt.(plugin.InjectCapable)
		if !ok {
			continue
		}
		for _, msg := range messages {
			text := ""
			if msg.Payload.Note != nil {
				text = *msg.Payload.Note
			}
			if err := ic.Inject(ctx, plugin.InjectRequest{RunID: runID, LeaseEpoch: epoch, Text: text}); err == nil {
				delivered = append(delivered, msg.ID)
			}
		}
	}
	if len(delivered) > 0 {
		a.mu.Lock()
		a.pendingAck = append(a.pendingAck, delivered...)
		a.mu.Unlock()
	}
	return nil
}

// buildID names the running binary: its VCS revision, else the module version.
func buildID() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return info.Main.Version
}

func (a *agent) maybeStartRunHeartbeat(ctx context.Context) func() {
	a.mu.Lock()
	alreadyRunning := a.heartbeatLoop
	a.mu.Unlock()
	if alreadyRunning || a.cfg.HeartbeatInterval <= 0 {
		return func() {}
	}
	hbCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { runPeriodic(hbCtx, a.cfg.HeartbeatInterval, a.sendHeartbeat) })
	if !a.hostOnly() {
		wg.Go(func() { runPeriodic(hbCtx, a.cfg.HeartbeatInterval, a.checkHeartbeatConfig) })
	}
	wg.Go(func() { a.runRootReports(hbCtx) })
	wg.Go(func() { runPeriodic(hbCtx, a.cfg.HeartbeatInterval, a.deliverLiveMessages) })
	return func() {
		cancel()
		wg.Wait()
		a.reloads.Wait()

	}
}
