package nodeagent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

const (
	defaultHeartbeatInterval = 30 * time.Second
	defaultProbeInterval     = 10 * time.Minute
	defaultPollInterval      = 1 * time.Second
)

// DefaultRunWall bounds one run when the dossier sets no wall cap, so a wedged
// run cannot hold its lease (and be heartbeated) forever.
const DefaultRunWall = 2 * time.Hour

// drainGrace is the margin past a run's wall limit for it to end, deliver, and
// report its receipt before a draining node cancels it.
const drainGrace = 5 * time.Minute

// DefaultDrainTimeout is how long a draining node waits for runs under the default
// wall limit: one run limit plus margin to end, deliver, and report.
const DefaultDrainTimeout = DefaultRunWall + drainGrace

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

// probeTimeout bounds one periodic probe pass (adapter start, probe, and any
// non-interactive login attempt). It is a var so tests can shorten it.
var probeTimeout = 2 * time.Minute

// probeReportTimeout bounds sending a periodic probe's report to the kernel so
// a hanging server cannot stop the pool's probe loop. It is a var so tests can
// shorten it.
var probeReportTimeout = 30 * time.Second

// defaultRunWall is DefaultRunWall; a var so tests can shorten it without a runtime knob.
var defaultRunWall = DefaultRunWall

// runSilentLimit bounds inactivity after a worker has reported Progress (SPEC §8.3).
// A var so tests can shorten it; there is no runtime knob.
var runSilentLimit = 20 * time.Minute

// worktreeGCInterval is how often the node reclaims worktrees of terminal dossiers.
const worktreeGCInterval = 10 * time.Minute

// defaultUpgradeCheckInterval is how often a node checks the target version its last
// heartbeat advertised against its own self-upgrade policy (SPEC requirement 2), jittered
// (see jitter in idle_poll.go) so a whole fleet restarted together does not then all check,
// or all download an auto policy's release tarball, in lockstep.
const defaultUpgradeCheckInterval = 10 * time.Minute

type wallClock struct{}

func (wallClock) Now() time.Time { return domain.UTC(time.Now()) }

type agent struct {
	cfg         Config
	client      KernelClient
	host        plugin.Host
	worktrees   WorktreeManager
	mergeRunner merge.Runner
	verifier    plugin.Verifier
	clock       domain.Clock
	scanContent func(domain.ArtifactType, []byte) ([]byte, domain.SecretScan)
	store       nodeStore

	mu             sync.Mutex
	specs          map[string]RuntimeSpec
	runtimes       map[string]plugin.Runtime
	inUse          map[plugin.Runtime]int
	retired        map[plugin.Runtime]bool
	activeAdapter  map[domain.ID]plugin.Runtime
	hadProcess     map[domain.ID]bool // the adapter of the run named a process when it started
	activeLeases   map[domain.ID]int64
	activeRuntimes map[domain.ID]activeRuntime
	// lastEvent is the node-clock time of each active lease's last observed activity
	// (SPEC §5.1 run_silent, §8.3).
	lastEvent map[domain.ID]time.Time
	checks    map[domain.ID][]*domain.CheckProgress
	// sessionID is the adapter-reported runtime session id of each active lease, once seen
	// (SPEC §8.3, §8.7): reported on the next heartbeat so L0 records it on the
	// run before any receipt, surviving a later revoke or crash.
	sessionID map[domain.ID]string
	// runtimeOf names each active lease's runtime, so a live `teuet say` message can
	// find the one adapter handle currently executing it (SPEC §2.7); a runtime adapter process runs at most one lease at a time.
	runtimeOf map[domain.ID]string
	// pendingAck lists live message IDs this node has already handed to a runtime
	// (or, lacking one, nothing yet) and must report delivered on its next
	// LiveMessages call (SPEC §2.7).
	pendingAck    []domain.ID
	heartbeatLoop bool
	// targetVersion is the release version this node's last heartbeat response advertised
	// (SPEC requirement 1); "" until the first successful heartbeat.
	targetVersion string
	// upgradeAvailable is the target version to report as available under a notify policy
	// this heartbeat (SPEC requirement 2): recomputed on every upgrade check, so it clears
	// again once the node catches up.
	upgradeAvailable string
	upgradeFailure   *string                       // A pending failure, cleared only when that report is acknowledged.
	observedInstance string                        // current worker instance reported by L0 in the last heartbeat
	heartbeats       int64                         // heartbeats started so far
	external         []kernel.ExternalChange       // open external changes listed by the newest answered heartbeat
	externalFrom     int64                         // the number of that heartbeat
	externalWatches  map[domain.Hash]externalWatch // by operation, owned by askExternal
	// failed holds runtimes that did not qualify, scheduled for a background
	// requalification attempt (SPEC §4.3, §8.1, §8.3): a quota failure schedules
	// against its pool's circuit retry_at, otherwise defaultRequalifyBackoff with
	// exponential backoff on repeated failure.
	failed map[string]*failedRuntime
	// unusableModels tracks model profiles a vendor rejected with unknown_model per runtime
	// so one unusable profile does not take the runtime's other profiles out of service.
	unusableModels map[string]map[modelProfile]bool
	// probeWakes tracks per-pool quota reset wakeups for probeLoop (SPEC §8.5).
	probeWakes map[domain.ID]*poolProbeWake
	probeSync  chan struct{}

	draining       atomic.Bool
	drainUpdate    chan struct{}
	upgradePending atomic.Bool

	// Dynamic worker and verifier concurrency limits, guarded by mu (SPEC §4, §9.3).
	concurrency        int
	verifierConfigured int
	inFlightWorkers    int
	runMemory          map[domain.ID]*runMemory // counted runs from grant through completion
	memoryHistory      map[domain.RunRole][]memoryPeak
	memoryError        error
	memorySampleMu     sync.Mutex // serializes process snapshots
	activeVerifiers    int
	extraChecks        int        // additional check places without leases
	checkAdmission     sync.Mutex // keeps check reservations and pull capacity in step
	workReady          chan struct{}
	pools              map[domain.ID]domain.PoolSnapshot // L0's answer to the last probe of each pool

	checkCapacityChanged chan struct{} // guarded by mu, closed when waiting checks can retry admission

	// Live node.json watch state: reloadMu is held by the one reload in flight, reloads waits for it; configError is
	// guarded by mu so sendHeartbeat reads it race-free.
	startConfig      NodeConfig // node.json at startup, the base for needsRestart
	reloadMu         sync.Mutex
	reloads          sync.WaitGroup
	joining          []RuntimeSpec               // runtimes of the file a reload is applying, guarded by mu
	hookChecks       map[domain.ID]chan struct{} // guarded by mu
	lastConfigBytes  []byte
	lastConfigExists bool
	lastConfigErrKey string
	configError      string
	leaseError       string // why the last granted lease could not be read; guarded by mu

	// instance is a random id generated once for this `node run` process (SPEC §8.3, §9.3):
	// it lets the kernel tell this instance from the one that ran before or after it on the
	// same node ID, across a restart, for the node_lost/node_duplicate detectors (§5.1).
	instance string

	registry *processRegistry // node-local adapter process registry (SPEC §9.11); nil disables it
	reapOnce sync.Once

	// activeRuns is the node-local list of runs this node is currently executing, for
	// `teuet node runs`/`teuet node attach`; nil disables it (attach.go).
	activeRuns *activeRunRegistry

	// hostL3 keeps cfg.HostL3's session alive, when set (SPEC §7.8); see
	// host_l3.go. nil when the node is not hosting an L3 for anyone.
	hostL3 *hostL3Supervisor

	inspectRootUsage func(context.Context, ...string) RootReport // nil uses the package function
	rootScan         sync.Mutex
	roots            atomic.Pointer[RootReport]
	machine          Machine // last lease-poll reading, guarded by mu
	machineRead      bool
	machineStarts    int // starting runs when that reading began
}

// failedRuntime tracks one runtime spec awaiting qualification or requalification.
// backoff == 0 means the runtime has not been checked yet; backoff > 0 means it
// failed at least once and is waiting for nextAt before retrying.
type failedRuntime struct {
	reason  string
	nextAt  time.Time
	backoff time.Duration
}

type poolProbeWake struct {
	resetAt time.Time
	ch      chan struct{}
	busy    chan struct{} // held by guardPool
}

// New constructs a pull-only node agent over injected client, plugin host, worktree, merge, and verifier ports (SPEC §4.1, §12.2).
func New(
	cfg Config,
	client KernelClient,
	host plugin.Host,
	worktrees WorktreeManager,
	mergeRunner merge.Runner,
	verifier plugin.Verifier,
	clock domain.Clock,
) Agent {
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = defaultProbeInterval
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.UpgradeCheckInterval <= 0 {
		cfg.UpgradeCheckInterval = defaultUpgradeCheckInterval
	}
	if cfg.Concurrency < 0 {
		cfg.Concurrency = 0
	}
	if clock == nil {
		clock = wallClock{}
	}
	if cfg.CASPresigner == nil {
		cfg.CASPresigner, _ = client.(CASPresigner)
	}
	specs := make(map[string]RuntimeSpec, len(cfg.Runtimes))
	failed := make(map[string]*failedRuntime, len(cfg.Runtimes))
	for _, spec := range cfg.Runtimes {
		specs[spec.Name] = spec
		failed[spec.Name] = &failedRuntime{}
	}
	a := &agent{
		cfg:                cfg,
		client:             client,
		host:               host,
		worktrees:          worktrees,
		mergeRunner:        mergeRunner,
		verifier:           verifier,
		clock:              clock,
		scanContent:        cas.ScanContent,
		specs:              specs,
		runtimes:           make(map[string]plugin.Runtime),
		inUse:              make(map[plugin.Runtime]int),
		retired:            make(map[plugin.Runtime]bool),
		activeAdapter:      make(map[domain.ID]plugin.Runtime),
		activeLeases:       make(map[domain.ID]int64),
		lastEvent:          make(map[domain.ID]time.Time),
		failed:             failed,
		concurrency:        cfg.Concurrency,
		verifierConfigured: cfg.VerifierConcurrency,
		drainUpdate:        make(chan struct{}, 1),
		workReady:          make(chan struct{}, 1),
		pools:              make(map[domain.ID]domain.PoolSnapshot),
		probeSync:          make(chan struct{}, 1),
		registry:           newProcessRegistry(cfg.StateDir),
		activeRuns:         newActiveRunRegistry(cfg.StateDir),
		instance:           rand.Text(),
	}
	a.initConfigWatch()
	if cfg.HostL3 != nil {
		l3 := l3CLI{program: ownProgram(cfg), target: cfg.CLITarget, member: cfg.HostL3.Member}
		a.hostL3 = newHostL3Supervisor(cfg, *cfg.HostL3, client, clock, l3.brief, l3.journal, nil)
		a.hostL3.probe = claudeContextProbe(*cfg.HostL3, a.hostL3.observeUsage)
		a.hostL3.waitNews = l3.wait
		a.hostL3.statusLines = l3.statusLines
		a.hostL3.sessionStatus = func(ctx context.Context) string { return claudeSessionStatus(ctx, cfg.HostL3.Member) }
		a.hostL3.loadCacheRatio = func(ctx context.Context) (*float64, *float64) {
			// The ratio comes from the vendor whose session claudeContextProbe reads,
			// whatever host_l3.runtime is named (SPEC §7.8).
			return runtimeCacheWriteReadRatio(ctx, host, "claude")
		}
		a.hostL3.proof = rand.Text() + rand.Text()
	}
	return a
}

// runtimeCacheWriteReadRatio reads the vendor's cache write-to-read cost ratios (default/5m and
// optional 1h) from the vendor's runtime adapter handshake, returning nils when unavailable (SPEC §7.8).
func runtimeCacheWriteReadRatio(ctx context.Context, host plugin.Host, vendor string) (*float64, *float64) {
	if host == nil || strings.TrimSpace(vendor) == "" {
		return nil, nil
	}
	name := "teuet-runtime-" + vendor
	var cmd string
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			cmd = cand
		}
	}
	if cmd == "" {
		var err error
		if cmd, err = exec.LookPath(name); err != nil {
			return nil, nil
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rt, err := host.StartRuntime(probeCtx, cmd)
	if err != nil {
		return nil, nil
	}
	hs := rt.Handshake()
	_ = rt.Close()
	return hs.CacheWriteReadRatio, hs.CacheWriteReadRatio1h
}

// l3CLI runs this node's own `teuet` commands for the hosted member (SPEC §7.8) rather than
// duplicating them here. The process may use another home than its environment selects, so
// target names the home and the server, and L0 refuses a wait for anybody but the member.
type l3CLI struct {
	program string
	target  []string
	member  domain.ID
}

// ownProgram names the program that this process runs, whatever PATH holds, also after an
// upgrade replaced or removed its file. The link of the Linux kernel still reaches it then;
// elsewhere the host keeps a copy from its start.
func ownProgram(cfg Config) string {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe"
	}
	exe, err := os.Executable()
	kept := filepath.Join(cfg.StateDir, "l3-program-"+string(cfg.HostL3.Member))
	if err == nil {
		err = copyFile(exe, kept)
	}
	if err != nil {
		if cfg.Stderr != nil {
			fmt.Fprintf(cfg.Stderr, "keep a copy of the host's program: %v\n", err)
		}
		return exe // it works until the file changes
	}
	return kept
}

func (l l3CLI) run(ctx context.Context, args ...string) ([]byte, error) {
	args = slices.Concat(l.target, args)
	out, err := exec.CommandContext(ctx, l.program, args...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return out, err
}

// runL3 runs a `teuet l3` command for the member.
func (l l3CLI) runL3(ctx context.Context, args ...string) ([]byte, error) {
	return l.run(ctx, slices.Concat([]string{"l3"}, args, []string{"--json", "--owner", string(l.member)})...)
}

// brief returns the JSON that the brief file of the hosted session holds.
func (l l3CLI) brief(ctx context.Context) (string, error) {
	out, err := l.runL3(ctx, "brief")
	return string(out), err
}

// journal reads the whole latest journal: the brief carries only its beginning. A member who
// never saved one has an empty journal at version 0.
func (l l3CLI) journal(ctx context.Context) (domain.L3Journal, error) {
	var journal domain.L3Journal
	out, err := l.runL3(ctx, "journal", "show")
	if err != nil {
		if strings.Contains(err.Error(), "(current version is 0)") {
			err = nil
		}
		return journal, err
	}
	return journal, json.Unmarshal(out, &journal)
}

// statusLines returns the lines of `teuet status`.
func (l l3CLI) statusLines(ctx context.Context) ([]domain.StatusLine, error) {
	var view struct {
		Status []domain.StatusLine `json:"status"`
	}
	out, err := l.run(ctx, "status", "--json")
	if err == nil {
		err = json.Unmarshal(out, &view)
	}
	if err != nil {
		return nil, fmt.Errorf("teuet status: %w", err)
	}
	return view.Status, nil
}

// wait runs one `teuet l3 wait` after cursor. Its own time limit is no error.
func (l l3CLI) wait(ctx context.Context, cursor int64) (domain.WaitInboxResult, error) {
	var result domain.WaitInboxResult
	out, err := l.runL3(ctx, "wait", "--after", strconv.FormatInt(cursor, 10))
	if json.Unmarshal(out, &result) == nil && result.TimedOut {
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("teuet l3 wait: %w", err)
	}
	return result, json.Unmarshal(out, &result)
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
		if spec.Reserve != nil {
			applyQuotaReserve(&req, *spec.Reserve)
		}
		if resp.Error != nil {
			req.ErrorClass = string(resp.Error.Class)
			req.RetryAt = resp.Error.RetryAt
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

// Stop reporting a checkout when an operation discovers that protection was lost.
// As with a reload, in-flight runs keep the paths they already took.
func (a *agent) stopServingUnprotected(ctx context.Context, id domain.ID, root string, cause error) {
	if id == "" || !errors.Is(cause, merge.ErrUnprotectedRepository) {
		return
	}
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()
	a.mu.Lock()
	if a.cfg.RepoRoots[id] != root {
		a.mu.Unlock()
		return
	}
	roots := maps.Clone(a.cfg.RepoRoots)
	delete(roots, id)
	a.cfg.RepoRoots = roots
	a.mu.Unlock()
	msg, _ := domain.RedactText(cause.Error())
	fmt.Fprintf(a.stderr(), "teuet node run: repository %s not served: %s\n", id, msg)
	if err := a.reportDeclaration(ctx); err != nil {
		a.recordConfigError(nil, false, err)
	}
}

// RunOnce pulls and executes at most one leased run (SPEC §4.1).
func (a *agent) RunOnce(ctx context.Context) (bool, error) {
	return a.pullAndRun(ctx, nil)
}

func (a *agent) pullAndRun(ctx context.Context, target *dispatch.AcceptanceTarget) (bool, error) {
	if a.client == nil {
		return false, errors.New("kernel client is required")
	}
	// Reap, once, before this node claims its first lease (SPEC §9.11): any adapter
	// process group a prior incarnation of this node left running is this node's own
	// responsibility, and it must not start claiming work while one might still be
	// running unsupervised.
	a.reapOnce.Do(a.reapLeftovers)
	capacity, pull, done, err := a.claimRun(ctx, ctx, "", target)
	if err != nil {
		return false, err
	}
	if !pull.Leased || pull.Run == nil {
		if !capacity.Allowed {
			return false, &RunCapacityError{capacity}
		}
		return false, nil
	}
	defer done()
	sampleCtx, stopSampling := context.WithCancel(ctx)
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		runPeriodic(sampleCtx, memorySampleInterval, a.sampleRunMemory)
	}()
	defer func() {
		stopSampling()
		<-sampled
	}()
	return true, a.runClaimedLease(ctx, pull)
}

// ErrInterrupted stops foreground work while leaving its session available for resume.
var ErrInterrupted = errors.New("interrupted by the person running teuet do")

const interruptedReceiptTimeout = 5 * time.Second

func (a *agent) runClaimedLease(ctx context.Context, pull kernel.PullLeaseResult) error {
	receipt, err := a.runLeasedRun(ctx, pull.Run.Classified(), pull)
	if errors.Is(err, errRunEnded) {
		// Only a model run carries usage; a verifier or merge has nothing to report.
		if model := pull.Run.Role != domain.RunVerifier && pull.Run.Role != domain.RunMerge; model && receipt.RunID != "" &&
			(receipt.Tokens != nil || receipt.TokenParts != (domain.TokenParts{}) || receipt.Cost != nil) {
			_ = a.recordReceipt(ctx, receipt)
		}
		return nil
	}
	if err != nil {
		return err
	}
	err = a.recordReceipt(ctx, receipt)
	if err != nil && context.Cause(ctx) == ErrInterrupted {
		receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptedReceiptTimeout)
		defer cancel()
		err = a.recordReceipt(receiptCtx, receipt)
	}
	_, _ = a.reportReserved(ctx, pull.Run.Runtime)
	return err
}

var errRunEnded = errors.New("run ended in the ledger")

type activeRuntime struct {
	stop context.CancelCauseFunc
	done chan struct{}
	wall time.Duration
}

// runLeasedRun executes one already-leased run to a receipt. ctx bounds the run
// itself (not the claim that produced it): cancelling it is the only thing that
// aborts a run in progress.
func (a *agent) runLeasedRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) (kernel.RunReceipt, error) {
	runCtx, stop := context.WithCancelCause(ctx)
	active := activeRuntime{stop: stop, done: make(chan struct{}), wall: runWallLimit(run, pull)}
	a.mu.Lock()
	if a.activeRuntimes == nil {
		a.activeRuntimes = make(map[domain.ID]activeRuntime)
	}
	a.activeRuntimes[run.ID] = active
	a.mu.Unlock()
	if a.drainUpdate != nil {
		select {
		case a.drainUpdate <- struct{}{}:
		default:
		}
	}
	defer a.trackLease(run)()

	stopHB := a.maybeStartRunHeartbeat(ctx)
	defer stopHB()

	receipt := a.executeRun(runCtx, run, pull)
	// A live-message response can arrive while the receipt is being prepared or sent.
	a.mu.Lock()
	delete(a.activeRuntimes, run.ID)
	close(active.done)
	a.mu.Unlock()
	stop(nil)
	if context.Cause(runCtx) == errRunEnded {
		receipt.RunID, receipt.LeaseEpoch = run.ID, run.LeaseEpoch
		receipt.Outcome = domain.RunCancelled
		receipt.Artifacts, receipt.Probes = nil, nil
		receipt.DeliverySHA256, receipt.RepoDeliveries, receipt.RetryAt = nil, nil, nil
		return receipt, errRunEnded
	}
	interrupted := context.Cause(runCtx) == ErrInterrupted
	uploadCtx := ctx
	if interrupted {
		receipt = interruptedRunReceipt(run, receipt)
		var cancel context.CancelFunc
		uploadCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), interruptedReceiptTimeout)
		defer cancel()
	}
	if a.cfg.CASPresigner != nil && len(receipt.Artifacts) != 0 {
		if err := a.uploadReceiptArtifacts(uploadCtx, &receipt); err != nil {
			switch {
			case interrupted:
				receipt.Artifacts = nil
			case context.Cause(ctx) == ErrInterrupted:
				receipt = interruptedRunReceipt(run, receipt)
				receipt.Artifacts = nil
			case ctx.Err() != nil:
				return receipt, ctx.Err()
			default:
				message, _ := domain.RedactText(err.Error())
				var withheld *evidenceWithheldError
				if errors.As(err, &withheld) && (run.Role == domain.RunVerifier || withheld.checkID != "") {
					receipt.Outcome = domain.RunFailed
					receipt.ErrorClass = string(domain.FailureVerificationDefect)
					receipt.ErrorMessage = message
				} else {
					failReceipt(&receipt, plugin.ErrorEnvironment, "upload receipt artifacts: %s", message)
				}
				receipt.Artifacts, receipt.Probes = nil, nil
				receipt.DeliverySHA256, receipt.RepoDeliveries, receipt.RetryAt = nil, nil, nil
				receipt.PatchIdentity, receipt.PatchWithheld, receipt.Review = "", "", nil
				receipt.FileStats, receipt.ChangedPaths, receipt.BundleFiles = nil, nil, nil
			}
		}
	}
	receipt.RunID, receipt.LeaseEpoch = run.ID, run.LeaseEpoch
	if receipt.InstructionSurfaceDigest == "" {
		receipt.InstructionSurfaceDigest = a.runtimeInstructionSurfaceDigest(run.Runtime)
	}
	return receipt, nil
}

func runWall(limit *time.Duration) time.Duration {
	if limit != nil && *limit > 0 {
		return *limit
	}
	return defaultRunWall
}

func runWallLimit(run domain.Run, pull kernel.PullLeaseResult) time.Duration {
	wall := runWall(pull.WallCap)
	if run.Role == domain.RunWorker && !pull.DesignRun && len(pull.PathClaims) > 1 {
		return wall * time.Duration(len(pull.PathClaims))
	}
	return wall
}

func (a *agent) drainWait() time.Duration {
	if a.cfg.DrainTimeout > 0 {
		return a.cfg.DrainTimeout
	}
	wall := defaultRunWall
	a.mu.Lock()
	for _, active := range a.activeRuntimes {
		if active.wall > wall {
			wall = active.wall
		}
	}
	a.mu.Unlock()
	return wall + drainGrace
}

// executeRun does the work of a run of any role in a temporary directory of its own. When it
// returns, the processes of the run have ended and the directory is gone (SPEC §9.11).
func (a *agent) executeRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) (receipt kernel.RunReceipt) {
	dir, err := makeRunDir(run)
	if err != nil {
		receipt = environmentFailure("prepare the temporary directory of the run: %v", err)
		setZeroCost(&receipt)
		return receipt
	}
	entry, mark := plugin.NewMark(os.Environ())
	a.markRunMemory(run.ID, mark)
	defer a.recordActiveRun(run, dir, mark)()
	defer func() { receipt.WorktreePath = filepath.ToSlash(receipt.WorktreePath) }()
	ctx = merge.WithMark(merge.WithTempDir(ctx, filepath.Join(shortRunDir(dir), runTempName)), entry)
	if run.Role == domain.RunVerifier || run.Role == domain.RunMerge {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, runWall(pull.WallCap))
		defer cancel()
	}
	switch run.Role {
	case domain.RunWorker:
		return a.executeWorkerRun(ctx, run, pull)
	case domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor, domain.RunProposer:
		return a.executeRuntimeRun(ctx, run, pull, a.repoRoots())
	case domain.RunVerifier:
		receipt = a.verifyDelivery(ctx, run, pull.Brief, pull.PathClaims, pull.SharedTargets)
	case domain.RunMerge:
		receipt = a.executeMergeRun(WithLeaseNonce(ctx, pull.LeaseNonce), run, pull.Brief, mark)
	default:
		return environmentFailure("unsupported run role %q", run.Role)
	}
	setZeroCost(&receipt)
	return receipt
}

// Keep the session and transcript. Any commit stays in the worktree for resume.
func interruptedRunReceipt(run domain.Run, receipt kernel.RunReceipt) kernel.RunReceipt {
	return kernel.RunReceipt{
		Outcome: domain.RunCancelled, ErrorMessage: ErrInterrupted.Error(),
		SessionID: cmp.Or(receipt.SessionID, run.SessionID), WorktreePath: cmp.Or(receipt.WorktreePath, run.WorktreePath), ContextTokens: receipt.ContextTokens,
		UsageScope: receipt.UsageScope, Tokens: receipt.Tokens, TokenParts: receipt.TokenParts,
		TokensBeforeFirstWrite: receipt.TokensBeforeFirstWrite, StepUsage: receipt.StepUsage, Cost: receipt.Cost, CostBasis: receipt.CostBasis,
		Artifacts: slices.DeleteFunc(receipt.Artifacts, func(a domain.Artifact) bool { return a.Type != domain.ArtifactLog }),
	}
}

// runtimeInstructionSurfaceDigest reports the qualified adapter's own handshake digest for
// name's user-level instruction surface, carried onto the run's receipt next to
// policy_pack_ver (SPEC §12.2; dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). An unqualified or
// unknown runtime reports no digest rather than guessing.
func (a *agent) runtimeInstructionSurfaceDigest(name string) string {
	a.mu.Lock()
	rt := a.runtimes[name]
	a.mu.Unlock()
	if rt == nil {
		return ""
	}
	return rt.Handshake().InstructionSurfaceDigest
}

// RunUntilLeased polls for a single lease and reports whether it ran one. When the timeout ends
// while the node may start no model run, the error is a *RunCapacityError with the reason.
func (a *agent) RunUntilLeased(ctx context.Context, timeout time.Duration, target *dispatch.AcceptanceTarget) (bool, error) {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(a.cfg.PollInterval)
	defer ticker.Stop()
	for {
		worked, err := a.pullAndRun(ctx, target)
		var full *RunCapacityError
		if worked || err != nil && !errors.As(err, &full) {
			return worked, err
		}
		select {
		case <-deadline.Done():
			return false, cmp.Or(ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

func setZeroCost(receipt *kernel.RunReceipt) {
	if receipt.Cost == nil {
		zero := 0.0
		basis := domain.BasisMeasured
		receipt.Cost = &zero
		receipt.CostBasis = &basis
	}
	if receipt.Tokens == nil {
		receipt.Tokens = new(int64)
	}
}

// recordReceipt resubmits until the watcher accepts the receipt. A dropped
// connection (watcher restart) must not abandon a finished lease: the same
// receipt is idempotent, and the lease stays heartbeated while we retry.
// A receipt L0 refuses as invalid would be refused again, so a failed receipt with
// the reason ends the run instead of its lease.
func (a *agent) recordReceipt(ctx context.Context, receipt kernel.RunReceipt) error {
	submit := func(receipt kernel.RunReceipt) error {
		err := retryTransient(ctx, func() error {
			_, err := a.client.RecordReceipt(ctx, receipt)
			return err
		})
		if errors.Is(err, kernel.ErrInvalid) {
			fmt.Fprintf(a.stderr(), "receipt of run %s refused: %v\n", receipt.RunID, err)
		}
		return err
	}
	err := submit(receipt)
	if !errors.Is(err, kernel.ErrInvalid) {
		return err
	}
	failed := kernel.RunReceipt{
		RunID: receipt.RunID, LeaseEpoch: receipt.LeaseEpoch, SessionID: receipt.SessionID, WorktreePath: receipt.WorktreePath, ContextTokens: receipt.ContextTokens,
		UsageScope: receipt.UsageScope, TokenParts: receipt.TokenParts, Tokens: receipt.Tokens,
		TokensBeforeFirstWrite: receipt.TokensBeforeFirstWrite, StepUsage: receipt.StepUsage, Cost: receipt.Cost, CostBasis: receipt.CostBasis,
		InstructionSurfaceDigest: receipt.InstructionSurfaceDigest,
	}
	failReceipt(&failed, plugin.ErrorFailure, "L0 refused the receipt: %v", err)
	return submit(failed)
}

func retryTransient(ctx context.Context, call func() error) error {
	for delay := 20 * time.Millisecond; ; delay = min(delay*2, time.Second) {
		err := call()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !transientNetworkError(err) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// transientNetworkError reports whether err is a dropped-connection-style failure
// (e.g. a watcher restart) worth resubmitting, as opposed to a considered rejection.
// Shared by every idempotent kernel RPC retried through retryTransient: receipts,
// shadow/cost submissions (submitRunResult), and the merge fence (clientFence).
func transientNetworkError(err error) bool {
	if err == nil || errors.Is(err, kernel.ErrInvalid) || errors.Is(err, kernel.ErrForbidden) || errors.Is(err, kernel.ErrStaleEpoch) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "watcher is unavailable") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe")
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

// recordAdapterRun registers run.ID in the node's adapter process registry against the
// OS process rt is currently running on, so a crash of this node leaves behind a row a
// restarted node can find and reap (SPEC §9.11). It returns a func that removes the
// row again; call it once the run has ended, success or failure, so a normal run end
// leaves no row behind. Nothing is recorded when the registry is disabled or the
// adapter's process identity cannot be read (e.g. a fake adapter in tests, or any
// adapter on a platform this package cannot introspect): the returned func is then a
// no-op too.
func (a *agent) recordAdapterRun(rt plugin.Runtime, run domain.Run) func() {
	if a.registry == nil {
		return func() {}
	}
	pid, ok := rt.Pgid()
	if !ok {
		return func() {}
	}
	start, ok := processStartTime(pid)
	if !ok {
		return func() {}
	}
	nodePID := os.Getpid()
	nodeStart, _ := processStartTime(nodePID)
	row := registryRow{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, PGID: pid, PID: pid, StartTime: start,
		NodePID: nodePID, NodeStartTime: nodeStart,
	}
	if err := a.registry.record(row); err != nil {
		return func() {}
	}
	return func() { _ = a.registry.forget(run.ID) }
}

// recordActiveRun registers run on the node's active-run list for `teuet node
// runs`/`teuet node attach` (dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ), for as long as
// this node is executing it. Unlike recordAdapterRun/registryRow (crash recovery
// only, gated on reading the adapter's OS process identity), this is recorded for
// every run whenever the registry is enabled. The returned function ends the run
// and removes its row once the directory has been cleaned.
func (a *agent) recordActiveRun(run domain.Run, tempDir, mark string) func() {
	var dossierID domain.ID
	if run.DossierID != nil {
		dossierID = *run.DossierID
	}
	nodePID := os.Getpid()
	nodeStart, _ := processStartTime(nodePID)
	leasedAt := a.now()
	if run.LeasedAt != nil {
		leasedAt = *run.LeasedAt
	}
	row := ActiveRun{
		RunID: run.ID, DossierID: dossierID, Role: string(run.Role), Runtime: run.Runtime, LeasedAt: leasedAt,
		NodePID: nodePID, NodeStartTime: nodeStart, TempDir: filepath.ToSlash(tempDir), Mark: mark,
	}
	_ = a.activeRuns.record(row)
	return func() { a.cleanEndedRun(row) }
}

// runtimeCause is why the runtime did not do what it was asked: what it reported, else err.
func runtimeCause(reported *plugin.RuntimeError, err error) error {
	if reported != nil {
		return errors.New(cmp.Or(reported.Message, string(reported.Class)))
	}
	return err
}

// resumePrompt decides the prompt for a worker run carrying a resume delta: a real resume
// (non-empty sessionID) gets the current space context (when changed), any marked item
// history from brief, and the delta; any fresh start gets the full brief followed by the
// delta (SPEC §4.1, §8.7).
func resumePrompt(brief, delta, sessionID, spaceContext string) string {
	if delta == "" {
		return brief
	}
	if sessionID != "" {
		var parts []string
		if spaceContext != "" {
			parts = append(parts, spaceContext)
		}
		if hist := dispatch.ExtractWorkerHistory(brief); hist != "" {
			parts = append(parts, hist)
		}
		parts = append(parts, delta)
		return strings.Join(parts, "\n")
	}
	return brief + "\n\n" + delta
}

func (a *agent) stopPredecessor(ctx context.Context, priorRunID domain.ID) error {
	a.mu.Lock()
	prior, active := a.activeRuntimes[priorRunID]
	if active {
		prior.stop(errRunEnded)
	}
	a.mu.Unlock()
	if !active {
		return nil
	}
	select {
	case <-prior.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for predecessor cleanup: %w", ctx.Err())
	}
}

func (a *agent) executeRuntimeRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, roots map[domain.ID]string) (receipt kernel.RunReceipt) {
	brief, claims := pull.Brief, pull.PathClaims
	a.mu.Lock()
	rt := a.runtimes[run.Runtime]
	spec := a.specs[run.Runtime]
	a.mu.Unlock()
	if rt == nil {
		return refusedRuntime(run.Runtime, a.cfg.NodeID)
	}
	ctx = workspaceContext(ctx, spec)
	isShadow := run.Kind == domain.KindShadow
	liveReview := run.Role == domain.RunReviewer && !isShadow
	readOnly := run.Role != domain.RunWorker || isShadow
	prompt := brief
	var shadowChecks []domain.Check
	if run.Role == domain.RunCoordinator {
		if pull.SpaceContext != "" {
			prompt = coordinatorPrompt + pull.SpaceContext + "\n" + brief
		} else {
			prompt = coordinatorPrompt + brief
		}
	}
	if isShadow {
		prompt, shadowChecks = parseShadowBrief(brief)
	}

	// The directory of the round before is on its node only: a worker goes on in it as it is, a
	// reviewer gets the same path clean. Without it the session does not go on (SPEC §8.7).
	resumeEligible := run.ResumeRunID != "" && run.ResumeNodeID == a.cfg.NodeID
	resumed := false
	home := run // whose directory a run gets that prepares one
	candidates := append([]domain.ID{run.ResumeRunID}, pull.Transfer.WorktreeRunIDs...)
	if resumeEligible {
		if err := a.stopPredecessor(ctx, run.ResumeRunID); err != nil {
			return environmentFailure("%v", err)
		}
		if liveReview {
			id, dir := a.earlierDir(worktreeOwner(run), candidates, "")
			if err := removeTree(dir); err != nil {
				return environmentFailure("clear the directory of the earlier review: %v", err)
			}
			resumeEligible, resumed, home.ID = false, id != "", cmp.Or(id, run.ID)
		}
	}

	// An operation, or a lease that names no repository to check out, delivers a bundle instead of a commit.
	bundled := pull.Place != "" || len(claims) == 0 && len(pull.RepoIDs) == 0 && len(pull.DeliverySHA256s) == 0
	reviewsCommit := liveReview && !bundled && !pull.DesignReview
	repoID, repoRoot := resolveRepo(roots, claims, pull.RepoIDs)
	var reviews []reviewCheckout
	if reviewsCommit {
		var err error
		if reviews, err = a.reviewCheckouts(ctx, pull, roots); err != nil {
			return environmentFailure("%v", err)
		}
		repoID, repoRoot = reviews[0].repoID, reviews[0].root
	}
	var wt Worktree
	var targetCommit string
	var preparedBase, priorDeliveryOID, replayedOID, outputDir string
	var exposed []domain.Hit // what the reviewer must judge before the files leave for pull.Place
	if run.SelfContained() {
		// Coordinator, auditor, proposer and rule review briefs are self-contained (SPEC §1.4: L2 is
		// "short and hard-capped", auditor "bounded to the triggering dossier and its direct
		// dependencies", proposer "bounded to the signal cluster"). None of them get a repo
		// checkout, so none can explore the repository looking for context the brief omitted.
		dir, err := os.MkdirTemp(merge.TempDir(ctx), "teuet-meta-*")
		if err != nil {
			return environmentFailure("prepare %s workspace: %v", run.Role, err)
		}
		wt.Path = dir
	} else if bundled {
		var dir string
		var err error
		if resumeEligible {
			if _, prevDir := a.earlierDir(worktreeOwner(run), candidates, "workspace"); prevDir != "" {
				wt.Path, resumed = prevDir, true
				outputDir = filepath.Join(prevDir, "output")
				err = os.MkdirAll(outputDir, 0o700)
			}
		}
		if wt.Path == "" {
			dir, err = a.workspace(home)
			if err != nil {
				return environmentFailure("prepare workspace: %v", err)
			}
			wt.Path = dir
			if liveReview {
				if !pull.DesignReview {
					// The review must cite one of the files in front of the reviewer.
					if pull.ChangedPaths, err = a.unpackBundle(ctx, pull.ReviewArtifact, dir); err == nil {
						err = makeReadOnly(dir)
					}
					if err == nil && pull.Place != "" {
						exposed, err = plugin.ExposureHits(dir)
						prompt += exposurePrompt(pull.Place, exposed)
					}
				}
			} else {
				outputDir = filepath.Join(dir, "output")
				if err = os.Mkdir(outputDir, 0o700); err == nil && pull.ReviewArtifact != "" {
					_, err = a.unpackBundle(ctx, pull.ReviewArtifact, outputDir)
				}
			}
		}
		if err != nil {
			return environmentFailure("prepare workspace: %v", err)
		}
	} else if reviewsCommit {
		prepared, bases, err := a.prepareReview(ctx, home, reviews)
		if err != nil {
			return environmentFailure("%v", err)
		}
		wt = prepared
		prompt += bases
	} else if a.worktrees != nil && repoRoot != "" {
		dossierID, baseRef := worktreeOwner(run), pull.BaseRefs[repoID]
		localTargetRef := baseRef
		resumeRef := baseRef
		if !readOnly {
			targetCommit = strings.TrimSpace(pull.FailedTargetCommits[repoID])
		}
		var sharedURL, sharedBranch string
		if raw, ok := pull.SharedTargets[repoID]; ok {
			if url, branch, ok := domain.ParseSharedGit(raw); ok {
				if targetCommit != "" {
					// Fetch directly into the worktree so the user's repository refs stay untouched.
					sharedURL, sharedBranch = url, branch
				} else {
					fetchedOID, trackingRef, err := merge.FetchSharedBranch(ctx, repoRoot, url, branch, baseRef)
					if err != nil {
						return environmentFailure("fetch shared branch: %v", err)
					}
					baseRef, resumeRef = fetchedOID, trackingRef
				}
			}
		}
		if resumeEligible {
			if prepared, ok := a.resumeWorktree(ctx, repoRoot, dossierID, candidates, resumeRef, localTargetRef, targetCommit, sharedURL, sharedBranch); ok {
				wt, resumed = prepared, true
			}
		}
		if !readOnly && pull.ReviewArtifact != "" {
			oid, err := a.readCommit(ctx, pull.ReviewArtifact)
			if err != nil {
				return environmentFailure("read earlier delivery commit: %v", err)
			}
			priorDeliveryOID = oid
		}
		if wt.Path == "" {
			prepared, err := a.worktrees.Prepare(ctx, repoRoot, dossierID, home.ID, readOnly, baseRef)
			if err != nil {
				a.stopServingUnprotected(ctx, repoID, repoRoot, err)
				return environmentFailure("prepare worktree: %v", err)
			}
			if !readOnly && prepared.Branch != "" && !merge.IsFleetBranch(prepared.Branch) {
				return environmentFailure("worker branch %q is not under fleet/*", prepared.Branch)
			}
			wt = prepared
			if !readOnly && wt.Path != "" {
				if h, err := merge.RunGit(ctx, wt.Path, "rev-parse", "HEAD"); err == nil {
					preparedBase = strings.TrimSpace(h)
				}
				if targetCommit != "" {
					absRepo, err := filepath.Abs(repoRoot)
					if err != nil {
						return environmentFailure("resolve repository root: %v", err)
					}
					if err := ensureWorktreeTarget(ctx, absRepo, wt.Path, wt.Branch, resumeRef, localTargetRef, targetCommit, sharedURL, sharedBranch); err != nil {
						return environmentFailure("fetch failed target commit %s: %v", targetCommit, err)
					}
				}
				if priorDeliveryOID != "" && preparedBase != "" {
					replayedOID = a.replayEarlierDelivery(ctx, repoRoot, wt.Path, preparedBase, priorDeliveryOID, pull.CommitBundles)
				}
			}
		}
	} else {
		wt.Path = run.WorktreePath
	}
	rt, release, err := a.acquireAdapter(ctx, run.Runtime, rt, spec)
	if err != nil {
		return environmentFailure("start another %q adapter: %v", run.Runtime, err)
	}
	defer release()
	digest := rt.Handshake().InstructionSurfaceDigest
	defer func() {
		if receipt.InstructionSurfaceDigest == "" {
			receipt.InstructionSurfaceDigest = digest
		}
	}()
	a.mu.Lock()
	if a.activeAdapter == nil {
		a.activeAdapter = make(map[domain.ID]plugin.Runtime)
	}
	a.activeAdapter[run.ID] = rt
	if a.hadProcess == nil {
		a.hadProcess = make(map[domain.ID]bool)
	}
	_, a.hadProcess[run.ID] = rt.Pgid()
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.activeAdapter, run.ID)
		delete(a.hadProcess, run.ID)
		a.mu.Unlock()
	}()
	defer a.recordAdapterRun(rt, run)()
	stream, _ := openRunStream(a.cfg.StateDir, run.ID)
	defer stream.Close()

	tmpDir := merge.TempDir(ctx)
	if hash := pull.ReviewedSHA256s[""]; hash != "" {
		prompt += a.earlierBundle(ctx, hash, tmpDir)
	}
	sandbox := plugin.Sandbox{Worktree: wt.Path, Network: false, ExtraWritable: []string{tmpDir}}
	if (!readOnly || isShadow) && wt.CommonGitDir != "" && !pathWithinDir(wt.CommonGitDir, wt.Path) {
		sandbox.ExtraWritable = append(sandbox.ExtraWritable, wt.CommonGitDir)
	}

	// A worker run must deliver a commit that differs from the worktree base, the item's
	// latest recorded delivery, and any replayed earlier delivery (SPEC §4.5) so a clean
	// exit with no new work is classified as a failure rather than re-delivering an
	// unchanged or already-recorded commit.
	var preHEAD, patchBase string
	if !readOnly && !bundled && wt.Path != "" {
		if h, err := merge.RunGit(ctx, wt.Path, "rev-parse", "HEAD"); err == nil {
			preHEAD = strings.TrimSpace(h)
		}
		patchBase = cmp.Or(preparedBase, preHEAD)
		if resumed {
			// The resumed checkout already contains prior work. Measure the full
			// delivery against the target observed before the worker starts.
			patchBase = ""
			if ref := pull.BaseRefs[repoID]; ref != "" {
				if oid, err := merge.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}"); err == nil {
					patchBase = strings.TrimSpace(oid)
				}
			}
		}
	}

	poolID := cmp.Or(run.PoolID, spec.PoolID)
	env := make(map[string]string)
	for _, entry := range merge.CommandEnv(ctx) {
		key, value, _ := strings.Cut(entry, "=")
		env[key] = value
	}
	maps.Copy(env, a.cpuEnv())
	setDefaultEnv(env, "GIT_TERMINAL_PROMPT", "0")
	a.mu.Lock()
	isolate := a.cfg.IsolateUserConfig
	a.mu.Unlock()
	if isolate {
		// isolate_user_config (SPEC §9.3, §12.2; dossier
		// id-CL3YPEOZX3ADR7KV5NA67HHPIN): carried as an env entry since adapters already
		// read per-run config out of Env, and this keeps the plugin protocol itself
		// unchanged.
		setDefaultEnv(env, "TEUET_ISOLATE_USER_CONFIG", "1")
	}
	setDefaultEnv(env, "TEUET_RUN_ID", string(run.ID))
	setDefaultEnv(env, "TEUET_LEASE_EPOCH", strconv.FormatInt(run.LeaseEpoch, 10))
	setDefaultEnv(env, "TEUET_RUN_ROLE", string(run.Role))
	if run.DossierID != nil {
		setDefaultEnv(env, "TEUET_DOSSIER_ID", string(*run.DossierID))
	}
	if outputDir != "" {
		env["TEUET_OUTPUT_DIR"] = outputDir
	}
	if isShadow {
		setDefaultEnv(env, "TEUET_SHADOW_PROPOSAL_ID", string(*run.ShadowProposalID))
	}

	var model string
	if run.Model != nil {
		model = *run.Model
	}
	var tier domain.ModelTier
	if run.ModelTier != nil {
		tier = domain.ModelTier(*run.ModelTier)
	}

	sessionID := run.SessionID
	if !resumed || run.WorktreePath != "" && wt.Path != run.WorktreePath {
		sessionID = "" // a session belongs to its directory (SPEC §8.7)
	}
	if replayedOID != "" {
		prompt = replayedDeliveryPrompt + prompt
	}
	if outputDir != "" {
		prompt = fmt.Sprintf(outputPrompt, outputDir) + prompt
	}
	// Only a real resume (non-empty sessionID) replaces the full prompt with the delta; any
	// fresh start with a delta gets the full brief followed by the delta (SPEC §8.7).
	delta := run.ResumeBriefDelta
	basePrompt := prompt
	reference := a.stageReference(ctx, pull.Reference, tmpDir)
	note := ""
	switch {
	case !resumed:
	case liveReview && sessionID != "":
		note = continuedReview
	case !liveReview && sessionID == "":
		note = a.transferNote(ctx, wt.Path, patchBase, bundled, run.ResumeRunID, pull.Transfer, "")
	}
	prompt = reference + note + resumePrompt(basePrompt, delta, sessionID, pull.SpaceContext)
	startReq := plugin.StartRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, SessionID: sessionID,
		CWD: wt.Path, Prompt: prompt, Model: model, NamedModel: pull.NamedModel, Tier: tier, Effort: run.Effort, Sandbox: sandbox, Env: env,
	}
	// Only the review of a delivery is judged by the facts of its findings. The review of a design,
	// blind samples, rules and comments end with the disposition their brief asks for.
	judged := liveReview && run.Kind == domain.KindItem && !pull.DesignReview && !run.CommentReview()
	if judged && slices.Contains(rt.Handshake().Capabilities, plugin.CapabilityStructuredOutput) {
		startReq.OutputSchema = reviewOutputSchema
	}

	receipt = kernel.RunReceipt{
		Outcome: domain.RunSucceeded, SessionID: sessionID, WorktreePath: wt.Path,
		UsageScope: rt.Handshake().UsageScope, Shortcuts: map[domain.Shortcut]string{},
	}
	var exitCode int
	var rtErr *plugin.RuntimeError
	var sawWork atomic.Bool // Output, Progress or Usage seen: the session was known
	var outputChunks []string
	var structuredOutput json.RawMessage
	// Usage events carry an invocation's cumulative total; an output-format follow-up
	// (below) is a second invocation, whose totals add to the first one's.
	var baseTokens int64
	var baseCost float64
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	// A run past its wall budget is stopped and stops being heartbeated, so its lease
	// lapses even if the adapter never returns.
	wall := runWall(pull.WallCap)
	var wallExceeded atomic.Bool
	wallTimer := time.AfterFunc(wall, func() {
		wallExceeded.Store(true)
		a.untrackLease(run.ID)
		stopRun()
	})
	defer wallTimer.Stop()
	silentLimit := runSilentLimit
	var silent atomic.Bool
	watchSilence, stopWatching := a.watchRunSilence(runCtx, run, rt, silentLimit, func() {
		silent.Store(true)
		a.untrackLease(run.ID)
		stopRun()
	})
	defer stopWatching()
	// tee bounds a node-local copy of the adapter's event stream — output text,
	// tool-call summaries, and errors — for upload as a log artifact regardless of
	// how the run ends (SPEC §9.1, §11.3).
	tee := &transcriptTee{}
	var retryParts *domain.TokenParts
	var retrySteps *domain.StepUsage
	var retryTurns *int64
	onEvent := func(ev plugin.Event) error {
		a.touchLastEvent(run.ID, run.LeaseEpoch, a.now())
		watchSilence(ev)
		// Approach rides alongside its own Output event (plugin.Event), so it is read
		// independently of the switch below rather than as one more exclusive case.
		if ev.Approach != "" {
			receipt.Approach = boundApproachText(ev.Approach)
		}
		if ev.Output != "" || len(ev.StructuredOutput) > 0 || ev.Progress != "" || ev.Usage != nil {
			sawWork.Store(true)
			a.settleRun(run.ID)
		}
		switch {
		case ev.SessionID != "":
			receipt.SessionID = ev.SessionID
			a.touchSessionID(run.ID, ev.SessionID)
		case ev.Output != "" || len(ev.StructuredOutput) > 0:
			if ev.Output != "" {
				outputChunks = append(outputChunks, ev.Output)
				tee.writeLine(ev.Output)
				stream.writeLine(ev.Output)
			}
			if len(ev.StructuredOutput) > 0 {
				structuredOutput = slices.Clone(ev.StructuredOutput)
				if strings.TrimSpace(string(ev.StructuredOutput)) != strings.TrimSpace(ev.Output) {
					tee.writeLine(string(ev.StructuredOutput))
					stream.writeLine(string(ev.StructuredOutput))
				}
			}
		case ev.Progress != "":
			tee.writeLine(ev.Progress)
			stream.writeLine(ev.Progress)
		case ev.Usage != nil:
			if ev.Usage.BeforeFirstWrite != nil && receipt.TokensBeforeFirstWrite == nil &&
				(retrySteps == nil || retryParts != nil) {
				receipt.TokensBeforeFirstWrite = new(baseTokens + *ev.Usage.BeforeFirstWrite)
			}
			receipt.ContextTokens = ev.Usage.Context
			receipt.StepUsage = ev.Usage.StepUsage
			if retrySteps != nil {
				// A median of all calls cannot be recovered from two medians.
				receipt.MedianStepTokens = nil
				if retrySteps.PeakStepTokens == nil || receipt.PeakStepTokens == nil {
					receipt.PeakStepTokens = nil
				} else {
					receipt.PeakStepTokens = new(max(*retrySteps.PeakStepTokens, *receipt.PeakStepTokens))
				}
				if retrySteps.WaitingTokens == nil || receipt.WaitingTokens == nil {
					receipt.WaitingTokens = nil
				} else {
					receipt.WaitingTokens = new(*retrySteps.WaitingTokens + *receipt.WaitingTokens)
				}
			}
			if ev.Usage.Tokens != nil || ev.Usage.TokenParts != (domain.TokenParts{}) {
				receipt.TokenParts = ev.Usage.TokenParts
				if retryParts != nil {
					receipt.TokenParts = retryParts.Add(receipt.TokenParts)
				} else if retrySteps != nil && (retrySteps.PeakStepTokens != nil || ev.Usage.PeakStepTokens != nil) {
					// Session spend is already cumulative, but measured calls are per invocation.
					if receipt.PeakStepTokens != nil && retryTurns != nil && receipt.Turns != nil {
						receipt.Turns = new(*retryTurns + *receipt.Turns)
					} else {
						receipt.Turns = nil
					}
				}
			}
			if ev.Usage.Tokens != nil {
				receipt.Tokens = new(baseTokens + *ev.Usage.Tokens)
			}
			if ev.Usage.Cost != nil && ev.Usage.Basis != nil {
				receipt.Cost = new(baseCost + *ev.Usage.Cost)
				receipt.CostBasis = new(*ev.Usage.Basis)
			}
		case ev.Exit != nil:
			exitCode = ev.Exit.Code
		case ev.Error != nil:
			rtErr = new(*ev.Error)
			tee.writeLine("error: " + ev.Error.Message)
			stream.writeLine("error: " + ev.Error.Message)
		}
		return nil
	}

	execute := func(req plugin.StartRequest) error {
		if err := runCtx.Err(); err != nil {
			return err
		}
		receipt.ContextTokens = nil
		if req.SessionID != "" {
			return rt.Resume(runCtx, req, onEvent)
		}
		return rt.Start(runCtx, req, onEvent)
	}
	if pull.Place != "" && run.Role == domain.RunWorker {
		if err := a.takeOperation(WithLeaseNonce(ctx, pull.LeaseNonce), run, pull.Place); err != nil {
			return environmentFailure("the runtime was not started: %v", err)
		}
	}
	var execErr error
	if len(exposed) > domain.MaxHits {
		// Too many places to judge one by one: the node itself answers for the reviewer.
		setZeroCost(&receipt)
		execErr = onEvent(plugin.Event{Output: tooManyExposed(pull.Place, exposed)})
	} else {
		execErr = execute(startReq)
	}
	// A resume that ended with an error before any Output, Progress or Usage event means the
	// vendor no longer knows the session: start a new one once, in the same run and
	// worktree. Failing again is an environment failure, not rework (SPEC §8.7). A platform
	// refusal or unknown model is no lost session: it stays the result, before and after the new start (§8.5).
	keepError := func() bool {
		return rtErr != nil && (rtErr.Class == plugin.ErrorRefused || rtErr.Class == plugin.ErrorUnknownModel)
	}
	// noteResume records whether the runtime continued the session, and reports whether it lost it.
	// A run counts once, as failed when any of its sessions was lost.
	noteResume := func(sessionID string, err error) bool {
		if sessionID == "" {
			return false
		}
		lost := (err != nil || rtErr != nil) && !sawWork.Load() && runCtx.Err() == nil && context.Cause(ctx) != errRunEnded
		if lost {
			receipt.Shortcuts[domain.ShortcutResume] = runtimeCause(rtErr, err).Error()
		} else if _, noted := receipt.Shortcuts[domain.ShortcutResume]; !noted {
			receipt.Shortcuts[domain.ShortcutResume] = ""
		}
		return lost
	}
	if noteResume(startReq.SessionID, execErr) && !keepError() {
		fallbackNote := ""
		if resumed && !liveReview {
			fallbackNote = a.transferNote(ctx, wt.Path, patchBase, bundled, run.ResumeRunID, pull.Transfer, "previous session could not be continued")
		}
		startReq.SessionID, startReq.Prompt = "", reference+fallbackNote+resumePrompt(basePrompt, delta, "", "")
		receipt.SessionID, rtErr, exitCode = "", nil, 0
		tee.writeLine("teuet: resume failed; starting a new session")
		stream.writeLine("teuet: resume failed; starting a new session")
		execErr = execute(startReq)
		if !keepError() {
			if rtErr != nil && execErr == nil {
				execErr = fmt.Errorf("new session after failed resume: %s", rtErr.Message)
			}
			if execErr != nil {
				rtErr = nil
			}
		}
	}
	if cause := context.Cause(ctx); cause == errRunEnded || cause == ErrInterrupted {
		if cause == ErrInterrupted {
			tee.writeLine(ErrInterrupted.Error())
			if art, err := a.storeTranscript(tee); err == nil && art != nil {
				receipt.Artifacts = append(receipt.Artifacts, *art)
			}
		}
		receipt.Outcome = domain.RunCancelled
		return receipt
	}

	commitRoot, commitRef := wt.Path, "HEAD"
	if !readOnly && !bundled && a.worktrees != nil && wt.Path != "" {
		changedPaths := a.worktrees.ChangedPaths
		if targetCommit != "" {
			// Once the worker rebases, the tested target is part of the base, not the delivery.
			if _, err := merge.RunGit(ctx, wt.Path, "merge-base", "--is-ancestor", targetCommit, "HEAD"); err == nil {
				patchBase = targetCommit
				changedPaths = func(ctx context.Context, path string) ([]string, error) {
					return changedPathsFrom(ctx, path, targetCommit)
				}
			}
		}
		if paths, err := changedPaths(ctx, wt.Path); err == nil {
			receipt.ChangedPaths = paths
		}
		if manager, ok := a.worktrees.(*gitWorktreeManager); ok && repoRoot != "" {
			if err := manager.publishWorker(ctx, repoRoot, wt); err != nil {
				if execErr == nil {
					execErr = fmt.Errorf("publish worker branch: %w", err)
				}
			} else {
				commitRoot, commitRef = repoRoot, "refs/heads/"+wt.Branch
			}
		}
	}

	settle := func(execErr error) {
		switch {
		case wallExceeded.Load():
			failReceipt(&receipt, plugin.ErrorFailure, "run_wall_exceeded: run exceeded its %s wall budget and was terminated", wall)
		case silent.Load():
			failReceipt(&receipt, plugin.ErrorEnvironment, "%s: no activity for %s; run ended", domain.RunSilentPrefix, silentLimit)
		case rtErr != nil:
			receipt.Outcome = domain.RunFailed
			receipt.ErrorClass = string(rtErr.Class)
			receipt.ErrorMessage = rtErr.Message
			receipt.RetryAt = rtErr.RetryAt
			if rtErr.Class == plugin.ErrorQuota && rtErr.RetryAt != nil {
				a.noteQuotaReset(poolID, *rtErr.RetryAt)
			}
			// SPEC §8.1: a run's own auth failure gets the same non-interactive-login-first
			// treatment as a pool probe's. This run has already failed and is reported as such
			// either way; recovery (or a device-login challenge to L0) only affects the pool's
			// circuit and the next run routed to it, not this receipt.
			if rtErr.Class == plugin.ErrorAuth {
				a.recoverAuthFailure(ctx, rt, env, poolID)
			}
			if rtErr.Class == plugin.ErrorUnknownModel && startReq.Model != "" {
				a.dropUnusableModel(ctx, run.Runtime, modelProfile{model: startReq.Model, effort: startReq.Effort}, rt)
			}
		case execErr != nil:
			failReceipt(&receipt, plugin.ErrorEnvironment, "%s", execErr.Error())
		case exitCode != 0:
			failReceipt(&receipt, plugin.ErrorFailure, "runtime exited with code %d", exitCode)
		}
	}
	settle(execErr)

	output := strings.Join(outputChunks, "\n")
	parseReview := func() *kernel.ReviewDisposition {
		return ParseReview(strings.ReplaceAll(output, wt.Path+"/", ""),
			json.RawMessage(strings.ReplaceAll(string(structuredOutput), wt.Path+"/", "")), pull.DesignReview)
	}
	followUp, firstReview := "", ""
	var firstParsed *kernel.ReviewDisposition
	reviewText := func() string {
		return strings.TrimSpace(firstReview + output + "\n" + string(structuredOutput))
	}
	needsCitation := run.Role == domain.RunReviewer && !pull.DesignReview && !run.CommentReview()
	lacksCitation := func() bool {
		return needsCitation && !reviewCitesChangedFile(strings.ReplaceAll(reviewText(), wt.Path+"/", ""), pull.ChangedPaths, slices.Collect(maps.Values(pull.RepoDirs))...)
	}
	// A review without a disposition states nothing to complete; fields that cannot be read do.
	lacksFacts := func() bool {
		review := parseReview()
		if review == nil {
			return len(structuredOutput) > 0 || followUp == reviewFactsFollowUp
		}
		_, _, ok := domain.JudgeReview(review.Decision, review.Findings)
		return !ok
	}
	if receipt.Outcome == domain.RunSucceeded && !isShadow {
		if errors.Is(checkMetaOutput(run.Role, brief, output), errOutputFormat) {
			followUp = outputFormatFollowUp
		} else if judged && lacksFacts() {
			followUp, firstReview = reviewFactsFollowUp, output+"\n"+string(structuredOutput)+"\n"
		} else if lacksCitation() && !reviewerReportsNoDelivery(reviewText()) {
			if review := parseReview(); review != nil {
				followUp, firstReview, firstParsed = reviewCitationFollowUp, output+"\n"+string(structuredOutput)+"\n", review
			}
		}
	}
	// A meta run whose final message holds no JSON of the expected shape, or a review without the
	// facts of its findings, slipped on format, not judgment: ask once more for that, resuming the
	// run's own session when the adapter reported one (else a fresh start with the same brief),
	// before the run fails.
	// The follow-up stays inside this run and lease, so it adds no attempt and no rework.
	again := func(retry plugin.StartRequest, note string) error {
		retrySteps = new(receipt.StepUsage)
		retryTurns = receipt.Turns
		receipt.StepUsage = domain.StepUsage{}
		if receipt.UsageScope != domain.UsageScopeSession || retry.SessionID == "" {
			retryParts = new(receipt.TokenParts)
			if receipt.Tokens != nil {
				baseTokens = *receipt.Tokens
			}
			if receipt.Cost != nil {
				baseCost = *receipt.Cost
			}
		}
		outputChunks, structuredOutput, exitCode, rtErr = nil, nil, 0, nil
		sawWork.Store(false)
		tee.writeLine(note)
		stream.writeLine(note)
		err := execute(retry)
		noteResume(retry.SessionID, err)
		return err
	}
	if followUp != "" {
		retry := startReq
		retry.SessionID, retry.Prompt = receipt.SessionID, followUp
		if retry.SessionID == "" {
			retry.Prompt = prompt + "\n\n" + followUp
		}
		execErr = again(retry, "teuet: the answer is incomplete; asking once for what is missing")
		if context.Cause(ctx) == errRunEnded {
			receipt.Outcome = domain.RunCancelled
			return receipt
		}
		settle(execErr)
		output = strings.Join(outputChunks, "\n")
	}
	if receipt.ErrorMessage != "" {
		tee.writeLine("error: " + receipt.ErrorMessage)
		stream.writeLine("error: " + receipt.ErrorMessage)
	}
	switch {
	case isShadow:
		a.finishShadowRun(ctx, run, cmp.Or(outputDir, wt.Path), shadowChecks, &receipt)
	case run.Role == domain.RunCoordinator && receipt.Outcome == domain.RunSucceeded:
		a.finishCoordinatorRun(ctx, run, brief, output, &receipt)
	case run.Role == domain.RunAuditor && receipt.Outcome == domain.RunSucceeded:
		a.finishAuditRun(ctx, run, output, &receipt)
	case run.Role == domain.RunProposer && receipt.Outcome == domain.RunSucceeded:
		a.finishProposerRun(ctx, run, output, &receipt)
	case run.Role == domain.RunReviewer && receipt.Outcome == domain.RunSucceeded:
		// An unavailable checkout is an environment retry. Missing citations
		// are a failed review of the supplied delivery.
		text := reviewText()
		switch {
		case reviewerReportsNoDelivery(text):
			failReceipt(&receipt, plugin.ErrorEnvironment, "reviewer reported it could not see the delivery")
		case judged && lacksFacts():
			failReceipt(&receipt, plugin.ErrorEnvironment, domain.ReviewFactsMissing)
		case lacksCitation():
			failReceipt(&receipt, plugin.ErrorFailure, "review cites no file:line location in a file the delivery changed")
		default:
			review := parseReview()
			if review == nil && followUp == reviewCitationFollowUp {
				review = firstParsed
			}
			var found []domain.ReviewFinding
			if judged && review != nil {
				review.Decision, found, _ = domain.JudgeReview(review.Decision, review.Findings)
			}
			if review != nil {
				if left := unnamed(strings.ReplaceAll(text, wt.Path+"/", ""), exposed); review.Decision == domain.DecisionApprove && len(left) > 0 {
					review = nil // a review without a conclusion runs again
					note := "teuet: the approval does not count, it leaves out " + domain.HitList(left)
					tee.writeLine(note)
					stream.writeLine(note)
				}
			}
			if review != nil && (pull.ReviewArtifact != "" || run.Kind == domain.KindRuleReview) {
				review.ArtifactSHA256 = pull.ReviewArtifact
				receipt.Review = review
				if run.CommentReview() {
					readCommentReview(strings.ReplaceAll(output, wt.Path+"/", ""), receipt.Review)
				}
			}
			if receipt.Review != nil && pull.MayRepair && len(reviews) == 1 && receipt.SessionID != "" && domain.SmallEnoughToRepair(found) {
				// The review is complete. Whatever goes wrong from here leaves it as it is, without a repair.
				repair := startReq
				repair.SessionID, repair.OutputSchema = receipt.SessionID, nil
				repair.Prompt = fmt.Sprintf(repairPrompt, domain.RepairMaxLines, domain.BlockingText(found)) + "\n" + dispatch.ExtractLaterWords(brief)
				err := again(repair, "teuet: asking the reviewer to repair what blocks")
				if cause := context.Cause(ctx); cause == errRunEnded || cause == ErrInterrupted {
					receipt.Outcome = domain.RunCancelled
					return receipt
				}
				if err = runtimeCause(rtErr, err); err == nil && exitCode != 0 {
					err = fmt.Errorf("runtime exited with code %d", exitCode)
				}
				if err == nil {
					err = a.takeRepair(ctx, run, wt.Path, reviews[0], &receipt)
				}
				receipt.Shortcuts[domain.ShortcutRepair] = ""
				if err != nil {
					receipt.Shortcuts[domain.ShortcutRepair] = err.Error()
					tee.writeLine("teuet: no repair: " + err.Error())
				}
			}
		}
	case !readOnly && receipt.Outcome == domain.RunSucceeded && run.DossierID != nil && wt.Path != "" &&
		(a.cfg.CASRoot != "" || a.cfg.CASPresigner != nil):
		if pull.DesignRun {
			if bundled {
				if !dirEmpty(outputDir) {
					failReceipt(&receipt, plugin.ErrorFailure, "worker touched the repository during a design run")
				} else if designText, ok := designRequest(output); ok {
					a.attachDesignArtifact(designText, &receipt)
				} else {
					failReceipt(&receipt, plugin.ErrorFailure, "design run did not end with %s", dispatch.DesignReviewRequestLine)
				}
				break
			}
			tip, err := merge.RunGit(ctx, commitRoot, "rev-parse", "--verify", commitRef+"^{commit}")
			tip = strings.TrimSpace(tip)
			if err == nil && noNewCommit(tip, cmp.Or(patchBase, preHEAD), priorDeliveryOID, replayedOID) {
				err = errNoNewCommit
			}
			status, serr := merge.RunGit(ctx, wt.Path, "status", "--porcelain")
			if !errors.Is(err, errNoNewCommit) || serr != nil || strings.TrimSpace(status) != "" {
				failReceipt(&receipt, plugin.ErrorFailure, "worker touched the repository during a design run")
			} else if designText, ok := designRequest(output); ok {
				a.attachDesignArtifact(designText, &receipt)
			} else {
				failReceipt(&receipt, plugin.ErrorFailure, "design run did not end with %s", dispatch.DesignReviewRequestLine)
			}
			break
		}
		if bundled {
			if designText, ok := designRequest(output); ok && dirEmpty(outputDir) {
				a.attachDesignArtifact(designText, &receipt)
				break
			}
			previous := pull.ReviewArtifact
			if pull.CanRedeliver {
				previous = ""
			}
			a.deliverBundle(outputDir, previous, output, &receipt)
			break
		}
		tip, err := merge.RunGit(ctx, commitRoot, "rev-parse", "--verify", commitRef+"^{commit}")
		tip = strings.TrimSpace(tip)
		if err == nil && noNewCommit(tip, cmp.Or(patchBase, preHEAD), priorDeliveryOID, replayedOID) {
			err = errNoNewCommit
		}
		if errors.Is(err, errNoNewCommit) {
			if designText, ok := designRequest(output); ok {
				status, serr := merge.RunGit(ctx, wt.Path, "status", "--porcelain")
				if serr != nil || strings.TrimSpace(status) != "" {
					failReceipt(&receipt, plugin.ErrorFailure, "worker touched the repository during a design run")
				} else {
					a.attachDesignArtifact(designText, &receipt)
				}
				break
			}
		}
		unchanged := false
		if errors.Is(err, errNoNewCommit) && pull.CanRedeliver && (tip == priorDeliveryOID || tip == replayedOID) {
			status, statusErr := merge.RunGit(ctx, wt.Path, "status", "--porcelain")
			if statusErr == nil && strings.TrimSpace(status) == "" {
				tip, err, unchanged = priorDeliveryOID, nil, true
			}
		}
		var art domain.Artifact
		if err == nil {
			art, err = a.putCommit(tip)
		}
		switch {
		case errors.Is(err, errNoNewCommit):
			failReceipt(&receipt, plugin.ErrorFailure, "%s", withAnswer(domain.NoCommitMessage, output))
		case err != nil:
			failReceipt(&receipt, plugin.ErrorEnvironment, "record worker HEAD: %v", err)
		default:
			receipt.Artifacts = []domain.Artifact{art}
			receipt.DeliverySHA256 = &art.SHA256
			if unchanged {
				receipt.ChangedPaths = nil
				break
			}
			if len(pull.RepoIDs) > 1 {
				if bundleArt, err := a.putCommitBundle(ctx, commitRoot, patchBase, commitRef); err == nil {
					receipt.Artifacts = append(receipt.Artifacts, bundleArt)
				}
			}
			receipt.PatchIdentity = merge.PatchIdentity(ctx, commitRoot, patchBase, tip)
			a.describeChange(ctx, commitRoot, tip, patchBase, &receipt)
		}
	}
	if !readOnly && !bundled && !pull.DesignRun && receipt.Outcome == domain.RunFailed && receipt.ErrorClass == string(plugin.ErrorFailure) &&
		(a.cfg.CASRoot != "" || a.cfg.CASPresigner != nil) {
		// The worker stopped, but it may have left a commit: L0 has it checked (SPEC §4.5).
		tip, err := merge.RunGit(ctx, commitRoot, "rev-parse", "--verify", commitRef+"^{commit}")
		tip = strings.TrimSpace(tip)
		if base := cmp.Or(patchBase, preHEAD); err == nil && !noNewCommit(tip, base, priorDeliveryOID, replayedOID) {
			if art, err := a.putCommit(tip); err == nil {
				receipt.Artifacts = []domain.Artifact{art}
				if bundleArt, err := a.putCommitBundle(ctx, commitRoot, base, commitRef); err == nil {
					receipt.Artifacts = append(receipt.Artifacts, bundleArt)
				}
				a.describeChange(ctx, commitRoot, tip, base, &receipt)
			}
		}
		if output != "" && !strings.HasPrefix(receipt.ErrorMessage, domain.NoCommitMessage) {
			receipt.ErrorMessage = withAnswer(receipt.ErrorMessage, output)
		}
	}
	if art, err := a.storeTranscript(tee); err == nil && art != nil {
		receipt.Artifacts = append(receipt.Artifacts, *art)
	} else if err != nil && run.Role == domain.RunReviewer && receipt.Outcome == domain.RunSucceeded && receipt.Review != nil {
		receipt.Review, receipt.DeliverySHA256, receipt.PatchIdentity = nil, nil, ""
		failReceipt(&receipt, plugin.ErrorEnvironment, "stage review transcript: %v", err)
	}
	return receipt
}

// describeChange adds the patch and file stats of a worker's commit to its receipt.
func (a *agent) describeChange(ctx context.Context, root, tip, base string, receipt *kernel.RunReceipt) {
	patch, stats, withheld, err := a.collectWorkerChange(ctx, root, tip, base)
	receipt.FileStats = stats
	if err != nil {
		return
	}
	if patch != nil {
		receipt.Artifacts = append(receipt.Artifacts, *patch)
	}
	receipt.PatchWithheld = withheld
}

const replayedDeliveryPrompt = "The worktree already contains the earlier delivery on top of main; any instruction to cherry-pick it is already done, and leave one commit.\n\n"

// replayEarlierDelivery replays the item's unmerged delivery commit onto the prepared base
// when its Git object exists on this node (or can be applied from a scanned CAS patch) and
// replays cleanly. Missing commits or conflicts leave the fresh worktree at its prepared base (SPEC §8.7).
func (a *agent) replayEarlierDelivery(ctx context.Context, repoRoot, wtPath, baseOID, commitOID string, bundles []domain.Hash) string {
	if commitOID == "" || repoRoot == "" || wtPath == "" || baseOID == "" {
		return ""
	}
	if _, err := merge.RunGit(ctx, repoRoot, "cat-file", "-e", commitOID+"^{commit}"); err != nil {
		return a.applyCommitFromBundles(ctx, wtPath, baseOID, commitOID, bundles)
	}
	replayedOID, err := replay(ctx, repoRoot, baseOID, commitOID)
	if err != nil || replayedOID == "" || replayedOID == baseOID {
		return ""
	}
	if _, err := merge.RunGit(ctx, wtPath, "fetch", "--no-tags", "--no-write-fetch-head",
		"--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack", "--", repoRoot, replayedOID); err != nil {
		return ""
	}
	if _, err := merge.RunGit(ctx, wtPath, "reset", "--hard", replayedOID); err != nil {
		return ""
	}
	return replayedOID
}

func (a *agent) putCommitBundle(ctx context.Context, root, base, ref string) (domain.Artifact, error) {
	tip, err := merge.RunGit(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return domain.Artifact{}, err
	}
	tip = strings.TrimSpace(tip)
	args := []string{"format-patch", "--stdout", "--binary"}
	if base != "" {
		args = append(args, base+".."+tip)
	} else {
		args = append(args, "-1", tip)
	}
	patchOut, err := merge.RunGit(ctx, root, args...)
	if err != nil {
		return domain.Artifact{}, err
	}
	if strings.TrimSpace(patchOut) == "" {
		return domain.Artifact{}, errors.New("empty commit patch")
	}
	scan := a.scanContent
	if scan == nil {
		scan = cas.ScanContent
	}
	sanitized, status := scan(domain.ArtifactPatch, []byte(patchOut))
	if status == domain.ScanBlocked {
		return domain.Artifact{}, errors.New(domain.PatchWithheldSecretScan)
	}
	framed, digest := cas.Envelope(domain.ArtifactOther, 1, sanitized)
	return a.putArtifact(domain.ArtifactOther, framed, digest, "evidence", status)
}

func (a *agent) applyCommitFromBundles(ctx context.Context, wtPath, baseOID, commitOID string, bundles []domain.Hash) string {
	prefix := []byte("other\x001\x00")
	marker := []byte("From " + commitOID + " ")
	for _, hash := range bundles {
		content, err := a.store.get(ctx, a.cfg.CASRoot, a.client, hash)
		if err != nil {
			continue
		}
		raw, ok := bytes.CutPrefix(content, prefix)
		if !ok || !bytes.Contains(raw, marker) {
			continue
		}
		tmp, err := os.CreateTemp(merge.TempDir(ctx), "teuet-patch-*.mbox")
		if err != nil {
			continue
		}
		tmpPath := tmp.Name()
		_, writeErr := tmp.Write(raw)
		closeErr := tmp.Close()
		if writeErr == nil && closeErr == nil {
			_, amErr := merge.RunGit(ctx, wtPath, "-c", "core.hooksPath="+os.DevNull,
				"-c", "user.name=teuet", "-c", "user.email=teuet@example.invalid",
				"-c", "commit.gpgsign=false", "am", "--3way", tmpPath)
			if amErr == nil {
				if head, err := merge.RunGit(ctx, wtPath, "rev-parse", "--verify", "HEAD"); err == nil {
					if head = strings.TrimSpace(head); head != "" && head != baseOID {
						return head
					}
				}
				return ""
			}
			_, _ = merge.RunGit(ctx, wtPath, "am", "--abort")
			_, _ = merge.RunGit(ctx, wtPath, "reset", "--hard", baseOID)
		}
	}
	return ""
}

func noNewCommit(tip, base, priorDelivery, replayed string) bool {
	return tip != "" && (tip == base || tip == priorDelivery || tip == replayed)
}

// errNoNewCommit marks a worker run that exited cleanly without advancing HEAD: SPEC §4.5
// requires a deliverable, so this must not be reported as a successful delivery.
var errNoNewCommit = errors.New("worker run made no new commit")

// withAnswer appends the end of the worker's answer, which often says why it stopped.
func withAnswer(message, output string) string {
	tail := tailUTF8(strings.TrimSpace(output), domain.MaxErrorDetailBytes)
	if tail == "" {
		return message
	}
	return message + ": " + tail
}

func tailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// maxPatchBytes caps the delivery diff uploaded to CAS so oversized generated files
// cannot inflate storage or viewer payloads.
const maxPatchBytes = 256 << 10

// docDiffContextLines is the unified-diff context width for markdown doc paths (SPEC detail
// polish, owner decision): wider than code's default so "Read the design" shows more of the
// document around each change, while code hunks keep git's normal 3-line context.
const docDiffContextLines = 10

func (a *agent) collectWorkerChange(ctx context.Context, root, tip, base string) (*domain.Artifact, []domain.FileStat, string, error) {
	if (a.cfg.CASRoot == "" && a.cfg.CASPresigner == nil) || base == "" {
		return nil, nil, "", nil
	}
	rangeSpec := base + ".." + tip
	numstatOut, err := merge.RunGit(ctx, root, "diff", "--numstat", "-z", "--no-renames", rangeSpec, "--")
	if err != nil {
		return nil, nil, "", err
	}
	stats := domain.ParseGitNumstat(numstatOut)
	diffOut, err := diffWithWideDocContext(ctx, root, rangeSpec, stats)
	if err != nil {
		return nil, stats, "", err
	}
	if diffOut == "" {
		return nil, stats, "", nil
	}
	if testsByFile := domain.ExtractDiffTests([]byte(diffOut)); len(testsByFile) > 0 {
		for i := range stats {
			if names := testsByFile[stats[i].Path]; len(names) > 0 {
				stats[i].Tests = names
			}
		}
	}
	scan := a.scanContent
	if scan == nil {
		scan = cas.ScanContent
	}
	sanitized, status := scan(domain.ArtifactPatch, capPatchBytes([]byte(diffOut), maxPatchBytes))
	if status == domain.ScanBlocked {
		return nil, stats, domain.PatchWithheldSecretScan, nil
	}
	framed, digest := cas.Envelope(domain.ArtifactPatch, 1, sanitized)
	art, err := a.putArtifact(domain.ArtifactPatch, framed, digest, "evidence", status)
	if err != nil {
		return nil, stats, "", err
	}
	return &art, stats, "", nil
}

// diffWithWideDocContext renders rangeSpec's unified diff, widening the context lines around
// markdown doc paths (domain.IsDocFile) to docDiffContextLines while leaving every other path at
// git's normal context, by splitting into two diff calls over disjoint pathspecs and
// concatenating their output (SPEC detail polish, owner decision). With no doc paths changed,
// this is exactly the one call collectWorkerChange made before.
func diffWithWideDocContext(ctx context.Context, root, rangeSpec string, stats []domain.FileStat) (string, error) {
	var docPaths []string
	for _, st := range stats {
		if domain.IsDocFile(st.Path) {
			docPaths = append(docPaths, st.Path)
		}
	}
	if len(docPaths) == 0 {
		return merge.RunGit(ctx, root, "diff", "--no-color", "--no-ext-diff", rangeSpec, "--")
	}

	codeArgs := []string{"diff", "--no-color", "--no-ext-diff", rangeSpec, "--", "."}
	for _, p := range docPaths {
		codeArgs = append(codeArgs, ":(exclude)"+p)
	}
	codeDiff, err := merge.RunGit(ctx, root, codeArgs...)
	if err != nil {
		return "", err
	}

	docArgs := append([]string{"diff", "--no-color", "--no-ext-diff", fmt.Sprintf("-U%d", docDiffContextLines), rangeSpec, "--"}, docPaths...)
	docDiff, err := merge.RunGit(ctx, root, docArgs...)
	if err != nil {
		return "", err
	}

	switch {
	case codeDiff == "":
		return docDiff, nil
	case docDiff == "":
		return codeDiff, nil
	default:
		return codeDiff + docDiff, nil
	}
}

func capPatchBytes(data []byte, limit int) []byte {
	if limit <= 0 || len(data) <= limit {
		return data
	}
	const marker = "\n... [diff truncated]\n"
	if limit <= len(marker) {
		return data[:limit]
	}
	cut := limit - len(marker)
	for cut > 0 && !utf8.Valid(data[:cut]) {
		cut--
	}
	out := make([]byte, 0, cut+len(marker))
	out = append(out, data[:cut]...)
	out = append(out, marker...)
	return out
}

func stageCASBytes(casRoot string, digest domain.Hash, data []byte) error {
	if err := os.MkdirAll(casRoot, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(casRoot, string(digest))
	tmp, err := os.CreateTemp(casRoot, ".patch-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer cas.RetrySharing(func() error { return os.Remove(tmpName) })
	err = errors.Join(tmp.Chmod(0o600), cas.RestrictAccess(tmpName))
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return cas.RetrySharing(func() error { return os.Rename(tmpName, dst) })
}

// verifyBriefPayload is the structured JSON brief accepted by RunVerifier leases.
type verifyBriefPayload struct {
	DeliverySHA256    domain.Hash               `json:"delivery_sha256"`
	CommitSHA256      domain.Hash               `json:"commit_sha256,omitempty"`
	BundleSHA256      domain.Hash               `json:"bundle_sha256,omitempty"`
	RepoID            domain.ID                 `json:"repo_id,omitempty"`
	Worktree          string                    `json:"worktree,omitempty"`
	Check             *domain.Check             `json:"check,omitempty"`
	Checks            []domain.Check            `json:"checks,omitempty"`
	Published         map[domain.ID]string      `json:"published,omitempty"`
	Deliveries        map[domain.ID]domain.Hash `json:"deliveries,omitempty"`
	BaseRef           string                    `json:"base_ref,omitempty"`
	BatchGreenCommit  string                    `json:"batch_green_commit,omitempty"`
	BatchMergeCommits []string                  `json:"batch_merge_commits,omitempty"`
	ScopedBase        string                    `json:"scoped_base,omitempty"`
	// BaseRefs names the protected branch of each repository in Deliveries.
	BaseRefs map[domain.ID]string `json:"base_refs,omitempty"`
	Landed   map[domain.ID]string `json:"landed,omitempty"`
	// MainHead runs the checks on the head of BaseRef, or main, instead of the merged commit (SPEC §4.5).
	MainHead bool `json:"main_head,omitempty"`
	// Replay runs the checks on the delivery replayed on the head of BaseRef (SPEC §4.11).
	Replay       bool `json:"replay,omitempty"`
	VerifyReplay bool `json:"verify_replay,omitempty"`

	PreviousPasses map[domain.ID]map[domain.ID]domain.ReplayBasis `json:"previous_passes,omitempty"`
}

func (a *agent) verifyDelivery(ctx context.Context, run domain.Run, brief string, claims []domain.PathClaim, sharedTargets map[domain.ID]string) kernel.RunReceipt {
	if a.verifier == nil {
		return environmentFailure("verifier plugin is not configured")
	}
	roots := a.repoRoots()
	// The batch run (SPEC §4.11) is the one dossierless verifier run: the full suite on the
	// head of the branch its brief names. Every other verifier run must name its dossier.
	batchSuite := run.Kind == domain.KindBatchSuite
	if run.DossierID == nil && !batchSuite {
		return environmentFailure("verifier run lacks dossier id")
	}
	var dossierID domain.ID
	if run.DossierID != nil {
		dossierID = *run.DossierID
	}
	var payload verifyBriefPayload
	if err := json.Unmarshal([]byte(brief), &payload); err != nil {
		return environmentFailure("decode verifier brief: %v", err)
	}
	checks := payload.Checks
	// The singular Check may repeat an entry of Checks; each check runs once.
	if payload.Check != nil && !slices.ContainsFunc(checks, func(c domain.Check) bool { return c.ID == payload.Check.ID }) {
		checks = append([]domain.Check{*payload.Check}, checks...)
	}
	if len(checks) == 0 && !payload.VerifyReplay && len(payload.Deliveries) < 2 && len(payload.Published) == 0 {
		return environmentFailure("verifier brief contains no acceptance checks")
	}
	// Keep probe order within each kind and run mutation after required probes.
	checks = slices.Clone(checks)
	slices.SortStableFunc(checks, func(a, b domain.Check) int {
		if a.Kind == domain.CheckMutation && b.Kind != domain.CheckMutation {
			return 1
		}
		if b.Kind == domain.CheckMutation && a.Kind != domain.CheckMutation {
			return -1
		}
		return 0
	})

	ctx = merge.WithoutAutoMaintenance(ctx)
	var baseOID, protectedTipOID, testedCommit, targetCommit, testedTree, checkedOut, unavailable string
	var probeMerge *domain.ProbeMerge
	replayBasis := map[domain.ID]domain.ReplayBasis{}
	join := func(id domain.ID, dir, tip, oid string) (string, *kernel.RunReceipt) {
		replayed, err := replayedDelivery(ctx, dir, tip, oid)
		if errors.Is(err, merge.ErrApplyFailed) {
			conflict := &merge.TextConflict{}
			errors.As(err, &conflict)
			return "", &kernel.RunReceipt{Outcome: domain.RunSucceeded, ReplayConflict: &kernel.ReplayConflict{
				RepoID: id, DeliverySHA256: payload.DeliverySHA256, BaseOID: tip, Paths: conflict.Paths,
			}}
		}
		if err != nil {
			failure := environmentFailure("replay verifier delivery in %s: %v", id, err)
			return "", &failure
		}
		tree, err := gitTree(ctx, dir, replayed)
		if err != nil {
			failure := environmentFailure("resolve verifier tree in %s: %v", id, err)
			return "", &failure
		}
		replayBasis[id] = domain.ReplayBasis{Tree: tree, Base: tip}
		return replayed, nil
	}
	baseTips := map[domain.ID]string{} // the protected branch of each repository of an unmerged delivery over several
	worktreePath := cmp.Or(payload.Worktree, run.WorktreePath)
	ownedCheckout := true
	commits := payload.Published
	if len(commits) == 0 && len(payload.Deliveries) > 1 {
		commits = map[domain.ID]string{}
		for id, hash := range payload.Deliveries {
			oid, err := a.readCommit(ctx, hash)
			if err != nil {
				return environmentFailure("read delivery commit for repository %q: %v", id, err)
			}
			commits[id] = oid
		}
	}
	root, err := os.MkdirTemp(merge.TempDir(ctx), "checkout-")
	if err != nil {
		return environmentFailure("prepare verifier workspace: %v", err)
	}
	if merge.TempDir(ctx) == "" {
		defer os.RemoveAll(root)
	}
	if batchSuite {
		var err error
		if worktreePath, testedCommit, _, err = a.checkoutVerifyBranch(ctx, payload, "", claims, roots, sharedTargets, root); err != nil {
			return environmentFailure("check out the branch for the batch suite: %v", err)
		}
	} else if payload.BundleSHA256 != "" {
		if payload.BundleSHA256 != payload.DeliverySHA256 {
			return environmentFailure("verifier bundle differs from its delivery")
		}
		if _, err := a.unpackBundle(ctx, payload.BundleSHA256, root); err != nil {
			return environmentFailure("unpack verifier bundle: %v", err)
		}
		worktreePath = root
	} else if payload.MainHead && len(commits) == 1 {
		merged := commits[payload.RepoID]
		if !domain.ValidOID(merged) {
			unavailable = "the merged commit is unknown"
		} else {
			path, oid, head, err := a.checkoutVerifyBranch(ctx, payload, merged, claims, roots, sharedTargets, root)
			if errors.Is(err, merge.ErrEnvironment) {
				return environmentFailure("%v", err)
			}
			if err != nil {
				unavailable = err.Error()
			} else {
				worktreePath, testedCommit = path, oid
				probeMerge = &domain.ProbeMerge{Commit: merged, BranchHead: head}
			}
		}
	} else if len(commits) > 1 {
		for _, id := range slices.Sorted(maps.Keys(commits)) {
			if !domain.ValidOID(commits[id]) || roots[id] == "" {
				return environmentFailure("verifier lacks the published commit for repository %q", id)
			}
			published := payload.Published[id]
			if payload.Replay {
				published = payload.Landed[id]
			}
			tip, err := fetchSharedForVerify(ctx, id, roots[id], sharedTargets, "", published)
			if err != nil {
				if errors.Is(err, merge.ErrEnvironment) {
					return environmentFailure("fetch shared branch for repository %q: %v", id, err)
				}
				unavailable = err.Error()
				break
			}
			base := cmp.Or(tip, payload.BaseRefs[id])
			if payload.Replay {
				base, err = resolveLocalRef(ctx, roots[id], cmp.Or(published, base))
				if err != nil {
					return environmentFailure("resolve verifier base for repository %q: %v", id, err)
				}
			}
			dir := filepath.Join(root, domain.FleetPathSegment(string(id)))
			oid := cmp.Or(published, commits[id])
			if err := checkoutPublished(ctx, roots[id], dir, oid); err != nil {
				return environmentFailure("check out repository %q: %v", id, err)
			}
			if len(payload.Published) == 0 {
				baseTips[id] = base
			}
			if payload.Replay {
				replayed, failure := join(id, dir, base, oid)
				if failure != nil {
					return *failure
				}
				if _, err := merge.RunGit(ctx, dir, "checkout", "--detach", replayed, "--"); err != nil {
					return environmentFailure("checkout replayed repository %q: %v", id, err)
				}
				commits[id] = replayed
			}
		}
		if unavailable == "" {
			worktreePath = root
			for _, id := range slices.Sorted(maps.Keys(commits)) {
				checkedOut += fmt.Sprintf("%s in %s ", commits[id], id)
			}
		}
	} else if payload.CommitSHA256 != "" {
		repoRoot := roots[payload.RepoID]
		if a.worktrees == nil || repoRoot == "" || payload.CommitSHA256 != payload.DeliverySHA256 {
			return environmentFailure("verifier lacks a workspace for its commit artifact")
		}
		oid, err := a.readCommit(ctx, payload.CommitSHA256)
		if err != nil {
			return environmentFailure("read verifier commit artifact: %v", err)
		}
		publishedOID := payload.Published[payload.RepoID]
		oid = cmp.Or(publishedOID, oid)
		verifyBaseRef := payload.BaseRef
		fetchedTip, err := fetchSharedForVerify(ctx, payload.RepoID, repoRoot, sharedTargets, verifyBaseRef, publishedOID)
		if err != nil {
			if errors.Is(err, merge.ErrEnvironment) {
				return environmentFailure("fetch shared branch: %v", err)
			}
			unavailable = err.Error()
		} else {
			if fetchedTip != "" && verifyBaseRef != "" {
				verifyBaseRef = fetchedTip
			}
			wt, err := a.worktrees.Prepare(ctx, repoRoot, *run.DossierID, run.ID, true, verifyBaseRef)
			if err != nil {
				a.stopServingUnprotected(ctx, payload.RepoID, repoRoot, err)
				return environmentFailure("prepare verifier worktree: %v", err)
			}
			defer a.releaseVerifierWorktree(ctx, wt.Path)
			worktreePath = wt.Path
			if payload.BaseRef != "" {
				base, err := merge.RunGit(ctx, worktreePath, "rev-parse", "--verify", "HEAD^{commit}")
				if err != nil {
					return environmentFailure("resolve verifier base: %v", err)
				}
				baseOID = strings.TrimSpace(base)
				if len(payload.Published) == 0 {
					if payload.Replay {
						protectedTipOID = baseOID
					} else if fetchedTip != "" {
						protectedTipOID = fetchedTip
					} else {
						protectedRef := "refs/heads/main"
						if !domain.ValidOID(payload.BaseRef) {
							protectedRef = payload.BaseRef
						}
						tip, err := merge.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", protectedRef+"^{commit}")
						if err != nil {
							return environmentFailure("resolve protected branch tip: %v", err)
						}
						protectedTipOID = strings.TrimSpace(tip)
					}
				}
			}
			if payload.Replay {
				if protectedTipOID == "" {
					return environmentFailure("verifier lacks a protected branch tip")
				}
				replayed, failure := join(payload.RepoID, worktreePath, protectedTipOID, oid)
				if failure != nil {
					return *failure
				}
				oid, testedCommit, targetCommit = replayed, replayed, protectedTipOID
				testedTree = replayBasis[payload.RepoID].Tree
			}
			if _, err := merge.RunGit(ctx, worktreePath, "checkout", "--detach", oid, "--"); err != nil {
				return environmentFailure("checkout verifier delivery: %v", err)
			}
			checkedOut = oid
		}
	} else if worktreePath == "" && a.worktrees != nil {
		if repoID, repoRoot := resolveRepo(roots, claims, []domain.ID{payload.RepoID}); repoRoot != "" {
			baseRef, err := fetchSharedForVerify(ctx, repoID, repoRoot, sharedTargets, "refs/heads/main", "")
			if err != nil {
				return environmentFailure("fetch shared branch: %v", err)
			}
			wt, err := a.worktrees.Prepare(ctx, repoRoot, *run.DossierID, run.ID, true, baseRef)
			if err != nil {
				a.stopServingUnprotected(ctx, repoID, repoRoot, err)
				return environmentFailure("prepare verifier worktree: %v", err)
			}
			defer a.releaseVerifierWorktree(ctx, wt.Path)
			worktreePath = wt.Path
		}
	} else {
		ownedCheckout = false
	}

	// Scoped verify (SPEC §4.11, requirement 1): add go test over the packages the
	// delivery touched and their reverse dependencies, on top of the dossier's own
	// required probes, instead of relying on every dossier's acceptance list to name
	// a whole-suite command. Before the merge, the scoped check uses the merge base
	// of the protected branch tip and HEAD (while fail_on_base checks keep baseOID,
	// including the recorded base on fix-forward). After the merge, it keeps
	// baseOID. A worktree with no Go module, no base, or no merge base runs only
	// the checks above, same as before.
	scopedBaseOID := cmp.Or(payload.ScopedBase, baseOID)
	if len(payload.Published) == 0 {
		var err error
		scopedBaseOID, err = scopedVerifyBase(ctx, worktreePath, protectedTipOID, "HEAD")
		if err != nil {
			return environmentFailure("resolve scoped verify base: %v", err)
		}
	}
	declaredScope := slices.ContainsFunc(checks, func(c domain.Check) bool { return c.ID == domain.ScopedCheckID })
	if scoped, err := ScopedVerifyCheck(ctx, worktreePath, scopedBaseOID); err != nil {
		return environmentFailure("compute scoped verify packages: %v", err)
	} else if declaredScope {
		for i, check := range checks {
			if check.ID == domain.ScopedCheckID && scoped != nil {
				resolved := *scoped
				resolved.Reads, resolved.Final = check.Reads, check.Final
				checks[i] = resolved
			}
		}
	} else if scoped != nil || payload.VerifyReplay {
		if scoped == nil {
			scoped = &domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: domain.ScopedCheckSpec}
		}
		index := slices.IndexFunc(checks, func(c domain.Check) bool { return c.Kind == domain.CheckMutation })
		if index < 0 {
			index = len(checks)
		}
		checks = slices.Insert(checks, index, *scoped)
	}

	seenArtifacts := make(map[domain.Hash]bool)
	var artifacts []domain.Artifact
	probes := make([]kernel.ProbeEvidence, 0, len(checks))
	probesPassed := true
	var brokenOnBase []string
	addEvidence := func(res plugin.VerifyResult) domain.Hash {
		for _, art := range res.Evidence {
			if !seenArtifacts[art.SHA256] {
				seenArtifacts[art.SHA256] = true
				artifacts = append(artifacts, art)
			}
		}
		if len(res.Evidence) > 0 {
			return res.Evidence[0].SHA256
		}
		return ""
	}
	var probesToRun, deferredScoped, mutations []plugin.VerifyRequest
	hasUndeclaredScoped := !declaredScope && payload.BundleSHA256 == "" && worktreePath != "" &&
		slices.ContainsFunc(checks, func(c domain.Check) bool {
			return c.ID == domain.ScopedCheckID && strings.HasPrefix(c.Spec, "go test ")
		})
	hasPlainGoProbe := false
	var coveredPackages map[string]domain.ID
	recordCovered := func(check domain.Check) {
		if !hasUndeclaredScoped {
			return
		}
		for _, pkg := range coveredGoPackages(ctx, worktreePath, check) {
			if coveredPackages == nil {
				coveredPackages = make(map[string]domain.ID)
			}
			if _, exists := coveredPackages[pkg]; !exists {
				coveredPackages[pkg] = check.ID
			}
		}
	}
	for _, check := range checks {
		previous := payload.PreviousPasses[check.ID]
		if len(previous) > 0 && maps.EqualFunc(previous, replayBasis, func(old, current domain.ReplayBasis) bool {
			return old.Tree == current.Tree && (!check.FailOnBase || old.Base == current.Base)
		}) {
			recordCovered(check)
			continue
		}
		if declaredScope && check.ID == domain.ScopedCheckID && check.Spec == domain.ScopedCheckSpec &&
			(worktreePath == "" || !domain.ValidOID(scopedBaseOID)) {
			return environmentFailure("cannot identify the delivery base for scoped Go tests")
		}
		checkBaseOID := baseOID
		if check.ID == domain.ScopedCheckID {
			checkBaseOID = scopedBaseOID
		}
		req := plugin.VerifyRequest{
			RunID:          run.ID,
			LeaseEpoch:     run.LeaseEpoch,
			DossierID:      dossierID,
			IntentRev:      run.IntentRev,
			DeliverySHA256: payload.DeliverySHA256,
			Check:          check,
			ReuseScoped:    declaredScope,
			Fresh:          payload.Replay || batchSuite,
			Worktree:       worktreePath,
			Bundle:         payload.BundleSHA256 != "",
			BaseOID:        checkBaseOID,
			Commit:         strings.TrimSpace(cmp.Or(testedCommit, checkedOut)),
			Unavailable:    unavailable,
			OnOutput: func() {
				a.touchLastEvent(run.ID, run.LeaseEpoch, a.now())
			},
		}
		if check.Kind == domain.CheckMutation {
			mutations = append(mutations, req)
		} else if hasUndeclaredScoped && check.ID == domain.ScopedCheckID {
			if hasPlainGoProbe {
				deferredScoped = append(deferredScoped, req)
			} else {
				req.Check, req.CoveredBy = omitCoveredScopedPackages(req.Check, coveredPackages)
				probesToRun = append(probesToRun, req)
			}
		} else {
			if hasUndeclaredScoped {
				if cmd, ok := domain.ParseGoTest(check.Spec); ok && cmd.Plain {
					hasPlainGoProbe = true
				}
			}
			probesToRun = append(probesToRun, req)
		}
	}
	var prepare func(context.Context, string) (string, error)
	if ownedCheckout && unavailable == "" && worktreePath != "" && len(probesToRun)+len(deferredScoped)+len(mutations) > 1 {
		prepare = a.prepareCheckWorkspace(worktreePath, payload.BundleSHA256, commits)
	}
	type checkWave struct {
		requests      []plugin.VerifyRequest
		requireProbes bool
		narrowScoped  bool
	}
	for _, wave := range []checkWave{
		{requests: probesToRun},
		{requests: deferredScoped, narrowScoped: true},
		{requests: mutations, requireProbes: true},
	} {
		if len(wave.requests) == 0 || wave.requireProbes && !probesPassed {
			continue
		}
		if wave.narrowScoped {
			for i := range wave.requests {
				wave.requests[i].Check, wave.requests[i].CoveredBy = omitCoveredScopedPackages(wave.requests[i].Check, coveredPackages)
			}
		}
		results, err := a.runChecks(ctx, len(wave.requests), prepare != nil, func(ctx context.Context, i int, env map[string]string) (plugin.VerifyResult, error) {
			req := wave.requests[i]
			req.Env = env
			return a.verifyInCheckWorkspace(ctx, run, req, prepare)
		}, nil, func(done checkCompletion) bool { return !batchSuite && done.err != nil })
		if err != nil {
			return environmentFailure("verify delivery: %v", err)
		}
		for i, done := range results {
			check := wave.requests[i].Check
			res, err := done.result, done.err
			if err != nil {
				if !batchSuite || ctx.Err() != nil {
					return environmentFailure("verify check %s: %v", check.ID, err)
				}
				res.Result = domain.VerificationInconclusive
			}
			brokenOnBase = append(brokenOnBase, res.BrokenOnBase...)
			verdict, report := checkVerdict(check, res, declaredScope)
			if verdict == domain.VerificationPass {
				recordCovered(check)
			}
			if res.ScopedTimeout != nil || check.Kind != domain.CheckMutation && check.Required && verdict != domain.VerificationPass {
				probesPassed = false
			}
			evidenceHash := addEvidence(res)
			if payload.VerifyReplay && !report && verdict == domain.VerificationInconclusive {
				return environmentFailure("scoped replay check was inconclusive")
			}
			if !report && !(payload.VerifyReplay && verdict == domain.VerificationPass) {
				continue
			}
			probes = append(probes, kernel.ProbeEvidence{
				DeliverySHA256:   payload.DeliverySHA256,
				CheckID:          check.ID,
				EvidenceSHA256:   evidenceHash,
				Result:           verdict,
				ScopedTimeout:    res.ScopedTimeout,
				ReusedFrom:       res.ReusedFrom,
				TestedCommit:     testedCommit,
				TargetCommit:     targetCommit,
				Merge:            probeMerge,
				TestedTree:       testedTree,
				ReplayBasis:      replayBasis,
				DurationMs:       res.DurationMs,
				PackageDurations: res.PackageDurations,
			})
			if declaredScope && check.ID == domain.ScopedCheckID {
				probes[len(probes)-1].ScopedBase = scopedBaseOID
			}
		}
	}

	if payload.Replay && len(payload.PreviousPasses) == 0 && targetCommit != "" && len(probes) > 0 {
		repoRoot := roots[payload.RepoID]
		tip, err := fetchSharedForVerify(ctx, payload.RepoID, repoRoot, sharedTargets, payload.BaseRef, "")
		if err == nil && tip == "" {
			tip, err = resolveLocalRef(ctx, repoRoot, payload.BaseRef)
		}
		if err != nil {
			return environmentFailure("read target after verification: %v", err)
		}
		if tip != targetCommit {
			if _, err := merge.RunGit(ctx, worktreePath, "fetch", "--no-tags", "--no-write-fetch-head", "--", repoRoot, tip); err != nil {
				return environmentFailure("fetch new verifier target: %v", err)
			}
			delivery, err := a.readCommit(ctx, payload.CommitSHA256)
			if err != nil {
				return environmentFailure("read verifier delivery: %v", err)
			}
			checkedBasis := replayBasis
			replayBasis = make(map[domain.ID]domain.ReplayBasis, 1)
			replayed, failure := join(payload.RepoID, worktreePath, tip, delivery)
			if failure != nil {
				return *failure
			}
			proof := checkReplay(ctx, worktreePath, testedCommit, domain.ReplayBasis{Tree: testedTree, Base: targetCommit}, replayed, tip, payload.Checks)
			if proof == nil {
				a.discardVerifierWorktree(worktreePath)
				return kernel.RunReceipt{Outcome: domain.RunFailed, ErrorMessage: merge.ReasonStaleBase}
			}
			for i := range probes {
				if probes[i].Result != domain.VerificationPass {
					probes[i].ReplayBasis = checkedBasis
					continue
				}
				probes[i].ReplayBasis = replayBasis
				probes[i].CheckReplay = proof
				probes[i].TestedCommit, probes[i].TargetCommit = replayed, tip
				probes[i].TestedTree = replayBasis[payload.RepoID].Tree
			}
		}
	}

	if batchSuite {
		a.traceBatchFailures(ctx, payload, testedCommit, worktreePath, run, checks, probes, addEvidence)
	}

	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: artifacts, Probes: probes, WorktreePath: worktreePath,
		PackagesBrokenOnBase: brokenPackages(brokenOnBase, domain.MaxPackagesBrokenOnBase)}
	if unavailable == "" {
		a.findBrokenBases(ctx, plugin.VerifyRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, DossierID: dossierID, IntentRev: run.IntentRev,
			DeliverySHA256: payload.DeliverySHA256, Worktree: worktreePath, Env: a.cpuEnv(),
			OnOutput: func() { a.touchLastEvent(run.ID, run.LeaseEpoch, a.now()) },
		}, run, baseTips, &receipt)
	}
	return receipt
}

// findBrokenBases runs the scoped check in each repository of a delivery over several and reports
// the packages that also fail on that repository's base. It never judges the item, since one
// repository of a change may not build without what the others publish: what cannot be checked is
// left out (SPEC §4.11).
func (a *agent) findBrokenBases(ctx context.Context, req plugin.VerifyRequest, run domain.Run, tips map[domain.ID]string, receipt *kernel.RunReceipt) {
	root, room := req.Worktree, domain.MaxPackagesBrokenOnBase
	for _, id := range slices.Sorted(maps.Keys(tips)) {
		req.Worktree = filepath.Join(root, domain.FleetPathSegment(string(id)))
		head, err := merge.RunGit(ctx, req.Worktree, "rev-parse", "HEAD")
		if err != nil {
			continue
		}
		// The checkout has no refs of the protected branch, so its repository compares them.
		req.BaseOID, err = scopedVerifyBase(ctx, a.repoRoots()[id], tips[id], strings.TrimSpace(head))
		if err != nil {
			continue
		}
		check, err := ScopedVerifyCheck(ctx, req.Worktree, req.BaseOID)
		if err != nil || check == nil {
			continue
		}
		req.Check = *check
		res, err := a.verifyCheck(ctx, run, req)
		if err != nil {
			continue
		}
		broken := brokenPackages(res.BrokenOnBase, room)
		if len(broken) == 0 {
			continue
		}
		room -= len(broken)
		if receipt.RepoPackagesBrokenOnBase == nil {
			receipt.RepoPackagesBrokenOnBase = map[domain.ID][]string{}
		}
		receipt.RepoPackagesBrokenOnBase[id] = broken
		for _, art := range res.Evidence {
			if !slices.ContainsFunc(receipt.Artifacts, func(b domain.Artifact) bool { return b.SHA256 == art.SHA256 }) {
				receipt.Artifacts = append(receipt.Artifacts, art)
			}
		}
	}
}

// brokenPackages sorts packages for the receipt and keeps at most limit.
func brokenPackages(packages []string, limit int) []string {
	packages = slices.Compact(slices.Sorted(slices.Values(packages)))
	return packages[:min(len(packages), limit)]
}

// checkoutVerifyBranch checks out the target branch head in a scratch clone. For a retry,
// it checks out merged if the head no longer contains it.
func (a *agent) checkoutVerifyBranch(ctx context.Context, payload verifyBriefPayload, merged string, claims []domain.PathClaim, roots map[domain.ID]string, sharedTargets map[domain.ID]string, root string) (path, checked, head string, err error) {
	repoID, repoRoot := payload.RepoID, roots[payload.RepoID]
	if repoID == "" {
		repoID, repoRoot = resolveRepo(roots, claims, nil)
	}
	if repoRoot == "" {
		return "", "", "", fmt.Errorf("repository %q is not configured on node %s", repoID, a.cfg.NodeID)
	}
	ref := cmp.Or(payload.BaseRef, "refs/heads/main")
	head, err = fetchSharedForVerify(ctx, repoID, repoRoot, sharedTargets, ref, "")
	if err != nil {
		return "", "", "", err
	}
	if head == "" {
		out, err := merge.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
		if err != nil {
			return "", "", "", fmt.Errorf("resolve %s: %w", ref, err)
		}
		head = strings.TrimSpace(out)
	}
	checked = head
	if merged != "" {
		if _, err := merge.RunGit(ctx, repoRoot, "merge-base", "--is-ancestor", merged, head); err != nil {
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exit.ExitCode() != 1 {
				return "", "", "", fmt.Errorf("check whether %s contains merge %s: %w", head, merged, err)
			}
			checked = merged
		}
	}
	path = filepath.Join(root, "main")
	if err := checkoutPublished(ctx, repoRoot, path, checked); err != nil {
		return "", "", "", err
	}
	return path, checked, head, nil
}

// fetchSharedForVerify fetches a repository's shared Git branch (when sharedTargets names one)
// and, if publishedOID is non-empty, requires publishedOID to be an ancestor of or equal to
// the fetched tip. A fetch failure returns merge.ErrEnvironment; an absent published commit
// returns a non-environment error naming the repository, branch, and commit.
func fetchSharedForVerify(ctx context.Context, repoID domain.ID, repoRoot string, sharedTargets map[domain.ID]string, localRef, publishedOID string) (string, error) {
	raw, ok := sharedTargets[repoID]
	if !ok {
		return "", nil
	}
	url, branch, ok := domain.ParseSharedGit(raw)
	if !ok {
		return "", nil
	}
	tip, _, err := merge.FetchSharedBranch(ctx, repoRoot, url, branch, localRef)
	if err != nil {
		return "", err
	}
	if publishedOID != "" {
		if !domain.ValidOID(publishedOID) {
			return tip, fmt.Errorf("repository %s shared branch %s: published commit %q is invalid", repoID, branch, publishedOID)
		}
		if tip != publishedOID {
			if _, err := merge.RunGit(ctx, repoRoot, "merge-base", "--is-ancestor", publishedOID, tip); err != nil {
				if ctx.Err() != nil {
					return "", fmt.Errorf("%w: %w", merge.ErrEnvironment, ctx.Err())
				}
				return tip, fmt.Errorf("repository %s shared branch %s (%s) does not contain published commit %s", repoID, branch, tip, publishedOID)
			}
		}
	}
	return tip, nil
}

// replayedDelivery returns the commit that the merge of oid would publish on tip.
func replayedDelivery(ctx context.Context, repoRoot, tip, oid string) (string, error) {
	g := &localMergeGit{}
	ref, err := g.CreateTempRef(ctx, repoRoot, tip)
	if err != nil {
		return "", err
	}
	replayed, err := g.ApplyCandidate(ctx, repoRoot, ref, merge.Candidate{CommitOID: oid})
	return replayed, errors.Join(err, g.DeleteTempRef(ctx, repoRoot, ref))
}

func checkoutPublished(ctx context.Context, source, path, oid string) error {
	if err := cloneWorkspace(ctx, source, path); err != nil {
		return err
	}
	_, err := merge.RunGit(ctx, path, "checkout", "--detach", oid, "--")
	return err
}

type mergeBatchInput struct {
	merge.Batch
	DeliverySHA256 domain.Hash `json:"delivery_sha256"`
	PublishTo      string      `json:"publish_to"`
}

func (a *agent) executeMergeRun(ctx context.Context, run domain.Run, brief, mark string) kernel.RunReceipt {
	if a.mergeRunner == nil {
		return environmentFailure("merge runner is not configured")
	}
	var payload struct {
		mergeBatchInput
		Batches []mergeBatchInput
	}
	if err := json.Unmarshal([]byte(brief), &payload); err != nil {
		return environmentFailure("decode merge batch: %v", err)
	}
	batches := payload.Batches
	if len(batches) == 0 {
		batches = []mergeBatchInput{payload.mergeBatchInput}
	}
	roots := a.repoRoots()
	for _, batch := range batches {
		// An external place has no branch and no checkout, only an entry.
		if root, served := roots[batch.RepoID]; batch.RepoID != "" && (!served || root == "" && batch.TargetRef != "") {
			return environmentFailure("repository %q is not configured on node %s", batch.RepoID, a.cfg.NodeID)
		}
	}
	for _, batch := range batches {
		if receipt := a.executeMergeBatch(ctx, run, batch, roots[batch.RepoID], mark); len(batches) == 1 || receipt.Outcome != domain.RunSucceeded {
			return receipt
		}
	}
	return kernel.RunReceipt{Outcome: domain.RunSucceeded}
}

func (a *agent) executeMergeBatch(ctx context.Context, run domain.Run, payload mergeBatchInput, repoRoot, mark string) kernel.RunReceipt {
	batch := payload.Batch
	if batch.IsStack() {
		return a.executeCheckStack(ctx, run, payload, repoRoot, mark)
	}
	if len(batch.Candidates) != 1 {
		return environmentFailure("merge brief is empty")
	}
	if payload.DeliverySHA256 != "" {
		if payload.PublishTo != "" && batch.TargetRef == "" {
			return a.publishExternal(ctx, run, payload, "")
		}
		oid, err := a.readCommit(ctx, payload.DeliverySHA256)
		if err != nil {
			return environmentFailure("read merge commit artifact: %v", err)
		}
		batch.Candidates[0].CommitOID = oid
	}
	if batch.RepoID == "" {
		repoRoot = run.WorktreePath
	}
	if repoRoot == "" {
		return environmentFailure("repository %q is not configured on node %s", batch.RepoID, a.cfg.NodeID)
	}

	if payload.PublishTo != "" {
		if url, branch, ok := domain.ParseSharedGit(payload.PublishTo); ok {
			ctx = merge.WithSharedTarget(ctx, merge.SharedTarget{URL: url, Branch: branch})
		} else {
			return a.publishExternal(ctx, run, payload, repoRoot)
		}
	}

	candidate := batch.Candidates[0]
	candidate.TargetRef = batch.TargetRef
	for i := range candidate.Checking {
		checking := &candidate.Checking[i]
		checking.CommitOID, _ = a.readCommit(ctx, checking.DeliverySHA256)
	}
	baseReq := plugin.VerifyRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, DossierID: candidate.DossierID, IntentRev: run.IntentRev,
		DeliverySHA256: payload.DeliverySHA256,
	}
	var checkArtifacts []domain.Artifact
	ctx = context.WithValue(ctx, combinedCacheKey{}, combinedCache{
		artifacts: &checkArtifacts,
		failure: func(ctx context.Context, ref string, check domain.Check, result plugin.RunCommandResult) domain.Hash {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			req := baseReq
			req.Check = check
			req.Commit, _ = resolveLocalRef(ctx, repoRoot, ref)
			art, err := plugin.RecordFailedCheck(a.cfg.CASRoot, req, result)
			if err != nil {
				return ""
			}
			art, err = a.uploadCheckEvidence(ctx, art)
			if err != nil {
				return ""
			}
			checkArtifacts = append(checkArtifacts, art)
			return art.SHA256
		},
		observe: func(ctx context.Context, id domain.ID) (context.Context, func()) { return a.observeCheck(ctx, run, id) },
		has: func(ctx context.Context, repoRoot, ref string, check domain.Check) bool {
			return plugin.HasPlainPass(ctx, a.cfg.CASRoot, repoRoot, ref, check)
		},
		env: func(check domain.Check) []string {
			req := baseReq
			req.Check = check
			req.Env = a.cpuEnv()
			return plugin.VerifyEnv(req)
		},
		record: func(ctx context.Context, dir string, check domain.Check, result plugin.RunCommandResult) {
			req := baseReq
			req.Worktree = dir
			req.Check = check
			req.ReuseScoped = check.ID == domain.ScopedCheckID
			plugin.RecordPass(ctx, a.cfg.CASRoot, req, result)
		},
	})
	res, execErr := a.mergeRunner.Execute(ctx, repoRoot, run.ID, run.LeaseEpoch, batch.RepoID, candidate)
	a.stopServingUnprotected(ctx, payload.RepoID, repoRoot, execErr)
	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	switch {
	case res.State == domain.SideEffectOutcomeUnknown:
		receipt.Outcome = domain.RunOutcomeUnknown
		if execErr != nil {
			receipt.ErrorMessage = execErr.Error()
		}
	case res.StaleBase:
		// A stale base is a failed merge, not an environment failure, so L0 requeues it
		// without parking the item or extending an environment-failure streak (SPEC §4.9).
		receipt.Outcome = domain.RunFailed
		receipt.ErrorClass = string(plugin.ErrorFailure)
		receipt.ErrorMessage = "merge target advanced past delivery base"
	case errors.Is(execErr, merge.ErrEnvironment), errors.Is(execErr, merge.ErrUnprotectedRepository):
		// A Git invocation needed to build the merge failed for a reason other than a
		// content conflict (e.g. a missing feature on an older Git). That is a node/host
		// problem, not a rejected candidate, so classify it like any other environment
		// failure rather than charging it as a merge rejection.
		receipt.Outcome = domain.RunFailed
		receipt.ErrorClass = string(plugin.ErrorEnvironment)
		receipt.ErrorMessage = execErr.Error()
	case execErr != nil:
		receipt.Outcome = domain.RunFailed
		receipt.ErrorClass = string(plugin.ErrorFailure)
		receipt.ErrorMessage = execErr.Error()
	case res.State != domain.SideEffectCommitted:
		receipt.Outcome = domain.RunFailed
		receipt.ErrorClass = string(plugin.ErrorFailure)
		receipt.ErrorMessage = res.RejectionReason
		if receipt.ErrorMessage == "" {
			receipt.ErrorMessage = "merge batch rejected"
		}
	}
	return receipt
}

func environmentFailure(format string, args ...any) kernel.RunReceipt {
	return kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: string(plugin.ErrorEnvironment), ErrorMessage: fmt.Sprintf(format, args...)}
}

// refusedRuntime ends a lease the node was granted for a runtime it does not
// actually serve. This is distinct from an environment failure: it carries no
// error class, so the kernel neither appends an attempt nor opens a circuit for
// it, and the run simply returns to the queue for re-routing (SPEC §4.3, §8.3).
// A node's live qualified set can lag the kernel's routing view (a reconfigured
// node, a race with the next heartbeat); this is the last-resort backstop.
func refusedRuntime(runtime string, nodeID domain.ID) kernel.RunReceipt {
	return kernel.RunReceipt{
		Outcome:      domain.RunCancelled,
		ErrorMessage: fmt.Sprintf("runtime %q is not qualified on node %s; returning to queue", runtime, nodeID),
	}
}

func failReceipt(receipt *kernel.RunReceipt, class plugin.ErrorClass, format string, args ...any) {
	receipt.Outcome = domain.RunFailed
	receipt.ErrorClass = string(class)
	receipt.ErrorMessage = fmt.Sprintf(format, args...)
}

const reviewReasonLimit = 4000

var reviewOutputSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["disposition","findings","conclusion"],"properties":{"disposition":{"type":"string","enum":["approve","request_changes"]},"findings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["location","reach","effect","fix_lines","scenario"],"properties":{"location":{"type":"string"},"reach":{"type":"string","enum":["ordinary","unusual"]},"effect":{"type":"string","enum":["goal_unmet","fails","data_or_security","other"]},"fix_lines":{"type":"integer"},"scenario":{"type":"string"}}}},"conclusion":{"type":"string"}}}`)

// ParseReview extracts a reviewer's conclusion from one source: structured JSON output
// when present (without scanning text for markers), or the Finding and Review-Disposition
// lines otherwise. Long reasons and conclusions are cut from the middle after reading the result.
func ParseReview(output string, structured json.RawMessage, allowGoalWrong ...bool) *kernel.ReviewDisposition {
	if raw := strings.TrimSpace(string(structured)); raw != "" {
		return parseStructuredReview([]byte(raw), allowGoalWrong...)
	}
	if trimmed := stripJSONFence(strings.TrimSpace(output)); strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		if parsed := parseStructuredReview([]byte(trimmed), allowGoalWrong...); parsed != nil {
			return parsed
		}
	}
	decision, reason := reviewDecision(output, allowGoalWrong...)
	if decision == "" {
		return nil
	}
	review := &kernel.ReviewDisposition{Decision: decision, Findings: findingLines(reason), FindingAnswers: answers(output, "Finding-Answer")}
	if decision != domain.DecisionApprove {
		review.Reason = plugin.CutMiddle(reason, reviewReasonLimit)
	}
	return review
}

// findingLines reads the lines "Finding: reach | effect | fix_lines | location | scenario" of a
// review. A line that lacks some of them gives a finding that lacks them too.
func findingLines(text string) []domain.ReviewFinding {
	var out []domain.ReviewFinding
	for _, line := range strings.Split(text, "\n") {
		value, ok := strings.CutPrefix(strings.TrimLeft(line, "-*` \t"), "Finding:")
		if !ok {
			continue
		}
		parts := strings.SplitN(value, "|", 5)
		parts = append(parts, make([]string, 5-len(parts))...)
		for i := range parts {
			parts[i] = strings.Trim(parts[i], "*` \t\r")
		}
		f := domain.ReviewFinding{
			Reach: domain.FindingReach(parts[0]), Effect: domain.FindingEffect(parts[1]), Location: parts[3], Scenario: parts[4],
		}
		if n, err := strconv.Atoi(parts[2]); err == nil {
			f.FixLines = &n
		}
		out = append(out, f)
	}
	return out
}

func stripJSONFence(s string) string {
	if nl := strings.IndexByte(s, '\n'); strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") && nl >= 0 {
		return strings.TrimSpace(s[nl+1 : len(s)-3])
	}
	return s
}

func parseStructuredReview(raw []byte, allowGoalWrong ...bool) *kernel.ReviewDisposition {
	var payload struct {
		Disposition string                 `json:"disposition"`
		Findings    []domain.ReviewFinding `json:"findings"`
		Conclusion  string                 `json:"conclusion"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	goalWrong := len(allowGoalWrong) > 0 && allowGoalWrong[0]
	var decision domain.Decision
	switch strings.TrimSpace(payload.Disposition) {
	case "approve":
		decision = domain.DecisionApprove
	case "request_changes":
		decision = domain.DecisionReject
	case "goal_wrong":
		if goalWrong {
			decision = domain.DecisionModify
		}
	}
	if decision == "" {
		return nil
	}
	conclusion, _ := domain.RedactText(strings.TrimSpace(payload.Conclusion))
	conclusion = plugin.CutMiddle(conclusion, reviewReasonLimit)
	findings := make([]domain.ReviewFinding, 0, len(payload.Findings))
	var reasonLines []string
	for _, f := range payload.Findings {
		f.Location, _ = domain.RedactText(strings.TrimSpace(f.Location))
		f.Scenario, _ = domain.RedactText(strings.TrimSpace(f.Scenario))
		findings = append(findings, f)
		reasonLines = append(reasonLines, f.Text())
	}
	out := &kernel.ReviewDisposition{Decision: decision, Conclusion: conclusion, Findings: findings, FindingAnswers: answers(payload.Conclusion, "Finding-Answer")}
	if decision == domain.DecisionReject || decision == domain.DecisionModify {
		if conclusion != "" {
			reasonLines = append(reasonLines, conclusion)
		}
		out.Reason = plugin.CutMiddle(strings.Join(reasonLines, "\n"), reviewReasonLimit)
	}
	return out
}

// designRequest returns the design text when a worker ends its output with the
// standalone Design-Review: request line.
func designRequest(output string) (string, bool) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[len(lines)-1]) != dispatch.DesignReviewRequestLine {
		return "", false
	}
	text := strings.TrimSpace(strings.Join(lines[:len(lines)-1], "\n"))
	if text == "" {
		return "", false
	}
	return text, true
}

func dirEmpty(dir string) bool {
	if dir == "" {
		return true
	}
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

func (a *agent) attachDesignArtifact(text string, receipt *kernel.RunReceipt) {
	if a.cfg.CASRoot == "" {
		failReceipt(receipt, plugin.ErrorEnvironment, "CASRoot is required to stage design artifacts")
		return
	}
	scan := a.scanContent
	if scan == nil {
		scan = cas.ScanContent
	}
	sanitized, status := scan(domain.ArtifactDesign, []byte(text))
	if status == domain.ScanBlocked {
		failReceipt(receipt, plugin.ErrorFailure, "design artifact blocked by secret scan")
		return
	}
	framed, digest := cas.Envelope(domain.ArtifactDesign, 1, sanitized)
	if err := stageCASBytes(a.cfg.CASRoot, digest, framed); err != nil {
		failReceipt(receipt, plugin.ErrorEnvironment, "stage design artifact: %v", err)
		return
	}
	receipt.Artifacts = append(receipt.Artifacts, domain.Artifact{
		SHA256:         digest,
		Type:           domain.ArtifactDesign,
		SchemaVer:      1,
		CASRef:         "cas:sha256:" + string(digest),
		Size:           int64(len(framed)),
		RetentionClass: "evidence",
		SecretScan:     status,
	})
}

// reviewDecision accepts matching dispositions ending the reviewer output, and returns the redacted
// text before the last one.
func reviewDecision(output string, allowGoalWrong ...bool) (domain.Decision, string) {
	goalWrong := len(allowGoalWrong) > 0 && allowGoalWrong[0]
	lines := strings.Split(strings.TrimSpace(output), "\n")
	last := len(lines) - 1
	final := strings.TrimSpace(lines[last])
	start := 0
	for i, line := range lines[:last] {
		switch disposition := strings.TrimSpace(line); disposition {
		case "Review-Disposition: approve", "Review-Disposition: request_changes", "Review-Disposition: goal_wrong":
			if disposition == "Review-Disposition: goal_wrong" && !goalWrong {
				continue
			}
			if disposition != final {
				return "", ""
			}
			start = i + 1
		}
	}
	text, _ := domain.RedactText(strings.TrimSpace(strings.Join(lines[start:last], "\n")))
	switch {
	case final == "Review-Disposition: approve":
		return domain.DecisionApprove, text
	case final == "Review-Disposition: request_changes":
		return domain.DecisionReject, text
	case final == "Review-Disposition: goal_wrong" && goalWrong:
		return domain.DecisionModify, text
	}
	return "", ""
}

// reviewCitationPattern matches a file:line or file#Lline location (with optional range)
// such as internal/nodeagent/agent.go:123 or file:///work/checkout/data/table.json#L1-L433,
// the deterministic citation shapes the reviewer brief or runtime may emit (SPEC; dossier
// id-BLHZTHEIH3VLZMVIAUEE6OS37D).
var reviewCitationPattern = regexp.MustCompile(`([\w./%-]+\.[A-Za-z0-9_]+)(?::\d+(?:-\d+)?|#L\d+(?:-L?\d+)?)`)

// reviewCitesChangedFile reports whether output names at least one file:line or file#Lline
// location in a file the delivery changed: the deterministic evidence check a reviewer's receipt
// must pass before it is recorded as a success, rather than trusting that a model that never
// saw the diff happened to review it anyway (dossier id-BLHZTHEIH3VLZMVIAUEE6OS37D). An empty
// changed list means the delivery's own changed-path record is unavailable, so the check cannot
// be applied; it never fails a review on data it did not cause to go missing. Likewise, an
// adapter that reported no review text at all is unchanged by this check: this is a check on
// the evidence a review's own prose cites, not a requirement that a reviewer say anything.
// dirs are the directories of a workspace with several repositories: a path that leaves its
// directory out could name a file of any of them, so it cites none.
func reviewCitesChangedFile(output string, changed []string, dirs ...string) bool {
	if len(changed) == 0 || strings.TrimSpace(output) == "" {
		return true
	}
	for _, m := range reviewCitationPattern.FindAllStringSubmatch(output, -1) {
		path := m[1]
		if unescaped, err := url.PathUnescape(path); err == nil {
			path = unescaped
		}
		for _, c := range changed {
			if path == c || strings.HasSuffix(path, "/"+c) || len(dirs) == 0 && strings.HasSuffix(c, "/"+path) {
				return true
			}
		}
	}
	// A clean review has no defect line to point at; naming a changed file it read (as a whole
	// path token, e.g. `docs/SETUP.md`) is still evidence the delivery was in front of it.
	for _, c := range changed {
		if changedPathToken(c).MatchString(output) {
			return true
		}
	}
	return false
}

// changedPathToken matches path c as a whole token: not as a suffix of a longer path or name.
func changedPathToken(c string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^\w./-])` + regexp.QuoteMeta(c) + `($|[^\w/-])`)
}

// reviewerReportsNoDelivery reports whether a reviewer's own output says its checkout never
// carried the delivery it was leased to review: this node's environment failed to hand it a
// real checkout, not a finding about the change itself (dossier id-BLHZTHEIH3VLZMVIAUEE6OS37D).
func reviewerReportsNoDelivery(output string) bool {
	lower := strings.ToLower(output)
	for _, phrase := range [...]string{
		"no delivery diff",
		"no delivery to inspect",
		"could not see the delivery",
		"cannot see the delivery",
		"does not contain this delivery",
		"no delivery diff to inspect",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// boundApproachText redacts secrets from the runtime's "Approach:" extraction, the same
// treatment every other receipt text field is given (K5), and caps it at
// domain.MaxApproachBytes so a runaway worker message cannot inflate the receipt or the
// ledger (K7: the text is still carried, just truncated, never dropped to "").
func boundApproachText(s string) string {
	redacted, _ := domain.RedactText(s)
	if len(redacted) <= domain.MaxApproachBytes {
		return redacted
	}
	truncated := redacted[:domain.MaxApproachBytes]
	for len(truncated) > 0 && !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated
}

// resolveRepo returns the first configured repository the run names, or none.
func resolveRepo(roots map[domain.ID]string, claims []domain.PathClaim, repoIDs []domain.ID) (domain.ID, string) {
	for _, claim := range claims {
		if root, ok := roots[claim.RepoID]; ok && root != "" {
			return claim.RepoID, root
		}
	}
	for _, id := range repoIDs {
		if root := roots[id]; root != "" {
			return id, root
		}
	}
	return "", ""
}

// resumeWorktree reports whether the predecessor run's worktree is still present on this
// node and, if so, returns it ready to reuse in place: L0 never learns the node-local path,
// only the predecessor run's ID, which is enough to recompute it deterministically with the
// same scheme Prepare used to create it (SPEC K2, §8.7). It only ever applies to
// the real git worktree manager; any other WorktreeManager (including every test fake) has
// no node-local directory to resume, so the caller falls back to a fresh Prepare.
func (a *agent) resumeWorktree(ctx context.Context, repoRoot string, dossierID domain.ID, candidates []domain.ID, baseRef, targetRef, targetCommit, sharedURL, sharedBranch string) (Worktree, bool) {
	m, ok := a.worktrees.(*gitWorktreeManager)
	if !ok {
		return Worktree{}, false
	}
	for _, id := range candidates {
		if wt, ok := m.resume(ctx, repoRoot, dossierID, id, baseRef, targetRef, targetCommit, sharedURL, sharedBranch); ok {
			return wt, true
		}
	}
	return Worktree{}, false
}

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

// settleRun ends the startup charge when process memory cannot be measured.
func (a *agent) settleRun(id domain.ID) {
	a.mu.Lock()
	if run := a.runMemory[id]; run != nil && !run.settled {
		run.settled = true
		a.wakePoll()
	}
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

// now is the node clock, defaulting to the wall clock for an agent built by test
// literal (every production path goes through New, which never leaves cfg.clock nil).
func (a *agent) now() time.Time {
	if a.clock != nil {
		return a.clock.Now()
	}
	return domain.UTC(time.Now())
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
	defer a.mu.Unlock()
	leases := make([]domain.LeaseHeartbeat, 0, len(a.activeLeases))
	for _, id := range slices.Sorted(maps.Keys(a.activeLeases)) {
		var checks []domain.CheckProgress
		for _, check := range a.checks[id] {
			checks = append(checks, *check)
		}
		leases = append(leases, domain.LeaseHeartbeat{
			Checks: checks,
			RunID:  id, LeaseEpoch: a.activeLeases[id], LastEventAt: a.lastEvent[id], SessionID: a.sessionID[id],
			ProcessGone: a.processGoneLocked(id),
		})
	}
	return leases
}

// processGoneLocked answers whether the runtime process of a run is gone: its adapter named one at
// the start and no longer does. An adapter that never named one counts as alive.
func (a *agent) processGoneLocked(id domain.ID) bool {
	if !a.hadProcess[id] {
		return false
	}
	_, ok := a.activeAdapter[id].Pgid()
	return !ok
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

// QualifiedRuntimes reports the runtime names this node can actually execute right
// now. A caller (e.g. `teuet node run`) uses it after Qualify to judge whether enough
// of a node's declared runtimes are usable to proceed: Qualify's own error return
// joins every runtime's failure for logging, but startup should only abort once this
// is empty (SPEC §4.3, §8.1, §8.3).
func (a *agent) QualifiedRuntimes() []string { return a.qualifiedRuntimes() }

func (a *agent) hostOnly() bool {
	return a.cfg.HostL3 != nil && len(a.cfg.Runtimes) == 0
}

func (a *agent) sendHeartbeat(ctx context.Context) error {
	if a.client == nil {
		return nil
	}
	h := a.hostL3
	var hostedL3 *domain.HostedL3Report
	var hostRuntime *string
	var register bool
	if h != nil {
		h.heartbeatMu.Lock()
		defer h.heartbeatMu.Unlock()
		_ = a.checkHeartbeatConfig(ctx)
		hostRuntime = &h.spec.Runtime
		// A refused pull leaves no report. It must not trigger another registration.
		register = h.instance == ""
		if !register {
			restartAttempted, restartOK, rotated, err := h.tick(ctx)
			h.logError(err)
			report := h.report(restartAttempted, restartOK, rotated)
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
	if !a.hostOnly() {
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
	if h != nil && h.stopErr != nil && !a.hostOnly() {
		configErr = strings.TrimPrefix(configErr+"; "+problemText(h.stopErr), "; ")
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
		if failure != nil {
			upgrade.RollbackReason = *failure
		}
	}
	var room *domain.NodeCapacity
	if !a.hostOnly() && !draining {
		_, room = a.capacityLocked()
	}
	a.mu.Unlock()
	req := kernel.HeartbeatRequest{
		PoolIDs:     poolIDs,
		NodeID:      a.cfg.NodeID,
		Build:       buildID(),
		Leases:      a.snapshotLeases(),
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
	}
	if roots := a.roots.Load(); roots != nil {
		req.Roots = roots
	}
	res, err := a.client.Heartbeat(ctx, req)
	if err != nil {
		if register {
			h.logError(err)
		}
		return err
	}
	if hostedL3 != nil {
		h.finishedUsage = nil
	}
	if register {
		h.instance = a.instance
		h.selectionEpoch = res.L3Epoch
		_, _, _, err := h.tick(ctx)
		h.logError(err)
	}
	a.mu.Lock()
	a.targetVersion = res.TargetVersion
	a.observedInstance = res.Instance
	if heartbeat > a.externalFrom {
		a.external, a.externalFrom = res.External, heartbeat
	}
	if a.upgradeFailure == failure {
		a.upgradeFailure = nil
	}
	a.mu.Unlock()
	a.wakePoll()
	return nil
}

func (a *agent) setUpgradeFailure(reason string) {
	a.mu.Lock()
	a.upgradeFailure = &reason
	a.mu.Unlock()
}

func (a *agent) waitForNewProcessHeartbeat(ctx context.Context) bool {
	deadline := a.now().Add(dispatch.LeaseTTL)
	poll := a.cfg.PollInterval
	if poll <= 0 {
		poll = time.Second
	}
	for {
		if err := a.sendHeartbeat(ctx); err == nil {
			a.mu.Lock()
			inst := a.observedInstance
			a.mu.Unlock()
			if inst != "" && inst != a.instance {
				return true
			}
		}
		if !a.now().Before(deadline) {
			return false
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// checkUpgrade reports availability or installs the advertised release. Under auto policy
// it starts the new process first, waits for it to report a heartbeat within one lease TTL,
// and only then returns true so Run drains this old process. If the new process fails to
// start or does not report a heartbeat in time, the previous installation is restored and this process
// keeps running.
func (a *agent) checkUpgrade(ctx context.Context) bool {
	if a.cfg.Version == "" || ctx.Err() != nil {
		return false
	}
	a.mu.Lock()
	policy := a.cfg.UpgradePolicy
	target := a.targetVersion
	if target == a.cfg.Version || !policy.AllowsTarget(target) {
		target = ""
	}
	if policy.Mode != UpgradeModeAuto {
		a.upgradeAvailable = target
	}
	a.mu.Unlock()
	if target == "" || policy.Mode != UpgradeModeAuto || a.cfg.Upgrader == nil {
		return false
	}
	upgrader := a.cfg.Upgrader
	upgraded, err := upgrader.upgrade(ctx, a.cfg.Version, target, func() error {
		if upgrader.Start == nil {
			return errUpgradeStart
		}
		stopNew, err := upgrader.Start(upgrader.Target.BinaryPath)
		if err != nil {
			return fmt.Errorf("%w: %w", errUpgradeStart, err)
		}
		a.upgradePending.Store(true)
		if a.waitForNewProcessHeartbeat(ctx) {
			return nil
		}
		if stopNew != nil {
			stopNew()
		}
		return errUpgradeHeartbeat
	})
	if err == nil {
		return upgraded
	}
	a.upgradePending.Store(false)
	if ctx.Err() != nil && !errors.Is(err, errUpgradeRestore) {
		return false
	}
	if a.cfg.Stderr != nil {
		fmt.Fprintf(a.cfg.Stderr, "node upgrade to %s failed: %v\n", target, err)
	}
	// The owner notice must not carry raw diagnostics, which can contain secrets.
	reason := "upgrade failed. See the node log for details."
	switch {
	case errors.Is(err, errUpgradeChecksum):
		reason = errUpgradeChecksum.Error()
	case errors.Is(err, errUpgradeDoctor):
		reason = errUpgradeDoctor.Error()
	case errors.Is(err, errUpgradeStart):
		reason = errUpgradeStart.Error()
	case errors.Is(err, errUpgradeHeartbeat):
		reason = errUpgradeHeartbeat.Error()
	case errors.Is(err, errUpgradeInstall) && errors.Is(err, os.ErrPermission):
		reason = "install directory is not writable"
	}
	if errors.Is(err, errUpgradeRestore) {
		reason = strings.TrimSuffix(reason, ".") + ". The previous installation could not be restored."
	}
	a.setUpgradeFailure(reason)
	if errors.Is(err, errUpgradeHeartbeat) {
		_ = a.sendHeartbeat(ctx)
	}
	return false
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
	if a.hostL3 == nil {
		wg.Go(func() { runPeriodic(hbCtx, a.cfg.HeartbeatInterval, a.checkHeartbeatConfig) })
	}
	wg.Go(func() { a.runRootReports(hbCtx) })
	wg.Go(func() { runPeriodic(hbCtx, a.cfg.HeartbeatInterval, a.deliverLiveMessages) })
	return func() {
		cancel()
		wg.Wait()
		a.reloads.Wait()
		a.waitHookChecks()
	}
}

// Configuration reads and hook checks run on the heartbeat cadence, independently of renewal.
func (a *agent) runHeartbeatConfig(ctx context.Context) {
	if a.hostL3 == nil {
		_ = a.checkHeartbeatConfig(ctx)
		runPeriodic(ctx, a.cfg.HeartbeatInterval, a.checkHeartbeatConfig)
	}
}

func (a *agent) checkHeartbeatConfig(ctx context.Context) error {
	if !a.Draining() && !a.upgradePending.Load() {
		a.maybeReloadConfig(ctx)
		a.checkRepositoryHooks(ctx)
	}
	return nil
}

// ErrUpgraded signals that the node installed an upgrade and drained its runs.
var ErrUpgraded = errors.New("node upgraded")

// Run stops pulling on claimCtx cancellation. Heartbeats and in-flight runs
// continue until they finish, runCtx is cancelled or the drain timeout expires.
func (a *agent) Run(claimCtx, runCtx context.Context) error {
	if a.cfg.HostL3 != nil {
		if err := hostedL3Supported(); err != nil {
			return err
		}
	}
	if a.client == nil {
		return errors.New("kernel client is required")
	}
	defer a.closeRuntimes()

	a.mu.Lock()
	a.heartbeatLoop = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.heartbeatLoop = false
		a.mu.Unlock()
	}()

	claimCtx, cancelClaim := context.WithCancel(claimCtx)
	defer cancelClaim()
	runCtx, cancelRun := context.WithCancel(runCtx)
	defer cancelRun()
	stopClaimOnExit := context.AfterFunc(runCtx, cancelClaim)
	defer stopClaimOnExit()

	var runs sync.WaitGroup
	if !a.hostOnly() {
		runs.Go(func() { a.pollLeases(claimCtx, runCtx, &runs) })
	}
	go func() {
		// Draining is complete once claimCtx is cancelled and the poller and every in-flight
		// run has finished (or runCtx was already cancelled).
		<-claimCtx.Done()
		runs.Wait()
		cancelRun()
	}()
	go func() {
		select {
		case <-claimCtx.Done():
		case <-runCtx.Done():
			return
		}
		a.draining.Store(true)
		started := time.Now()
		wait := a.drainWait()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				cancelRun()
				return
			case <-a.drainUpdate:
				if next := a.drainWait(); next > wait {
					wait = next
					remaining := wait - time.Since(started)
					if remaining <= 0 {
						cancelRun()
						return
					}
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(remaining)
				}
			case <-runCtx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	if !a.hostOnly() {
		wg.Go(func() { runPeriodic(runCtx, memorySampleInterval, a.sampleRunMemory) })
	}
	firstHeartbeat := make(chan struct{})
	wg.Go(func() { a.runHeartbeatConfig(runCtx) })
	wg.Go(func() { a.runRootReports(claimCtx) })
	var hostingErr error
	wg.Go(func() {
		beat := func(ctx context.Context) error {
			err := a.sendHeartbeat(ctx)
			if a.hostOnly() && a.hostL3.stopErr != nil {
				hostingErr = a.hostL3.stopErr
				cancelClaim()
			}
			return err
		}
		_ = beat(runCtx)
		close(firstHeartbeat)
		runPeriodic(runCtx, a.cfg.HeartbeatInterval, beat)
	})
	wg.Go(func() {
		_ = a.deliverLiveMessages(runCtx)
		runPeriodic(runCtx, a.cfg.HeartbeatInterval, a.deliverLiveMessages)
	})
	wg.Go(func() { runPeriodic(runCtx, a.cfg.HeartbeatInterval, a.askExternal) })
	wg.Go(func() { a.runProbeLoops(runCtx) })
	var initialQualifyErr error
	wg.Go(func() {
		select {
		case <-firstHeartbeat:
		case <-runCtx.Done():
			return
		}
		a.reportStartDeclaration(claimCtx)
		a.mu.Lock()
		unchecked := len(a.uncheckedRuntimesLocked()) > 0
		a.mu.Unlock()
		if unchecked {
			err := a.requalifyFailed(claimCtx)
			if err != nil && claimCtx.Err() == nil && runCtx.Err() == nil {
				_ = a.sendHeartbeat(runCtx)
				if len(a.qualifiedRuntimes()) == 0 {
					initialQualifyErr = err
					cancelClaim()
					return
				}
				msg, _ := domain.RedactText(err.Error())
				fmt.Fprintf(a.stderr(), "teuet node run: %s\n", msg)
			}
		}
		runPeriodic(runCtx, requalifyCheckInterval, a.requalifyFailed)
	})
	var upgraded bool
	wg.Go(func() {
		select {
		case <-firstHeartbeat:
		case <-claimCtx.Done():
			return
		}
		upgraded = a.upgradeCheckLoop(claimCtx)
		if upgraded {
			cancelClaim()
		}
	})
	wg.Go(func() {
		_ = a.reclaimWorktrees(runCtx)
		runPeriodic(runCtx, worktreeGCInterval, a.reclaimWorktrees)
	})
	runs.Wait()
	wg.Wait()
	a.reloads.Wait()
	a.waitHookChecks()
	if hostingErr != nil {
		return hostingErr
	}
	if h := a.hostL3; h != nil && h.leaseEpoch > 0 && h.stopErr == nil {
		h.logError(h.shutdown())
	}
	if initialQualifyErr != nil {
		return initialQualifyErr
	}
	if upgraded {
		return ErrUpgraded
	}
	return nil
}

// Draining reports whether the node has stopped claiming new leases and is waiting
// for runs already in flight to finish (SPEC §8.1).
func (a *agent) Draining() bool { return a.draining.Load() }

// superseded reports whether this process drains because another process of the node took over.
// node.json and the readings of the pools belong to that process.
func (a *agent) superseded() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.supersededLocked()
}

func (a *agent) supersededLocked() bool {
	return (a.Draining() || a.upgradePending.Load()) && a.observedInstance != "" && a.observedInstance != a.instance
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

func (a *agent) readMachine() Machine {
	if a.cfg.Machine != nil {
		return a.cfg.Machine()
	}
	return CurrentMachine()
}

// Sample before pulling a lease. Keep the starting charge from before the read
// until a newer sample can account for those processes in system memory.
func (a *agent) capacity() (RunCapacity, *domain.NodeCapacity) {
	a.mu.Lock()
	starts := a.startingRunsLocked()
	a.mu.Unlock()

	machine := a.readMachine()
	if machine.runMemory != nil {
		// Read host memory after refreshing process use so the host reading
		// accounts for allocations already reflected in the process sample.
		a.readRunMemory(machine.runMemory)
		machine = a.readMachine()
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.machine, a.machineRead, a.machineStarts = machine, true, starts
	return a.capacityLocked()
}

func (a *agent) capacityLocked() (RunCapacity, *domain.NodeCapacity) {
	if !a.machineRead {
		c := RunCapacity{Reason: "waiting for machine capacity"}
		return c, &domain.NodeCapacity{Active: a.inFlightWorkers, Reason: c.Reason,
			Checking: a.uncheckedRuntimesLocked(), Verifying: a.activeVerifiers}
	}
	machine := a.machine
	expected, reserved, memory := a.memoryCapacity(machine)
	starting := 0
	if expected == nil && machine.MemoryTotal > 0 {
		starting = max(a.machineStarts, a.startingRunsLocked())
	}
	input := RunCapacityInput{
		Configured: a.concurrency, Active: a.inFlightWorkers, Starting: starting,
		Machine: machine, PoolUnavailable: a.poolUnavailableLocked(), HostingL3: a.cfg.HostL3 != nil,
		ExpectedMemory: expected[domain.RunWorker], UnallocatedMemory: reserved, AllowFirstRun: len(a.runMemory) == 0,
	}
	c := CheckRunCapacity(input)
	input.ExpectedMemory = expected[domain.RunReviewer]
	review := CheckRunCapacity(input)
	if len(a.specs) > 0 && len(a.runtimes) == 0 && (c.Allowed || review.Allowed) {
		c = RunCapacity{Reason: "waiting for runtime qualification"}
		review = c
	}
	verifierLimit := effectiveVerifierLimit(a.verifierConfigured, machine.UsableCores())
	verifiers := max(0, verifierLimit-a.activeVerifiers)
	if expected != nil {
		verifiers = CheckRunCapacity(RunCapacityInput{
			Configured: verifierLimit, Active: a.activeVerifiers, Machine: machine,
			ExpectedMemory: expected[domain.RunVerifier], UnallocatedMemory: reserved, AllowFirstRun: input.AllowFirstRun,
		}).More
	}
	room := &domain.NodeCapacity{Active: a.inFlightWorkers, More: c.More, Reason: c.Reason, Memory: memory,
		Checking: a.uncheckedRuntimesLocked(), Verifying: a.activeVerifiers, Verifiers: verifiers}
	if review.More != c.More {
		room.ReviewMore = new(review.More)
	}
	return c, room
}

// Count the grant before the next pull, including while the goroutine is starting.
func (a *agent) countRun(run domain.Run) func() {
	if run.Role == domain.RunMerge {
		return a.wakePoll
	}
	count := &a.inFlightWorkers
	if run.Role == domain.RunVerifier {
		count = &a.activeVerifiers
	}
	memory := &runMemory{role: memoryRole(run.Role)}
	a.mu.Lock()
	if a.runMemory == nil {
		a.runMemory = make(map[domain.ID]*runMemory)
	}
	a.runMemory[run.ID] = memory
	*count++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		*count--
		delete(a.runMemory, run.ID)
		if memory.peak > 0 {
			if a.memoryHistory == nil {
				a.memoryHistory = make(map[domain.RunRole][]memoryPeak)
			}
			peaks := append(a.memoryHistory[memory.role], memoryPeak{at: a.now(), bytes: memory.peak})
			a.memoryHistory[memory.role] = peaks[max(0, len(peaks)-memoryHistorySize):]
		}
		a.notifyCheckCapacityLocked()
		a.mu.Unlock()
		a.wakePoll()
	}
}

func (a *agent) wakePoll() {
	select {
	case a.workReady <- struct{}{}:
	default:
	}
}

func (a *agent) pollLeases(claimCtx, runCtx context.Context, runs *sync.WaitGroup) {
	a.reapOnce.Do(a.reapLeftovers)
	backoff := time.Second
	for claimCtx.Err() == nil {
		_, pull, done, err := a.claimRun(claimCtx, runCtx, a.instance, nil)
		if err == nil && done != nil {
			if runCtx.Err() != nil && context.Cause(runCtx) != ErrInterrupted {
				done()
				return
			}
			runs.Go(func() {
				defer done()
				_ = a.runClaimedLease(runCtx, pull)
			})
			backoff = time.Second
			continue
		}
		select {
		case <-claimCtx.Done():
			return
		case <-a.workReady:
			backoff = time.Second
		case <-time.After(min(jitter(backoff), dispatch.HeartbeatInterval)):
			backoff = min(2*backoff, dispatch.HeartbeatInterval)
		}
	}
}

// claimRun counts a merge stack as one verifier before advertising capacity again.
func (a *agent) claimRun(claimCtx, runCtx context.Context, instance string, target *dispatch.AcceptanceTarget) (RunCapacity, kernel.PullLeaseResult, func(), error) {
	a.checkAdmission.Lock()
	defer func() {
		a.checkAdmission.Unlock()
		a.mu.Lock()
		a.notifyCheckCapacityLocked()
		a.mu.Unlock()
	}()
	capacity, room := a.capacity()
	if err := claimCtx.Err(); err != nil {
		return capacity, kernel.PullLeaseResult{}, nil, err
	}
	// A drain waits for the answer because L0 may have granted the lease already.
	pull, err := a.pullLease(runCtx, kernel.PullLeaseRequest{NodeID: a.cfg.NodeID, Instance: instance, Target: target, Capacity: room})
	if err != nil || !pull.Leased || pull.Run == nil {
		return capacity, pull, nil, err
	}
	run := *pull.Run
	if run.Role == domain.RunMerge {
		var batch mergeBatchInput
		if json.Unmarshal([]byte(pull.Brief), &batch) == nil && batch.IsStack() {
			run.Role = domain.RunVerifier
		}
	}
	return capacity, pull, a.countRun(run), nil
}

// pullLease asks L0 for a lease. An answer it cannot read is logged once per cause and reported on
// the heartbeat until a lease could be read: an answer without a lease does not show that the next
// one is readable (SPEC §8.3).
func (a *agent) pullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	pull, err := a.client.PullLease(ctx, req)
	problem := ""
	if errors.Is(err, kernel.ErrUnreadable) {
		problem = "lease request: " + err.Error()
	} else if err != nil || !pull.Leased || pull.Run == nil {
		return pull, err
	}
	a.mu.Lock()
	changed := problem != a.leaseError
	a.leaseError = problem
	a.mu.Unlock()
	if changed && problem != "" {
		fmt.Fprintf(a.stderr(), "teuet node run: %s\n", problem)
	}
	return pull, err
}

// reclaimWorktrees removes worktrees of dossiers the kernel reports terminal, sparing runs this node still leases.
func (a *agent) reclaimWorktrees(ctx context.Context) error {
	a.sweepEndedRuns()
	m, ok := a.worktrees.(*gitWorktreeManager)
	lister, listed := a.client.(TerminalDossierLister)
	if !ok || !listed || m.baseDir == "" {
		return nil
	}
	ids := m.dossierDirs()
	if len(ids) == 0 {
		return nil
	}
	terminal, err := lister.TerminalDossiers(ctx, ids)
	if err != nil {
		return err
	}
	busy := make(map[domain.ID]bool)
	for _, l := range a.snapshotLeases() {
		busy[domain.ID(domain.FleetPathSegment(string(l.RunID)))] = true
	}
	if rows, err := a.activeRuns.load(); err == nil {
		for _, r := range rows {
			if activeRunAlive(r) {
				busy[domain.ID(domain.FleetPathSegment(string(r.RunID)))] = true
			}
		}
	}
	if rows, err := a.registry.load(); err == nil {
		for _, r := range rows {
			if rowNodeAlive(r) || rowAdapterAlive(r) {
				busy[domain.ID(domain.FleetPathSegment(string(r.RunID)))] = true
			}
		}
	}
	for _, id := range terminal {
		for _, runID := range m.reclaim(id, busy) {
			_ = removeRunStream(a.cfg.StateDir, runID)
		}
	}
	return nil
}

// upgradeCheckLoop runs checkUpgrade on its own jittered clock (SPEC requirement 2),
// independent of the heartbeat loop that merely learns the target version: checking a
// locally-held value is free, but an auto policy's check can download a release tarball, so
// a whole fleet restarted together must not do that in lockstep.
func (a *agent) upgradeCheckLoop(ctx context.Context) bool {
	for !a.checkUpgrade(ctx) {
		timer := time.NewTimer(jitter(a.cfg.UpgradeCheckInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return true
}

func runPeriodic(ctx context.Context, interval time.Duration, run func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = run(ctx)
		}
	}
}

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

// cpuEnv is the per-run CPU cap (plugin.CapCPU), computed from this process's live CPU set
// and the runs active when this run starts.
func (a *agent) cpuEnv() map[string]string {
	cores := a.readMachine().UsableCores()
	a.mu.Lock()
	// Batch peers have leases for their receipts but do not run commands.
	active := max(1, a.inFlightWorkers+a.activeVerifiers-a.extraChecks, len(a.activeRuntimes))
	a.mu.Unlock()
	env := map[string]string{}
	plugin.CapCPU(env, cores, active)
	return env
}

func setDefaultEnv(env map[string]string, key, value string) {
	if _, exists := env[key]; !exists {
		env[key] = value
	}
}

// resolveMergeTarget resolves a brief's merge target ref in the source repository so the
// reviewer's isolated clone can expose that ref without adding a remote or fetching again.
func resolveMergeTarget(ctx context.Context, repoRoot, targetRef string) (refName, oid string, err error) {
	oid, err = merge.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", targetRef+"^{commit}")
	if err != nil {
		return "", "", err
	}
	fullRef, err := merge.RunGit(ctx, repoRoot, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", targetRef)
	if err != nil {
		return "", "", err
	}
	fullRef = strings.TrimSpace(fullRef)
	if !strings.HasPrefix(fullRef, "refs/") {
		return "", strings.TrimSpace(oid), nil
	}
	return fullRef, strings.TrimSpace(oid), nil
}

func readCommentReview(output string, review *kernel.ReviewDisposition) {
	for _, line := range strings.Split(output, "\n") {
		switch key, value, _ := strings.Cut(strings.TrimSpace(line), ": "); key {
		case "Comment-Assessment":
			review.Assessment = value
		case "Correction":
			review.Correction = value
		}
	}
	review.CommentAnswers = answers(output, "Comment-Decision")
}

// answers reads the lines "key: <ID> | <decision> | <reason>" of a review.
func answers(text, key string) []domain.CommentAnswer {
	var out []domain.CommentAnswer
	for _, line := range strings.Split(text, "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), key+": ")
		if parts := strings.SplitN(value, " | ", 3); ok && len(parts) == 3 {
			out = append(out, domain.CommentAnswer{ID: parts[0], Decision: parts[1], Reason: parts[2]})
		}
	}
	return out
}
