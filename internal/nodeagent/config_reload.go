package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// NodeConfigName is the live configuration file in the node home directory (SPEC §9.3).
const NodeConfigName = "node.json"

// NodeConfig is node.json, the only place for the settings of a node (SPEC §9.3).
type NodeConfig struct {
	Runtimes []RuntimeSpec `json:"runtimes,omitempty"`
	// RepoRoots maps repository IDs to local checkouts, and external places to "".
	RepoRoots map[domain.ID]string `json:"repo_roots,omitempty"`
	// Concurrency is the number of worker slots in Run. Omitted means 1; a process that hosts a
	// supervisor has 0.
	Concurrency int `json:"concurrency"`
	// VerifierConcurrency caps how many verifier (heavy probe/suite) runs this node executes at
	// once in dedicated slots, on top of Concurrency (SPEC §4.11). 0 means max(1, runtime.NumCPU()/8).
	VerifierConcurrency int `json:"verifier_concurrency,omitzero"`
	// UpgradePolicy is this node's self-upgrade posture; omitted means notify.
	UpgradePolicy UpgradePolicy `json:"upgrade_policy,omitzero"`
	// IsolateUserConfig makes every runtime adapter run with project-only settings: the node
	// owner's global instructions, memory, skills, hooks, and MCP servers are excluded, while
	// credentials and tools stay available (SPEC §12.2).
	IsolateUserConfig bool `json:"isolate_user_config,omitzero"`
	// DeadmanNotifier runs the `teuet deadman` check inside the worker process (SPEC §7.4).
	DeadmanNotifier string `json:"deadman_notifier,omitzero"`
	// HostL3 is the L3 session `node run --host-l3` keeps alive (SPEC §8.3).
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
	c := NodeConfig{Concurrency: 1}
	err := jsonv2.Unmarshal(data, &c, jsonv2.RejectUnknownMembers(true))
	if err == nil {
		err = c.validate()
	}
	if err != nil {
		return NodeConfig{}, fmt.Errorf("%s: %w", NodeConfigName, err)
	}
	return c, nil
}

func (c NodeConfig) validate() error {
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
	if c.Concurrency < 1 {
		return errors.New("concurrency must be at least 1")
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
// takes no worker leases and leaves runtimes, upgrading and the dead-man check to the workers. It
// keeps the policy so that it does not report an upgrade the workers would not.
func (c NodeConfig) ForProcess(hosting bool) (NodeConfig, error) {
	if !hosting {
		c.HostL3 = nil
		return c, nil
	}
	if c.HostL3 == nil {
		return NodeConfig{}, fmt.Errorf("%s declares no host_l3", NodeConfigName)
	}
	return NodeConfig{HostL3: c.HostL3, UpgradePolicy: c.UpgradePolicy}, nil
}

// needsRestart names a changed setting that a running process cannot apply (SPEC §9.3).
func (c NodeConfig) needsRestart(next NodeConfig) error {
	switch {
	case c.DeadmanNotifier != next.DeadmanNotifier:
		return errors.New("a changed deadman_notifier needs a restart")
	case c.HostL3 != nil && (c.HostL3.Member != next.HostL3.Member || c.HostL3.Runtime != next.HostL3.Runtime):
		return errors.New("a changed member or runtime in host_l3 needs a restart")
	}
	return nil
}

func effectiveVerifierLimit(configured int) int {
	if configured < 1 {
		return max(1, runtime.NumCPU()/8)
	}
	return configured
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
	data, err := os.ReadFile(a.cfg.ConfigFile)
	if err == nil {
		a.lastConfigBytes = data
		a.lastConfigExists = true
		if start, err := ParseNodeConfig(data); err == nil {
			a.startConfig, _ = start.ForProcess(a.cfg.HostL3 != nil)
		}
	}
}

// maybeReloadConfig checks ConfigFile on each heartbeat. A wrong file leaves the running
// configuration untouched; any other applies, and a runtime that fails its probe waits for the
// background retry as it does at startup (SPEC §9.3).
func (a *agent) maybeReloadConfig(ctx context.Context) {
	if a.cfg.ConfigFile == "" || ctx.Err() != nil {
		return
	}
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()

	data, err := os.ReadFile(a.cfg.ConfigFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if !a.lastConfigExists {
				return
			}
		}
		a.recordConfigError(nil, false, fmt.Errorf("read %s: %w", NodeConfigName, err))
		return
	}
	if a.lastConfigExists && bytes.Equal(data, a.lastConfigBytes) {
		return
	}

	next, err := ParseNodeConfig(data)
	if err == nil {
		next, err = next.ForProcess(a.cfg.HostL3 != nil)
	}
	if err == nil {
		err = a.startConfig.needsRestart(next)
	}
	if err != nil {
		a.recordConfigError(data, true, err)
		return
	}
	if a.cfg.PrepareRepoRoots != nil {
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
		// slots can serve it.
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
		qualifyCtx, cancel := context.WithTimeout(ctx, qualifyTimeout)
		retryAt, err := a.qualifyAdapter(qualifyCtx, spec, staged[spec.Name])
		cancel()
		if err != nil {
			delete(staged, spec.Name)
			schedule = append(schedule, func() { a.scheduleRequalify(spec, retryAt, err) })
		}
	}
	if ctx.Err() != nil {
		closeStaged()
		return
	}
	// Report initial probes for newly qualified runtimes before exposing their adapters to worker slots.
	for _, spec := range needQualify {
		if rt := staged[spec.Name]; rt != nil && a.client != nil && spec.PoolID != "" && !oldSpecs[spec.Name].fullyReserved() {
			_, _ = a.probeSpec(ctx, spec, rt, true, nil)
		}
	}

	// Commit the entire configuration atomically under a.mu.
	var toClose []plugin.Runtime
	newVLimit := effectiveVerifierLimit(next.VerifierConcurrency)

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
	for name := range a.specs {
		if spec, kept := nextSpecs[name]; !kept || spec.fullyReserved() {
			retire(name)
		}
	}
	for _, spec := range needQualify {
		retire(spec.Name)
	}
	maps.Copy(a.runtimes, staged)
	a.specs = nextSpecs

	oldConc := a.concurrency
	oldVLimit := a.verifierLimit
	a.concurrency = next.Concurrency
	a.cfg.RepoRoots = next.RepoRoots
	a.cfg.UpgradePolicy, a.cfg.IsolateUserConfig = next.UpgradePolicy, next.IsolateUserConfig
	a.verifierLimit = newVLimit
	if next.Concurrency > oldConc {
		a.spawnWorkerSlotsLocked()
		notifySlotLocked(&a.workerNotify)
	}
	if newVLimit > oldVLimit {
		a.spawnWorkerSlotsLocked()
		notifySlotLocked(&a.verifierNotify)
	}
	a.mu.Unlock()
	for _, wait := range schedule {
		wait()
	}
	if a.hostL3 != nil {
		// The heartbeats of a host run one at a time, so no tick reads the spec now. The live session keeps
		// running; its launch settings apply when it next starts.
		a.hostL3.spec, a.hostL3.probe = *next.HostL3, claudeContextProbe(*next.HostL3)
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
	// L0 hears of a runtime or repository only once the slots can serve it. Everything above is
	// already in place, so the next heartbeat repeats just a failed report.
	if err := errors.Join(reservedErr, a.reportDeclaration(ctx)); err != nil {
		a.recordConfigError(nil, false, err)
		return
	}
	a.resetLeasePolls()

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
	fmt.Fprintf(a.stderr(), "teuet node run: config applied: %s%s\n", appliedSummary(next, newVLimit), strings.Join(waiting, ""))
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
func appliedSummary(c NodeConfig, verifierLimit int) string {
	if c.HostL3 != nil {
		return fmt.Sprintf("host_l3 member %s", c.HostL3.Member)
	}
	names := make([]string, 0, len(c.Runtimes))
	for _, spec := range c.Runtimes {
		names = append(names, spec.Name)
	}
	return fmt.Sprintf("concurrency %d, verifier limit %d, runtimes %s", c.Concurrency, verifierLimit, strings.Join(names, ","))
}
