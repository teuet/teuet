package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// NodeConfigName is the live configuration file in the node home directory (SPEC §9.3).
const NodeConfigName = "node.json"

// NodeConfig is node.json, the only place for the settings of a node (SPEC §9.3).
type NodeConfig struct {
	Resources map[string]int `json:"resources,omitempty"`
	Runtimes  []RuntimeSpec  `json:"runtimes,omitempty"`
	// RepoRoots maps repository IDs to local checkouts, and external places to "".
	RepoRoots map[domain.ID]string `json:"repo_roots,omitempty"`
	// Concurrency is an optional upper limit on concurrent worker runs in Run. Omitted or 0 means
	// automatic; a process that hosts a supervisor takes no worker runs.
	Concurrency int `json:"concurrency,omitzero"`
	// VerifierConcurrency caps how many verifier (heavy probe/suite) runs this node executes at
	// once, independently of Concurrency (SPEC §4.11). 0 means automatic.
	VerifierConcurrency int `json:"verifier_concurrency,omitzero"`
	// UpgradePolicy is this node's self-upgrade posture; omitted means notify.
	UpgradePolicy UpgradePolicy `json:"upgrade_policy,omitzero"`
	// IsolateUserConfig makes every runtime adapter run with project-only settings: the node
	// owner's global instructions, memory, skills, hooks, and MCP servers are excluded, while
	// credentials and tools stay available (SPEC §12.2).
	IsolateUserConfig bool `json:"isolate_user_config,omitzero"`
	// DeadmanNotifier is the command the worker process runs to report that the server is gone (SPEC §8.2).
	DeadmanNotifier string `json:"deadman_notifier,omitzero"`
	// HostL3 is the L3 session `node run --host-l3` keeps alive (SPEC §7.8).
	HostL3 *HostL3Spec `json:"host_l3,omitzero"`
}

// ParseRuntimeSpec decodes one runtime declaration from JSON or name[:pool_id]=command [args...].
func ParseRuntimeSpec(raw string) (RuntimeSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return RuntimeSpec{}, errors.New("runtime spec must not be empty")
	}
	if strings.HasPrefix(trimmed, "{") {
		var s RuntimeSpec
		if err := json.Unmarshal([]byte(trimmed), &s); err != nil {
			return RuntimeSpec{}, fmt.Errorf("invalid runtime JSON: %w", err)
		}
		return s, nil
	}
	left, cmdPart, ok := strings.Cut(trimmed, "=")
	left, cmdPart = strings.TrimSpace(left), strings.TrimSpace(cmdPart)
	if !ok || left == "" || cmdPart == "" {
		return RuntimeSpec{}, errors.New("--runtime must be JSON or name=command (optionally name:pool_id=command)")
	}
	name, poolID, _ := strings.Cut(left, ":")
	fields := strings.Fields(cmdPart)
	if len(fields) == 0 || strings.TrimSpace(name) == "" {
		return RuntimeSpec{}, errors.New("--runtime requires a runtime name and command")
	}
	return RuntimeSpec{
		Name: strings.TrimSpace(name), Command: fields[0], Args: fields[1:], PoolID: domain.ID(strings.TrimSpace(poolID)),
	}, nil
}

// ParseNodeConfig decodes and validates node.json, refusing unknown keys.
func ParseNodeConfig(data []byte) (NodeConfig, error) {
	var c NodeConfig
	if err := domain.DecodeJSON(data, &c, domain.RejectUnknownFields); err != nil {
		// Recover just the names for refusal messages when other keys are broken.
		var declared struct {
			Resources map[string]int `json:"resources"`
		}
		_ = json.Unmarshal(data, &declared)
		c = NodeConfig{Resources: declared.Resources}
		if strings.Contains(err.Error(), "context_remind_tokens") {
			err = errors.New("context_remind_tokens was removed; delete it from host_l3")
		}
		return c, fmt.Errorf("%s: %w", NodeConfigName, err)
	}
	if err := c.validate(); err != nil {
		return NodeConfig{Resources: c.Resources}, fmt.Errorf("%s: %w", NodeConfigName, err)
	}
	return c, nil
}

// ResourceList renders the node's names and totals in a stable order.
func (c NodeConfig) ResourceList() string {
	var list []string
	for _, name := range slices.Sorted(maps.Keys(c.Resources)) {
		// Quote invalid names in diagnostics so they cannot inject terminal control characters.
		if !domain.ValidResourceName(name) {
			list = append(list, fmt.Sprintf("%q", name))
		} else if total := c.Resources[name]; total > 0 {
			list = append(list, fmt.Sprintf("%s (%d)", name, total))
		} else {
			list = append(list, name)
		}
	}
	return strings.Join(list, ", ")
}

func (c NodeConfig) validate() error {
	for _, name := range slices.Sorted(maps.Keys(c.Resources)) {
		if !domain.ValidResourceName(name) {
			return fmt.Errorf("resource name %q must start with a letter or digit and use only letters, digits, dots, hyphens or underscores", name)
		}
		if c.Resources[name] < 1 {
			return fmt.Errorf("resource %q must have a positive total", name)
		}
	}
	seen := make(map[string]bool, len(c.Runtimes))
	for _, spec := range c.Runtimes {
		if seen[spec.Name] {
			return fmt.Errorf("duplicate runtime %q", spec.Name)
		}
		seen[spec.Name] = true
	}
	for id, root := range c.RepoRoots {
		if id == "" || root != "" && !filepath.IsAbs(root) {
			return fmt.Errorf("repo_roots %q: %q must be an absolute path, or empty for an external place", id, root)
		}
	}
	if c.Concurrency < 0 {
		return errors.New("concurrency must not be negative")
	}
	if c.VerifierConcurrency < 0 {
		return errors.New("verifier_concurrency must not be negative")
	}
	if h := c.HostL3; h != nil {
		if strings.TrimSpace(string(h.Member)) == "" || strings.TrimSpace(h.Runtime) == "" {
			return errors.New("host_l3 requires a member and a runtime")
		}
		if h.ContextPolicy != "" && h.ContextPolicy != HostL3ContextCompact && h.ContextPolicy != HostL3ContextRotate && h.ContextPolicy != HostL3ContextOff {
			return fmt.Errorf("host_l3 context_policy %q: want compact, rotate, or off", h.ContextPolicy)
		}
	}
	return nil
}

// ForProcess keeps the part of the file one process uses. The process that hosts a supervisor
// takes no worker leases and leaves runtimes, upgrading and the dead-man watcher to the workers. It
// keeps the policy so that it does not report an upgrade the workers would not.
func (c NodeConfig) ForProcess(hosting bool) (NodeConfig, error) {
	if !hosting {
		c.HostL3 = nil
		return c, nil
	}
	if err := hostedL3Supported(); err != nil {
		return NodeConfig{}, err
	}
	if c.HostL3 == nil {
		return NodeConfig{}, fmt.Errorf("%s declares no host_l3", NodeConfigName)
	}
	return NodeConfig{HostL3: c.HostL3, UpgradePolicy: c.UpgradePolicy}, nil
}

// needsRestart names a changed setting that a running process cannot apply (SPEC §9.3).
func (c NodeConfig) needsRestart(next NodeConfig) error {
	if c.DeadmanNotifier != next.DeadmanNotifier {
		return errors.New("a changed deadman_notifier needs a restart")
	}
	if c.HostL3 != nil && (c.HostL3.Member != next.HostL3.Member || c.HostL3.Runtime != next.HostL3.Runtime) {
		return errors.New("a changed member or runtime in host_l3 needs a restart")
	}
	return nil
}

func sameAdapterIdentity(a, b RuntimeSpec) bool {
	return a.Command == b.Command && slices.Equal(a.Args, b.Args) && a.PoolID == b.PoolID
}

func sameRuntimeMetadata(a, b RuntimeSpec) bool {
	if a.Vendor != b.Vendor ||
		!slices.Equal(a.Models, b.Models) ||
		!reflect.DeepEqual(a.ModelCapabilities, b.ModelCapabilities) ||
		!reflect.DeepEqual(a.TierLines, b.TierLines) ||
		a.Source != b.Source || a.Date != b.Date {
		return false
	}
	if (a.Reserve == nil) != (b.Reserve == nil) {
		return false
	}
	return a.Reserve == nil || *a.Reserve == *b.Reserve
}

func (a *agent) stderr() io.Writer {
	if a.cfg.Stderr != nil {
		return a.cfg.Stderr
	}
	return os.Stderr
}

func (a *agent) initConfigWatch() {
	if a.cfg.ConfigFile == "" {
		return
	}
	data, err := a.readConfigFile()
	if err == nil {
		a.lastConfigBytes = data
		a.lastConfigExists = true
		if start, err := ParseNodeConfig(data); err == nil {
			a.startConfig, _ = a.processConfig(start)
		}
	}
}

// maybeReloadConfig checks ConfigFile on each heartbeat. A wrong file leaves the running
// configuration untouched. The run limits of a valid one apply at once; the rest applies in the
// background, one reload at a time, because checking repositories and qualifying a runtime can
// outlast the leases this heartbeat renews (SPEC §9.3).
func (a *agent) maybeReloadConfig(ctx context.Context) {
	if a.cfg.ConfigFile == "" || ctx.Err() != nil {
		return
	}
	idle := a.reloadMu.TryLock()
	data, next, err := a.readConfig()
	if err == nil {
		a.applyRunLimits(next)
	}
	if !idle {
		return // a later heartbeat finds the file still unapplied
	}
	missing := errors.Is(err, os.ErrNotExist) && !a.lastConfigExists
	if missing || data != nil && a.lastConfigExists && bytes.Equal(data, a.lastConfigBytes) {
		a.reloadMu.Unlock()
		return
	}
	if err != nil {
		a.recordConfigError(data, data != nil, err)
		a.reloadMu.Unlock()
		return
	}
	reload := func() {
		defer a.reloadMu.Unlock()
		defer a.setJoining(nil)
		a.reloadConfig(ctx, data, next)
	}
	// A joining pool is probed before the reload switches to it. This heartbeat already names it and
	// its runtime: L0 may receive it after that probe.
	a.setJoining(next.Runtimes)
	if a.hostL3 != nil {
		reload() // qualifies nothing, and no tick may read the session's settings meanwhile
		return
	}
	a.reloads.Go(reload)
}

func (a *agent) setJoining(specs []RuntimeSpec) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.joining = specs
}

func (a *agent) readConfigFile() ([]byte, error) {
	var data []byte
	err := cas.RetrySharing(func() error {
		var err error
		data, err = os.ReadFile(a.cfg.ConfigFile)
		return err
	})
	return data, err
}

// readConfig returns the part of ConfigFile this process uses. data is nil if it cannot be read.
func (a *agent) readConfig() ([]byte, NodeConfig, error) {
	data, err := a.readConfigFile()
	if err != nil {
		return nil, NodeConfig{}, fmt.Errorf("read %s: %w", NodeConfigName, err)
	}
	next, err := ParseNodeConfig(data)
	if err == nil {
		next, err = a.processConfig(next)
	}
	if err == nil {
		err = a.startConfig.needsRestart(next)
	}
	return data, next, err
}

func (a *agent) processConfig(cfg NodeConfig) (NodeConfig, error) {
	if a.cfg.HostL3 != nil && !a.hostOnly() {
		if cfg.HostL3 == nil {
			return NodeConfig{}, fmt.Errorf("%s declares no host_l3", NodeConfigName)
		}
		return cfg, nil
	}
	return cfg.ForProcess(a.hostOnly())
}

// applyRunLimits applies the limits on new runs. Lowering one lets running work finish.
func (a *agent) applyRunLimits(next NodeConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.concurrency != next.Concurrency || a.verifierConfigured != next.VerifierConcurrency {
		a.concurrency, a.verifierConfigured = next.Concurrency, next.VerifierConcurrency
		a.wakePoll()
	}
}

// reloadConfig applies the rest of a valid file. A runtime that fails its probe waits for the
// background retry as it does at startup.
func (a *agent) reloadConfig(ctx context.Context, data []byte, next NodeConfig) {
	if a.cfg.PrepareRepoRoots != nil {
		var err error
		if next.RepoRoots, err = a.cfg.PrepareRepoRoots(ctx, next.RepoRoots); err != nil {
			// Not remembered as seen: the next heartbeat tries again, so registering the
			// repository or fixing the checkout is enough.
			a.recordConfigError(nil, false, err)
			return
		}
	}

	staged := make(map[string]plugin.Runtime)
	var needQualify, needReprobe []RuntimeSpec
	a.mu.Lock()
	oldSpecs := maps.Clone(a.specs)
	oldRuntimes := maps.Clone(a.runtimes)
	reposChanged := !maps.Equal(a.cfg.RepoRoots, next.RepoRoots)
	a.mu.Unlock()

	for _, spec := range next.Runtimes {
		old, existed := oldSpecs[spec.Name]
		if spec.fullyReserved() {
			continue // reported below without a call to the vendor
		}
		// A runtime that waits with an unchanged entry stays with the background retry.
		qualify := !existed || !sameAdapterIdentity(old, spec) ||
			oldRuntimes[spec.Name] == nil && !sameRuntimeMetadata(old, spec)
		if qualify {
			needQualify = append(needQualify, spec)
		}
		// A probe also reports the repositories of the pool. The one that follows a qualification
		// still names the old ones. A pool that was reserved completely opens only once the
		// node can serve it.
		if spec.PoolID != "" && (reposChanged || old.fullyReserved() || !qualify && !sameRuntimeMetadata(old, spec)) {
			needReprobe = append(needReprobe, spec)
		}
	}

	if len(needQualify) > 0 && a.host == nil {
		a.recordConfigError(data, true, errors.New("plugin host is required to qualify runtimes"))
		return
	}
	closeStaged := func() {
		for _, rt := range staged {
			_ = rt.Close()
		}
	}
	// Every program must start before any is probed: a refused file reports no pool.
	for _, spec := range needQualify {
		startCtx, cancel := context.WithTimeout(ctx, qualifyTimeout)
		rt, err := a.host.StartRuntime(startCtx, spec.Command, spec.Args...)
		cancel()
		if err != nil {
			closeStaged()
			a.recordConfigError(data, true, fmt.Errorf("runtime %q: start adapter: %w", spec.Name, err))
			return
		}
		staged[spec.Name] = rt
	}
	var schedule []func()
	for _, spec := range needQualify {
		a.clearUnusableModels(spec.Name)
		release := a.guardPool(spec.PoolID)
		qualifyCtx, cancel := context.WithTimeout(ctx, qualifyTimeout)
		retryAt, err := a.qualifyAdapter(qualifyCtx, spec, staged[spec.Name])
		cancel()
		release()
		if err != nil {
			delete(staged, spec.Name)
			schedule = append(schedule, func() { a.scheduleRequalify(spec, retryAt, err) })
		}
	}
	if ctx.Err() != nil {
		closeStaged()
		return
	}
	// Report initial probes for newly qualified runtimes before exposing their adapters to runs.
	for _, spec := range needQualify {
		if rt := staged[spec.Name]; rt != nil && a.client != nil && spec.PoolID != "" && !oldSpecs[spec.Name].fullyReserved() {
			release := a.guardPool(spec.PoolID)
			_, _ = a.probeSpec(ctx, spec, rt, true, nil)
			release()
		}
	}

	// Commit the entire configuration atomically under a.mu.
	var toClose []plugin.Runtime

	a.mu.Lock()
	nextSpecs := make(map[string]RuntimeSpec, len(next.Runtimes))
	for _, spec := range next.Runtimes {
		nextSpecs[spec.Name] = spec
	}
	retire := func(name string) {
		if c := a.retireAdapterLocked(a.runtimes[name]); c != nil {
			toClose = append(toClose, c)
		}
		delete(a.runtimes, name)
		delete(a.failed, name)
	}
	for name, old := range a.specs {
		if spec, kept := nextSpecs[name]; !kept || spec.fullyReserved() {
			delete(a.pools, old.PoolID)
			delete(a.unusableModels, name)
			retire(name)
		} else if !sameRuntimeMetadata(old, spec) && !slices.ContainsFunc(needQualify, func(s RuntimeSpec) bool { return s.Name == name }) {
			delete(a.unusableModels, name)
		}
	}
	for _, spec := range needQualify {
		retire(spec.Name)
	}
	maps.Copy(a.runtimes, staged)
	a.specs = nextSpecs

	a.cfg.RepoRoots = next.RepoRoots
	a.cfg.UpgradePolicy, a.cfg.IsolateUserConfig = next.UpgradePolicy, next.IsolateUserConfig
	a.wakePoll()
	a.mu.Unlock()
	for _, wait := range schedule {
		wait()
	}
	if a.hostL3 != nil {
		// The heartbeats of a host run one at a time, so no tick reads the spec now. The live session keeps
		// running; its launch settings apply when it next starts.
		a.hostL3.spec = *next.HostL3
		a.hostL3.probe = a.hostL3.contextProbe()
	}

	for _, rt := range toClose {
		_ = rt.Close()
	}
	a.notifyProbeLoops()
	var reservedErr error
	for _, spec := range next.Runtimes {
		_, err := a.reportReserved(ctx, spec.Name)
		reservedErr = errors.Join(reservedErr, err)
	}
	var probes sync.WaitGroup
	for _, spec := range needReprobe {
		probes.Go(func() { _ = a.probePool(ctx, spec) })
	}
	probes.Wait()
	// L0 hears of a runtime or repository only once the node can serve it. Everything above is
	// already in place, so the next heartbeat repeats just a failed report.
	if err := errors.Join(reservedErr, a.reportDeclaration(ctx)); err != nil {
		a.recordConfigError(nil, false, err)
		return
	}
	a.wakePoll()

	a.mu.Lock()
	a.configError = ""
	var waiting []string
	for _, name := range slices.Sorted(maps.Keys(a.failed)) {
		if reason := a.failed[name].reason; reason != "" {
			waiting = append(waiting, fmt.Sprintf("; runtime %s waits: %s", name, reason))
		}
	}
	a.mu.Unlock()
	a.lastConfigBytes = bytes.Clone(data)
	a.lastConfigExists = true
	a.lastConfigErrKey = ""
	fmt.Fprintf(a.stderr(), "teuet node run: config applied: %s%s\n", appliedSummary(next), strings.Join(waiting, ""))
}

func (a *agent) recordConfigError(data []byte, exists bool, err error) {
	reason, _ := domain.RedactText(err.Error())
	// Deduplicate stderr logging per file change (or identical missing/unreadable error).
	errKey := reason
	if exists {
		a.lastConfigBytes = bytes.Clone(data)
		a.lastConfigExists = true
	} else {
		a.lastConfigBytes = nil
		a.lastConfigExists = false
		if a.lastConfigErrKey == errKey {
			return
		}
	}
	a.lastConfigErrKey = errKey
	a.mu.Lock()
	a.configError = reason
	a.mu.Unlock()
	fmt.Fprintf(a.stderr(), "teuet node run: config reload failed: %s\n", reason)
}

// appliedSummary is what the log line says took effect: a process that hosts a supervisor names the
// member, any other lists its limits and runtimes in file order.
func appliedSummary(c NodeConfig) string {
	if c.HostL3 != nil {
		return fmt.Sprintf("host_l3 member %s", c.HostL3.Member)
	}
	names := make([]string, 0, len(c.Runtimes))
	for _, spec := range c.Runtimes {
		names = append(names, spec.Name)
	}
	limit := func(n int) string {
		if n > 0 {
			return fmt.Sprint(n)
		}
		return "automatic"
	}
	return fmt.Sprintf("concurrency %s, verifier limit %s, runtimes %s", limit(c.Concurrency), limit(c.VerifierConcurrency), strings.Join(names, ","))
}

// repoRoots returns the current repo_roots. A reload replaces the map and never changes it, so a
// run that takes it once keeps the paths it started with.
func (a *agent) repoRoots() map[domain.ID]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.RepoRoots
}

func (a *agent) allowedRepos() []domain.ID {
	return append([]domain.ID{}, slices.Sorted(maps.Keys(a.repoRoots()))...)
}

// Configuration reads run on the heartbeat cadence, independently of renewal.
func (a *agent) runHeartbeatConfig(ctx context.Context) {
	if !a.hostOnly() {
		_ = a.checkHeartbeatConfig(ctx)
		runPeriodic(ctx, a.cfg.HeartbeatInterval, a.checkHeartbeatConfig)
	}
}

func (a *agent) checkHeartbeatConfig(ctx context.Context) error {
	if !a.Draining() && !a.upgradePending.Load() {
		a.maybeReloadConfig(ctx)

	}
	return nil
}
