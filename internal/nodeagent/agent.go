package nodeagent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

const (
	defaultHeartbeatInterval   = 30 * time.Second
	defaultProbeInterval       = 10 * time.Minute
	defaultPollInterval        = 1 * time.Second
	finalDrainHeartbeatTimeout = 5 * time.Second
)

// runSilentLimit bounds inactivity after a worker has reported Progress (SPEC §8.3).
// A var so tests can shorten it; there is no runtime knob.
var runSilentLimit = 20 * time.Minute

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
	activeModels       int
	mergeMemory        map[domain.ID]*runMemory
	runMemory          map[domain.ID]*runMemory // counted runs from grant through completion
	memoryEstimates    map[domain.ID]map[domain.RunRole]uint64
	memoryReady        bool
	memoryError        error
	memorySampleMu     sync.Mutex // serializes process snapshots
	activeVerifiers    int
	runningChecks      int        // local checks actually executing, including shadow checks
	checkAdmission     sync.Mutex // keeps check reservations and pull capacity in step
	workReady          chan struct{}
	hostOutdated       chan struct{}                     // asks the upgrade loop to replace a host that cannot read the server
	pools              map[domain.ID]domain.PoolSnapshot // L0's answer to the last probe of each pool

	checkCapacityChanged chan struct{} // guarded by mu, closed when waiting checks can retry admission

	// Live node.json watch state: reloadMu is held by the one reload in flight, reloads waits for it; configError is
	// guarded by mu so sendHeartbeat reads it race-free.
	startConfig NodeConfig // node.json at startup, the base for needsRestart
	reloadMu    sync.Mutex
	reloads     sync.WaitGroup
	joining     []RuntimeSpec // runtimes of the file a reload is applying, guarded by mu

	lastConfigBytes  []byte
	lastConfigExists bool
	lastConfigErrKey string
	hostError        string
	configError      string
	leaseError       string // why the last granted lease could not be read; guarded by mu
	worktreeError    string // why the working copies have no place now; guarded by mu

	// instance is a random id generated once for this `node run` process (SPEC §8.3, §9.3):
	// it lets the kernel tell this instance from the one that ran before or after it on the
	// same node ID, across a restart, for the node_lost/node_duplicate detectors (§5.1).
	instance string

	registry  *processRegistry // node-local adapter process registry (SPEC §9.11); nil disables it
	startOnce sync.Once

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

type guardedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (w *guardedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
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
	if cfg.Stderr != nil {
		// The worker and hosted supervisor share this writer across their loops.
		cfg.Stderr = &guardedWriter{w: cfg.Stderr}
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
		hostOutdated:       make(chan struct{}, 1),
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
		a.hostL3.probe = a.hostL3.contextProbe()
		a.hostL3.waitNews = l3.wait
		a.hostL3.statusLines = l3.statusLines
		a.hostL3.sessionStatus = func(ctx context.Context) string {
			return readHostedSession(a.hostL3.hostedProcs(ctx)).status
		}
		a.hostL3.loadCacheRatio = func(ctx context.Context, vendor string) (*float64, *float64) {
			return runtimeCacheWriteReadRatio(ctx, host, vendor)
		}
		a.hostL3.proof = rand.Text() + rand.Text()
		if cfg.HostHandover != "" {
			if err := a.hostL3.continueLease(cfg.HostHandover); err != nil {
				a.hostL3.logError(err)
			} else {
				a.instance = a.hostL3.instance
			}
		}
	}
	return a
}

// now is the node clock, defaulting to the wall clock for an agent built by test
// literal (every production path goes through New, which never leaves cfg.clock nil).
func (a *agent) now() time.Time {
	if a.clock != nil {
		return a.clock.Now()
	}
	return domain.UTC(time.Now())
}

func (a *agent) hostOnly() bool {
	return a.cfg.HostL3 != nil && len(a.cfg.Runtimes) == 0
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

	// A service stop can arrive after the upgrade has cancelled its own claims.
	serviceCtx := claimCtx
	parentRunCtx := runCtx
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
	drainBeat := make(chan struct{}, 1)
	var drainTimedOut atomic.Bool
	go func() {
		// Draining is complete once claimCtx is cancelled and the poller and every in-flight
		// run has finished (or runCtx was already cancelled).
		<-claimCtx.Done()
		if parentRunCtx.Err() == nil {
			a.draining.Store(true)
			if !a.hostOnly() {
				select {
				case drainBeat <- struct{}{}:
				default:
				}
			}
		}
		runs.Wait()
		cancelRun()
	}()
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-claimCtx.Done():
		case <-runCtx.Done():
			return
		}
		if runCtx.Err() != nil {
			return
		}
		started := time.Now()
		wait := a.drainWait()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				drainTimedOut.Store(true)
				cancelRun()
				return
			case <-a.drainUpdate:
				if next := a.drainWait(); next > wait {
					wait = next
					remaining := wait - time.Since(started)
					if remaining <= 0 {
						drainTimedOut.Store(true)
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
	})

	if !a.hostOnly() {
		wg.Go(func() { runPeriodic(runCtx, memorySampleInterval, a.sampleRunMemory) })
	}
	firstHeartbeat := make(chan struct{})
	firstHeartbeatResponse := make(chan struct{})
	receivedHeartbeat := sync.OnceFunc(func() { close(firstHeartbeatResponse) })
	wg.Go(func() { a.runHeartbeatConfig(runCtx) })
	wg.Go(func() { a.runRootReports(claimCtx) })
	if a.hostL3 != nil && !a.hostOnly() {
		wg.Go(func() {
			_ = a.sendHostHeartbeat(runCtx)
			runPeriodic(runCtx, a.cfg.HeartbeatInterval, a.sendHostHeartbeat)
		})
	}
	var hostingErr error
	wg.Go(func() {
		beat := func(ctx context.Context) error {
			err := a.sendHeartbeat(ctx)
			if err == nil {
				receivedHeartbeat()
			}
			if a.hostOnly() && a.hostL3.stopErr != nil && a.hostL3.instance != "" {
				hostingErr = a.hostL3.stopErr
				cancelClaim()
			}
			return err
		}
		ticker := time.NewTicker(a.cfg.HeartbeatInterval)
		defer ticker.Stop()
		_ = beat(runCtx)
		close(firstHeartbeat)
		for {
			select {
			case <-runCtx.Done():
				return
			case <-drainBeat:
				_ = beat(runCtx)
			case <-ticker.C:
				_ = beat(runCtx)
			}
		}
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
		// Qualification can proceed after an attempt. The upgrade check
		// needs a reply before it can learn what version L0 advertises.
		select {
		case <-firstHeartbeatResponse:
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

	// Report a quiet shutdown once no earlier heartbeat can race past it (SPEC §5.1, §8.1).
	if !a.hostOnly() && a.Draining() && !drainTimedOut.Load() && parentRunCtx.Err() == nil {
		finalCtx, cancelFinal := context.WithTimeout(parentRunCtx, finalDrainHeartbeatTimeout)
		_ = a.sendHeartbeat(finalCtx)
		cancelFinal()
	}

	if hostingErr != nil {
		return hostingErr
	}
	if h := a.hostL3; h != nil && h.leaseEpoch > 0 && h.stopErr == nil && !h.handingOff {
		h.logError(h.shutdown())
	}
	if initialQualifyErr != nil {
		return initialQualifyErr
	}
	if upgraded && serviceCtx.Err() == nil {
		if !a.hostOnly() && a.cfg.Upgrader.Exec != nil {
			return a.cfg.Upgrader.replaceProcess("", true)
		}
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

func runPeriodic(ctx context.Context, interval time.Duration, run func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	runTicks(ctx, ticker.C, run)
}

func runTicks(ctx context.Context, ticks <-chan time.Time, run func(context.Context) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			_ = run(ctx)
		}
	}
}
