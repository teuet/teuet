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
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// NodeConfigName is the live configuration file in the node home directory (SPEC §9.3).
const NodeConfigName = "node.json"

// NodeConfig is the parsed contents of node.json. Nil fields were omitted from the file.
type NodeConfig struct {
	Runtimes            []RuntimeSpec
	Concurrency         *int
	VerifierConcurrency *int
}

type rawNodeConfig struct {
	Runtimes            []json.RawMessage `json:"runtimes"`
	Concurrency         *int              `json:"concurrency"`
	VerifierConcurrency *int              `json:"verifier_concurrency"`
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
		s.Name, s.Command = strings.TrimSpace(s.Name), strings.TrimSpace(s.Command)
		if s.Name == "" || s.Command == "" {
			return RuntimeSpec{}, errors.New("runtime JSON requires name and command")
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

// ParseNodeConfig decodes node.json, refusing unknown fields and duplicate runtime names.
func ParseNodeConfig(data []byte) (NodeConfig, error) {
	var raw rawNodeConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return NodeConfig{}, fmt.Errorf("read %s: %w", NodeConfigName, err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return NodeConfig{}, fmt.Errorf("read %s: expected exactly one JSON value", NodeConfigName)
	}
	out := NodeConfig{
		Concurrency:         raw.Concurrency,
		VerifierConcurrency: raw.VerifierConcurrency,
	}
	if raw.Runtimes != nil {
		runtimes := make([]RuntimeSpec, 0, len(raw.Runtimes))
		seen := make(map[string]bool, len(raw.Runtimes))
		for i, elem := range raw.Runtimes {
			spec, err := ParseRuntimeSpec(string(elem))
			if err != nil {
				return NodeConfig{}, fmt.Errorf("%s runtimes[%d]: %w", NodeConfigName, i, err)
			}
			if seen[spec.Name] {
				return NodeConfig{}, fmt.Errorf("%s runtimes[%d]: duplicate runtime %q", NodeConfigName, i, spec.Name)
			}
			seen[spec.Name] = true
			runtimes = append(runtimes, spec)
		}
		out.Runtimes = runtimes
	}
	return out, nil
}

// ValidateConcurrency checks concurrency and verifier_concurrency against the flag rules (SPEC §4, §9.3).
func ValidateConcurrency(concurrency, verifierConcurrency int, hasHostL3 bool) error {
	if concurrency < 0 || (concurrency == 0 && !hasHostL3) {
		return errors.New("concurrency must be at least 1 (or 0 with --host-l3)")
	}
	if verifierConcurrency < 0 || verifierConcurrency > concurrency {
		return errors.New("verifier_concurrency must be between 0 and concurrency")
	}
	return nil
}

// ResolveNodeConfig merges file settings with startup defaults and flag-fixed overrides.
func ResolveNodeConfig(
	nc NodeConfig,
	hasHostL3 bool,
	defaultRuntimes []RuntimeSpec,
	fixedRuntimes bool,
	concurrency int,
	fixedConcurrency bool,
	verifierConcurrency int,
	fixedVerifierConcurrency bool,
) ([]RuntimeSpec, int, int, error) {
	if nc.Concurrency != nil && (*nc.Concurrency < 0 || (*nc.Concurrency == 0 && !hasHostL3)) {
		return nil, 0, 0, fmt.Errorf("%s: concurrency must be at least 1 (or 0 with --host-l3)", NodeConfigName)
	}
	if nc.VerifierConcurrency != nil && *nc.VerifierConcurrency < 0 {
		return nil, 0, 0, fmt.Errorf("%s: verifier_concurrency must be non-negative", NodeConfigName)
	}
	runtimes := defaultRuntimes
	if !fixedRuntimes && nc.Runtimes != nil {
		runtimes = nc.Runtimes
	}
	if !fixedConcurrency {
		if nc.Concurrency != nil {
			concurrency = *nc.Concurrency
		} else {
			concurrency = 1
		}
	}
	if !fixedVerifierConcurrency {
		if nc.VerifierConcurrency != nil {
			verifierConcurrency = *nc.VerifierConcurrency
		} else {
			verifierConcurrency = 0
		}
	}
	if err := ValidateConcurrency(concurrency, verifierConcurrency, hasHostL3); err != nil {
		return nil, 0, 0, fmt.Errorf("%s: %w", NodeConfigName, err)
	}
	return runtimes, concurrency, verifierConcurrency, nil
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
	if !slices.Equal(a.Models, b.Models) ||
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
	}
}

// maybeReloadConfig checks ConfigFile on each heartbeat and applies a changed file as a whole
// or leaves the running configuration untouched (SPEC §9.3).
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

	nc, err := ParseNodeConfig(data)
	if err != nil {
		a.recordConfigError(data, true, err)
		return
	}

	a.mu.Lock()
	curConc := a.concurrency
	curVConc := a.configuredVerifierConcurrency
	a.mu.Unlock()

	newRuntimes, newConc, newVConc, err := ResolveNodeConfig(
		nc,
		a.cfg.HostL3 != nil,
		a.initialRuntimes,
		a.cfg.FixedRuntimes,
		curConc,
		a.cfg.FixedConcurrency,
		curVConc,
		a.cfg.FixedVerifierConcurrency,
	)
	if err != nil {
		a.recordConfigError(data, true, err)
		return
	}

	var staged map[string]plugin.Runtime
	var needQualify, needReprobe []RuntimeSpec
	var runtimesChanged bool
	if !a.cfg.FixedRuntimes {
		a.mu.Lock()
		oldSpecs := maps.Clone(a.specs)
		oldRuntimes := maps.Clone(a.runtimes)
		a.mu.Unlock()

		newNames := make([]string, 0, len(newRuntimes))
		for _, spec := range newRuntimes {
			newNames = append(newNames, spec.Name)
			old, existed := oldSpecs[spec.Name]
			if !existed || oldRuntimes[spec.Name] == nil || !sameAdapterIdentity(old, spec) {
				needQualify = append(needQualify, spec)
			} else if !sameRuntimeMetadata(old, spec) && spec.PoolID != "" {
				needReprobe = append(needReprobe, spec)
			}
		}
		oldNames := slices.Sorted(maps.Keys(oldSpecs))
		slices.Sort(newNames)
		runtimesChanged = !slices.Equal(oldNames, newNames)

		if len(needQualify) > 0 {
			if a.host == nil {
				a.recordConfigError(data, true, errors.New("plugin host is required to qualify runtimes"))
				return
			}
			staged = make(map[string]plugin.Runtime, len(needQualify))
			for _, spec := range needQualify {
				rt, qerr := a.qualifyCandidate(ctx, spec)
				if qerr != nil {
					for _, s := range staged {
						_ = s.Close()
					}
					a.recordConfigError(data, true, fmt.Errorf("runtime %q: %w", spec.Name, qerr))
					return
				}
				staged[spec.Name] = rt
			}
			// Report initial probes for newly qualified runtimes before exposing their adapters to worker slots.
			for _, spec := range needQualify {
				if a.client != nil && spec.PoolID != "" {
					_, _ = a.probeSpec(ctx, spec, staged[spec.Name], true, nil)
				}
			}
		}
	}

	// Commit the entire configuration atomically under a.mu.
	var toClose []plugin.Runtime
	var concIncreased, verifierIncreased bool
	newVLimit := effectiveVerifierLimit(newVConc)

	a.mu.Lock()
	if !a.cfg.FixedRuntimes {
		nextSpecs := make(map[string]RuntimeSpec, len(newRuntimes))
		for _, spec := range newRuntimes {
			nextSpecs[spec.Name] = spec
		}
		for name, oldRT := range a.runtimes {
			_, kept := nextSpecs[name]
			_, replaced := staged[name]
			if !kept || replaced {
				if c := a.retireAdapterLocked(oldRT); c != nil {
					toClose = append(toClose, c)
				}
				if !kept {
					delete(a.runtimes, name)
					delete(a.failed, name)
				}
			}
		}
		for name, rt := range staged {
			a.runtimes[name] = rt
			delete(a.failed, name)
		}
		a.specs = nextSpecs
	}

	oldConc := a.concurrency
	oldVLimit := a.verifierLimit
	a.concurrency = newConc
	a.configuredVerifierConcurrency = newVConc
	a.verifierLimit = newVLimit
	if newConc > oldConc {
		concIncreased = true
		a.spawnWorkerSlotsLocked()
		a.notifyWorkersLocked()
	}
	if newVLimit > oldVLimit {
		verifierIncreased = true
		a.notifyVerifiersLocked()
	}
	a.configError = ""
	a.mu.Unlock()

	a.lastConfigBytes = bytes.Clone(data)
	a.lastConfigExists = true
	a.lastConfigErrKey = ""

	for _, rt := range toClose {
		_ = rt.Close()
	}
	if !a.cfg.FixedRuntimes {
		a.notifyProbeLoops()
	}
	if concIncreased || verifierIncreased || len(needQualify) > 0 || len(needReprobe) > 0 || runtimesChanged {
		a.resetLeasePolls()
	}
	if runtimesChanged {
		_ = a.syncDeclaredRuntimes(ctx)
	}
	for _, spec := range needReprobe {
		_ = a.probePool(ctx, spec)
	}
}

func (a *agent) qualifyCandidate(ctx context.Context, spec RuntimeSpec) (plugin.Runtime, error) {
	qCtx, cancel := context.WithTimeout(ctx, qualifyTimeout)
	defer cancel()
	rt, err := a.host.StartRuntime(qCtx, spec.Command, spec.Args...)
	if err != nil {
		return nil, fmt.Errorf("start adapter: %w", err)
	}
	env, revoke, err := a.mintProbeEnv(qCtx, spec.PoolID)
	if err != nil {
		_ = rt.Close()
		return nil, fmt.Errorf("mint probe credentials: %w", err)
	}
	_, qualifyErr := qualifyRuntime(qCtx, a.host, rt, spec.probeRequest(env))
	revoke()
	if qualifyErr != nil {
		_ = rt.Close()
		return nil, qualifyErr
	}
	return rt, nil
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
