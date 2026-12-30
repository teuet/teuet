package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// defaultRequalifyBackoff is the fallback retry delay for a runtime that failed
// startup qualification and has no pool circuit retry_at to schedule against
// (e.g. qualification failed for a reason other than a live credential probe).
// Consecutive failures double this, capped at maxRequalifyBackoff.
const defaultRequalifyBackoff = 10 * time.Minute

// maxRequalifyBackoff is the longest wait between background requalification attempts,
// so a persistently broken runtime is still retried, and quota restored before the
// vendor's stated reset is noticed.
const maxRequalifyBackoff = 2 * time.Hour

// requalifyCheckInterval is how often the background loop checks whether any failed
// runtime's scheduled retry time has arrived. It is a var so tests can shorten it.
var requalifyCheckInterval = time.Minute

// qualifyTimeout bounds one runtime's startup qualification so a wedged adapter
// (e.g. a model CLI that never returns) becomes a legible qualification failure
// (K7) instead of silently blocking node startup. It is a var so tests can
// shorten it; there is no runtime knob.
var qualifyTimeout = 5 * time.Minute

// failedRuntime tracks one runtime spec awaiting qualification or requalification.
// backoff == 0 means the runtime has not been checked yet; backoff > 0 means it
// failed at least once and is waiting for nextAt before retrying.
type failedRuntime struct {
	reason  string
	nextAt  time.Time
	backoff time.Duration
}

// Qualify starts each declared runtime adapter, runs the out-of-process qualification probe suite,
// marks only passing runtimes as routable, and reports initial live credential pool probes (SPEC §8.1, §12.2).
// A runtime that fails qualification does not stop the others from qualifying: its failure is
// still reported through ReportProbe (so a quota failure opens its pool's circuit with the
// vendor's retry time, same as a live probe failure today), it is scheduled for a background
// requalification attempt (see requalifyFailed), and its name is left out of qualifiedRuntimes.
// The returned error joins every runtime's failure for the caller to log; QualifiedRuntimes
// reports what actually started, which is what a caller should check to decide whether to abort
// (zero qualified) or proceed with a subset (SPEC §4.3, §8.1, §8.3).
func (a *agent) Qualify(ctx context.Context) error {
	if len(a.cfg.Runtimes) > 0 && a.host == nil {
		return errors.New("plugin host is required to qualify runtimes")
	}
	var errs []error
	for _, spec := range a.cfg.Runtimes {
		if err := a.qualifyOne(ctx, spec); err != nil {
			errs = append(errs, fmt.Errorf("runtime %q: %w", spec.Name, err))
		}
	}
	if err := a.reportDeclaration(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// reportDeclaration tells L0 the runtimes and repositories of the running configuration, every
// configured runtime and not just the subset that happened to qualify (SPEC §9.3). A process
// that hosts a supervisor serves neither and leaves the report to the workers.
func (a *agent) reportDeclaration(ctx context.Context) error {
	if a.client == nil || a.cfg.HostL3 != nil {
		return nil
	}
	a.mu.Lock()
	names := slices.Sorted(maps.Keys(a.specs))
	a.mu.Unlock()
	_, err := a.client.SyncNodeDeclaration(ctx, kernel.SyncNodeDeclarationRequest{
		NodeID: a.cfg.NodeID, Runtimes: names, Repos: a.allowedRepos(),
	})
	if err != nil {
		return fmt.Errorf("report runtimes and repositories: %w", err)
	}
	return nil
}

// reportStartDeclaration repeats the first report until L0 answers it. The lock keeps a
// concurrent reload from being overwritten with the older lists.
func (a *agent) reportStartDeclaration(ctx context.Context) {
	err := retryTransient(ctx, func() error {
		a.reloadMu.Lock()
		defer a.reloadMu.Unlock()
		return a.reportDeclaration(ctx)
	})
	if err != nil && ctx.Err() == nil {
		msg, _ := domain.RedactText(err.Error())
		fmt.Fprintf(a.stderr(), "teuet node run: %s\n", msg)
	}
}

func (a *agent) qualifyOne(ctx context.Context, spec RuntimeSpec) error {
	defer a.guardPool(spec.PoolID)()
	return a.unlessReserved(ctx, spec.Name, func() error { return a.startQualified(ctx, spec) })
}

// unlessReserved calls the vendor of a runtime only while node.json leaves the fleet a share of
// the account. It looks again afterwards, because a reload may have reserved the account
// completely during the call, and the last report must say so.
func (a *agent) unlessReserved(ctx context.Context, name string, call func() error) error {
	if reserved, err := a.reportReserved(ctx, name); reserved {
		return err
	}
	callErr := call()
	if reserved, err := a.reportReserved(ctx, name); reserved {
		return err
	}
	return callErr
}

// reportReserved reports the pool of a completely reserved runtime as empty, without asking the
// vendor, and says whether the vendor must be left alone. No reset time is noted: only node.json
// opens the pool again (SPEC §8.5). A superseded process leaves the vendor alone and reports
// nothing, because its reserve may be out of date.
func (a *agent) reportReserved(ctx context.Context, name string) (bool, error) {
	if a.superseded() {
		return true, nil
	}
	a.mu.Lock()
	spec := a.specs[name]
	a.mu.Unlock()
	if !spec.fullyReserved() {
		return false, nil
	}
	if a.client != nil && spec.PoolID != "" {
		req := a.probeReport(spec)
		req.OK, req.RemainingPercent, req.ReservePercent = true, new(0.0), spec.Reserve
		ctx, cancel := context.WithTimeout(ctx, probeReportTimeout)
		defer cancel()
		if _, err := a.client.ReportProbe(ctx, req); err != nil {
			return true, err
		}
	}
	a.mu.Lock()
	delete(a.failed, name)
	a.mu.Unlock()
	return true, nil
}

func (a *agent) startQualified(ctx context.Context, spec RuntimeSpec) error {
	if a.host == nil {
		err := errors.New("plugin host is required to qualify runtimes")
		a.scheduleRequalify(spec, nil, err)
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, qualifyTimeout)
	defer cancel()
	rt, err := a.host.StartRuntime(ctx, spec.Command, spec.Args...)
	if err != nil {
		if a.client != nil && spec.PoolID != "" {
			if _, perr := a.probeSpec(ctx, spec, nil, false, nil); perr != nil {
				err = errors.Join(err, perr)
			}
		}
		err = fmt.Errorf("start adapter: %w", err)
		a.scheduleRequalify(spec, nil, err)
		return err
	}
	if retryAt, err := a.qualifyAdapter(ctx, spec, rt); err != nil {
		a.scheduleRequalify(spec, retryAt, err)
		return err
	}

	a.mu.Lock()
	if !a.configuredLocked(spec) {
		a.mu.Unlock()
		_ = rt.Close()
		return nil
	}
	toClose := a.retireAdapterLocked(a.runtimes[spec.Name])
	a.runtimes[spec.Name] = rt
	a.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
	// The check ends with the report that opens the pool.
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.runtimes[spec.Name] == rt {
			delete(a.failed, spec.Name)
		}
	}()

	if a.client != nil && spec.PoolID != "" {
		if _, err := a.probeSpec(ctx, spec, rt, true, nil); err != nil {
			return err
		}
	}
	return nil
}

// qualifyAdapter runs the qualification probe suite on a started adapter. On a failure it
// reports the failed pool, closes the adapter and returns the pool's circuit retry time, if any.
func (a *agent) qualifyAdapter(ctx context.Context, spec RuntimeSpec, rt plugin.Runtime) (*time.Time, error) {
	effective, dropped, result, err := qualifyWithFallback(ctx, a.host, rt, spec, a.unusableProfiles(spec.Name))
	if len(dropped) > 0 {
		a.markUnusableModels(spec.Name, dropped...)
	}
	if err == nil {
		return nil, nil
	}
	var retryAt *time.Time
	if a.client != nil && effective.PoolID != "" {
		var perr error
		if retryAt, perr = a.probeSpec(ctx, effective, rt, false, result.RuntimeError); perr != nil {
			err = errors.Join(err, perr)
		}
	}
	_ = rt.Close()
	return retryAt, err
}

func (a *agent) unusableProfiles(runtimeName string) map[modelProfile]bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.unusableModels[runtimeName])
}

func (a *agent) effectiveSpec(spec RuntimeSpec, rt plugin.Runtime) RuntimeSpec {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.effectiveSpecLocked(spec, rt)
}

func (a *agent) effectiveSpecLocked(spec RuntimeSpec, rt plugin.Runtime) RuntimeSpec {
	if rt != nil {
		spec = applyDefaultModels(spec, rt.Handshake().DefaultModels)
	}
	for p := range a.unusableModels[spec.Name] {
		spec = dropProfile(spec, p)
	}
	return spec
}

func (a *agent) markUnusableModels(runtimeName string, profiles ...modelProfile) {
	if len(profiles) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unusableModels == nil {
		a.unusableModels = make(map[string]map[modelProfile]bool)
	}
	if a.unusableModels[runtimeName] == nil {
		a.unusableModels[runtimeName] = make(map[modelProfile]bool)
	}
	for _, p := range profiles {
		if p = normalizeProfile(p.model, p.effort); p.model != "" {
			a.unusableModels[runtimeName][p] = true
		}
	}
}

func (a *agent) clearUnusableModels(runtimeName string) {
	a.mu.Lock()
	delete(a.unusableModels, runtimeName)
	a.mu.Unlock()
}

func (a *agent) dropUnusableModel(ctx context.Context, runtimeName string, p modelProfile, rt plugin.Runtime) {
	p = normalizeProfile(p.model, p.effort)
	if p.model == "" {
		return
	}
	a.mu.Lock()
	spec, ok := a.specs[runtimeName]
	if !ok {
		a.mu.Unlock()
		return
	}
	before := a.effectiveSpecLocked(spec, rt)
	present := slices.Contains(before.Models, p.model)
	if p.effort != "" {
		present = slices.Contains(before.modelProfiles(), p)
	}
	if !present {
		a.mu.Unlock()
		return
	}
	if a.unusableModels == nil {
		a.unusableModels = make(map[string]map[modelProfile]bool)
	}
	if a.unusableModels[runtimeName] == nil {
		a.unusableModels[runtimeName] = make(map[modelProfile]bool)
	}
	a.unusableModels[runtimeName][p] = true
	effective := a.effectiveSpecLocked(spec, rt)
	a.mu.Unlock()

	if a.client != nil && effective.PoolID != "" {
		defer a.guardPool(effective.PoolID)()
		_, _ = a.probeSpec(ctx, effective, rt, true, nil)
	}
}

// configuredLocked reports whether the running configuration still starts spec's adapter, which
// a reload may have changed while a background qualification ran.
func (a *agent) configuredLocked(spec RuntimeSpec) bool {
	current, ok := a.specs[spec.Name]
	return ok && !current.fullyReserved() && sameAdapterIdentity(current, spec)
}

// scheduleRequalify records spec for a background requalification attempt
// (requalifyFailed): at retryAt when the failure came with a pool circuit retry
// time, else after defaultRequalifyBackoff, doubled on each consecutive failure.
// Neither waits longer than maxRequalifyBackoff.
func (a *agent) scheduleRequalify(spec RuntimeSpec, retryAt *time.Time, cause error) {
	reason, _ := domain.RedactText(cause.Error())
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.configuredLocked(spec) {
		return
	}
	now := a.clock.Now()
	backoff := defaultRequalifyBackoff
	if prev, ok := a.failed[spec.Name]; ok && prev.backoff > 0 {
		backoff = min(prev.backoff*2, maxRequalifyBackoff)
	}
	next := now.Add(backoff)
	if retryAt != nil && retryAt.After(now) {
		next = now.Add(min(retryAt.Sub(now), maxRequalifyBackoff))
		backoff = defaultRequalifyBackoff
	}
	a.failed[spec.Name] = &failedRuntime{reason: reason, nextAt: next, backoff: backoff}
}

// uncheckedRuntimesLocked names the configured runtimes that have not finished
// their first qualification check yet, also those a reload is about to add: their pool opens
// before a run can use it.
func (a *agent) uncheckedRuntimesLocked() []string {
	var names []string
	for name, fr := range a.failed {
		if fr.backoff == 0 {
			names = append(names, name)
		}
	}
	for _, spec := range a.joining {
		if _, configured := a.specs[spec.Name]; !configured {
			names = append(names, spec.Name)
		}
	}
	slices.Sort(names)
	return names
}

// dueRequalifications snapshots the specs whose scheduled retry time has arrived,
// including configured runtimes that have not been checked yet.
func (a *agent) dueRequalifications() []RuntimeSpec {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clock.Now()
	var due []RuntimeSpec
	for _, name := range slices.Sorted(maps.Keys(a.failed)) {
		if !a.failed[name].nextAt.After(now) {
			due = append(due, a.specs[name])
		}
	}
	return due
}

// requalifyFailed qualifies unchecked runtimes and retries, in the background,
// every runtime that failed qualification and whose scheduled retry time has
// arrived. A runtime that qualifies now joins the live set qualifyOne maintains,
// so the next heartbeat reports it and the next ReportProbe call makes its pool
// available again (SPEC §4.3, §8.1, §8.3).
func (a *agent) requalifyFailed(ctx context.Context) error {
	due := a.dueRequalifications()
	if len(due) == 0 {
		return nil
	}
	var errs []error
	var qualifiedAny bool
	for _, spec := range due {
		if err := a.qualifyOne(ctx, spec); err != nil {
			errs = append(errs, fmt.Errorf("runtime %q: %w", spec.Name, err))
			continue
		}
		qualifiedAny = true
	}
	if qualifiedAny {
		a.wakePoll()
	}
	return errors.Join(errs...)
}

// acquireAdapter launches a subprocess with the run's environment and closes it when the run ends.
func (a *agent) acquireAdapter(ctx context.Context, name string, qualified plugin.Runtime, spec RuntimeSpec) (plugin.Runtime, func(), error) {
	a.mu.Lock()
	kept := !plugin.IsProcessRuntime(qualified) && qualified != nil && a.runtimes[name] == qualified && a.inUse[qualified] == 0
	c, ok := qualified.(interface{ Closed() bool })
	closed := kept && ok && c.Closed()
	if a.inUse == nil {
		a.inUse = make(map[plugin.Runtime]int)
	}
	if kept && !closed {
		a.inUse[qualified] = 1
		a.mu.Unlock()
		return qualified, func() { a.releaseQualifiedAdapter(qualified) }, nil
	}
	a.mu.Unlock()
	rt, err := a.host.StartRuntime(ctx, spec.Command, spec.Args...)
	if err != nil {
		return nil, nil, err
	}
	if closed {
		a.mu.Lock()
		if a.runtimes[name] == qualified {
			a.runtimes[name] = rt
			a.inUse[rt] = 1
			a.mu.Unlock()
			return rt, func() { a.releaseQualifiedAdapter(rt) }, nil
		}
		a.mu.Unlock()
	}
	return rt, func() { _ = rt.Close() }, nil
}

func (a *agent) releaseQualifiedAdapter(rt plugin.Runtime) {
	a.mu.Lock()
	delete(a.inUse, rt)
	closeNow := a.retired[rt]
	delete(a.retired, rt)
	a.mu.Unlock()
	if closeNow {
		_ = rt.Close()
	}
}

// retireAdapterLocked marks rt for closure. If a run currently holds it, closure is
// deferred to releaseQualifiedAdapter so in-progress runs always finish on the adapter
// process they started with; otherwise the caller closes the returned runtime after unlocking.
func (a *agent) retireAdapterLocked(rt plugin.Runtime) plugin.Runtime {
	if rt == nil {
		return nil
	}
	if a.inUse[rt] > 0 {
		if a.retired == nil {
			a.retired = make(map[plugin.Runtime]bool)
		}
		a.retired[rt] = true
		return nil
	}
	return rt
}

// qualifiedRuntimes reports the runtime names this node can actually execute right
// now (SPEC §4.3, §8.3): what Qualify started successfully, not the static cfg.Runtimes
// declaration, which a reconfiguration can leave stale.
func (a *agent) qualifiedRuntimes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	names := make([]string, 0, len(a.runtimes))
	for name, rt := range a.runtimes {
		if rt != nil {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// QualifiedRuntimes reports the runtime names this node can actually execute right
// now. A caller (e.g. `teuet node run`) uses it after Qualify to judge whether enough
// of a node's declared runtimes are usable to proceed: Qualify's own error return
// joins every runtime's failure for logging, but startup should only abort once this
// is empty (SPEC §4.3, §8.1, §8.3).
func (a *agent) QualifiedRuntimes() []string { return a.qualifiedRuntimes() }

func (a *agent) closeRuntimes() {
	a.mu.Lock()
	var toClose []plugin.Runtime
	for name, rt := range a.runtimes {
		if c := a.retireAdapterLocked(rt); c != nil {
			toClose = append(toClose, c)
		}
		delete(a.runtimes, name)
	}
	a.mu.Unlock()
	for _, rt := range toClose {
		_ = rt.Close()
	}
}
