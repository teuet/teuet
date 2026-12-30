package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// Tests that name no machine get an idle one, whatever the host is doing.
func init() {
	CurrentMachine = func() Machine {
		return Machine{cpuSome60: new(0.0), Cores: 16, CPUSet: 16, MemoryTotal: 64 << 30, MemoryAvailable: 60 << 30}
	}
}

func TestCheckRunCapacity(t *testing.T) {
	const gib = uint64(1 << 30)
	plenty := Machine{cpuSome60: new(0.0), Cores: 16, CPUSet: 8, MemoryTotal: 32 * gib, MemoryAvailable: 20 * gib}
	lowMem := Machine{cpuSome60: new(0.0), Cores: 16, CPUSet: 8, MemoryTotal: 10 * gib, MemoryAvailable: 2 * gib} // keepFree=2GiB -> 0 room
	largeHost := Machine{cpuSome60: new(0.0), MemoryTotal: 128 * gib, MemoryAvailable: 13 * gib}

	for _, tc := range []struct {
		name       string
		in         RunCapacityInput
		wantAllow  bool
		wantMore   int
		wantLimit  RunLimitKind
		wantSubstr string
	}{
		{
			name:       "automatic with headroom",
			in:         RunCapacityInput{Configured: 0, Active: 2, Machine: plenty},
			wantAllow:  true,
			wantMore:   13,
			wantLimit:  LimitNone,
			wantSubstr: "memory (up to 15 runs at once)",
		},
		{
			name:       "given limit below cap",
			in:         RunCapacityInput{Configured: 4, Active: 2, Machine: plenty},
			wantAllow:  true,
			wantMore:   2,
			wantLimit:  LimitNone,
			wantSubstr: "given limit (up to 4 runs at once)",
		},
		{
			name:       "given limit reached",
			in:         RunCapacityInput{Configured: 2, Active: 2, Machine: plenty},
			wantAllow:  false,
			wantLimit:  LimitConfigured,
			wantSubstr: "given limit (2 runs at once)",
		},
		{
			name:       "memory short",
			in:         RunCapacityInput{Configured: 0, Active: 1, Machine: lowMem},
			wantAllow:  false,
			wantLimit:  LimitMemory,
			wantSubstr: "memory",
		},
		{
			name:       "large idle host has room for one run",
			in:         RunCapacityInput{Machine: largeHost, AllowFirstRun: true},
			wantAllow:  true,
			wantMore:   1,
			wantSubstr: "memory (up to 1 run at once; 13.0 GiB available)",
		},
		{
			name:       "large host with one active run keeps the reserve",
			in:         RunCapacityInput{Active: 1, Machine: largeHost},
			wantLimit:  LimitMemory,
			wantSubstr: "memory (1 run at once, 0 starting; 13.0 GiB available)",
		},
		{
			name:       "first run can start at exactly twice its need",
			in:         RunCapacityInput{Machine: lowMem, AllowFirstRun: true},
			wantAllow:  true,
			wantMore:   1,
			wantSubstr: "memory (up to 1 run at once; 2.0 GiB available)",
		},
		{
			name:       "idle host is short of memory",
			in:         RunCapacityInput{AllowFirstRun: true, Machine: Machine{cpuSome60: new(0.0), MemoryTotal: 8 * gib, MemoryAvailable: 3 * gib / 2}},
			wantLimit:  LimitMemory,
			wantSubstr: "1.5 GiB available",
		},
		{
			name:       "idle host needs twice the run memory even with a small reserve",
			in:         RunCapacityInput{AllowFirstRun: true, Machine: Machine{cpuSome60: new(0.0), MemoryTotal: 2 * gib, MemoryAvailable: 3 * gib / 2}},
			wantLimit:  LimitMemory,
			wantSubstr: "1.5 GiB available",
		},
		{
			name:       "pool at reserve",
			in:         RunCapacityInput{Configured: 0, Active: 0, Machine: plenty, PoolUnavailable: true},
			wantAllow:  false,
			wantLimit:  LimitPool,
			wantSubstr: "pool",
		},
		{
			name:       "runaway ceiling",
			in:         RunCapacityInput{Configured: 0, Active: MaxAutomaticRuns - 3, Shared: 3, Machine: Machine{cpuSome60: new(0.0), Cores: 64, MemoryTotal: 256 * gib, MemoryAvailable: 200 * gib}},
			wantAllow:  false,
			wantLimit:  LimitConfigured,
			wantSubstr: "runs at once",
		},
		{
			name:       "hosted L3 takes no work",
			in:         RunCapacityInput{Configured: 0, Active: 0, Machine: plenty, HostingL3: true},
			wantAllow:  false,
			wantLimit:  LimitConfigured,
			wantSubstr: "0 runs at once",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckRunCapacity(tc.in)
			if got.Allowed != tc.wantAllow || got.More != tc.wantMore || got.Limit != tc.wantLimit {
				t.Fatalf("CheckRunCapacity = %+v, want Allowed=%v More=%d Limit=%q", got, tc.wantAllow, tc.wantMore, tc.wantLimit)
			}
			if !strings.Contains(got.Reason, tc.wantSubstr) || !strings.Contains(got.Reason, " at once") {
				t.Fatalf("Reason = %q, want %q and \"at once\"", got.Reason, tc.wantSubstr)
			}
			if strings.Contains(strings.ToLower(got.Reason), "slot") {
				t.Fatalf("Reason = %q must not use the word slot", got.Reason)
			}
		})
	}
}

func TestParseMachineParsers(t *testing.T) {
	if got := parseCPUList("0-3,8,10-11"); got != 7 {
		t.Fatalf("parseCPUList = %d, want 7", got)
	}
	mem := []byte("MemTotal:       16384000 kB\nMemAvailable:    8192000 kB\n")
	total, avail := parseMemInfo(mem)
	if total != 16384000*1024 || avail != 8192000*1024 {
		t.Fatalf("parseMemInfo = (%d, %d)", total, avail)
	}
}

func TestParseNodeConfigConcurrencyModes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{name: "missing means automatic", raw: `{}`, want: 0},
		{name: "zero means automatic", raw: `{"concurrency":0}`, want: 0},
		{name: "number sets upper limit", raw: `{"concurrency":3}`, want: 3},
		{name: "negative rejected", raw: `{"concurrency":-1}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseNodeConfig([]byte(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseNodeConfig(%s) err = %v, wantErr=%v", tc.raw, err, tc.wantErr)
			}
			if err == nil && cfg.Concurrency != tc.want {
				t.Fatalf("Concurrency = %d, want %d", cfg.Concurrency, tc.want)
			}
		})
	}
}

func TestAutomaticConcurrencyMemoryAndPool(t *testing.T) {
	const gib = uint64(1 << 30)

	t.Run("automatic starts multiple runs and respects memory short", func(t *testing.T) {
		var mu sync.Mutex
		machine := Machine{cpuSome60: new(0.0), Cores: 16, CPUSet: 16, MemoryTotal: 16 * gib, MemoryAvailable: gib}
		getMachine := func() Machine {
			mu.Lock()
			defer mu.Unlock()
			return machine
		}
		repo := testRepository(t)
		started := make(chan plugin.StartRequest, 4)
		release := make(chan struct{})
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				started <- req
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd-alice": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}}}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{
			{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}}, Run: &domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}},
			{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}}, Run: &domain.Run{ID: "run-2", DossierID: ptr(domain.ID("d-2")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}},
		}}
		ag := New(Config{
			NodeID: "node-alice", HeartbeatInterval: 5 * time.Millisecond, PollInterval: 5 * time.Millisecond,
			NodeConfig: NodeConfig{
				Runtimes:  []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
				RepoRoots: map[domain.ID]string{"repo": repo},
			},
			Machine: getMachine,
		}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx, ctx) }()
		t.Cleanup(func() {
			close(release)
			cancel()
			<-done
		})

		// While memory is short, heartbeat reports memory as the limit and no run starts.
		waitUntil(t, "heartbeat reports memory limit", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.heartbeats) > 0 && strings.Contains(client.heartbeats[len(client.heartbeats)-1].Capacity.Reason, "memory")
		})
		if len(started) != 0 {
			t.Fatalf("started %d runs while memory short, want 0", len(started))
		}

		// Free up memory: both queued runs start automatically without any configured concurrency.
		mu.Lock()
		machine.MemoryAvailable = 12 * gib
		mu.Unlock()
		ag.mu.Lock()
		ag.wakePoll()
		ag.mu.Unlock()

		r1 := <-started
		r2 := <-started
		if r1.Env["GOMAXPROCS"] == "" || r2.Env["GOMAXPROCS"] == "" {
			t.Fatalf("missing GOMAXPROCS: r1=%q r2=%q", r1.Env["GOMAXPROCS"], r2.Env["GOMAXPROCS"])
		}
	})

	t.Run("pool at reserve blocks new runs", func(t *testing.T) {
		reserve := 100.0
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{
			{Leased: true, Run: &domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}},
		}}
		ag := New(Config{
			NodeID:     "node-alice",
			NodeConfig: NodeConfig{Runtimes: []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice", Reserve: &reserve}}},
			Machine: func() Machine {
				return Machine{cpuSome60: new(0.0), Cores: 8, CPUSet: 8, MemoryTotal: 16 * gib, MemoryAvailable: 12 * gib}
			},
		}, client, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
		cap, _ := ag.capacity()
		if cap.Allowed || cap.Limit != LimitPool {
			t.Fatalf("runCapacity with 100%% reserve = %+v, want LimitPool", cap)
		}
	})

	t.Run("reload switches between number and automatic in both directions", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := dir + "/" + NodeConfigName
		repo := testRepository(t)
		writeConfigFile(t, cfgPath, withRepo(`{"concurrency":1,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`, repo))

		started := make(chan domain.ID, 4)
		release := make(chan struct{})
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				started <- req.RunID
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd-alice": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}}}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{
			{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}}, Run: &domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}},
			{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}}, Run: &domain.Run{ID: "run-2", DossierID: ptr(domain.ID("d-2")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}},
			{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}}, Run: &domain.Run{ID: "run-3", DossierID: ptr(domain.ID("d-3")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}},
		}}
		ag := New(Config{
			NodeID: "node-alice", ConfigFile: cfgPath, HeartbeatInterval: 5 * time.Millisecond, PollInterval: 5 * time.Millisecond,
			NodeConfig: NodeConfig{
				Concurrency: 1,
				Runtimes:    []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
				RepoRoots:   map[domain.ID]string{"repo": repo},
			},
			Machine: func() Machine {
				return Machine{cpuSome60: new(0.0), Cores: 8, CPUSet: 8, MemoryTotal: 32 * gib, MemoryAvailable: 24 * gib}
			},
		}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx, ctx) }()
		t.Cleanup(func() {
			cancel()
			<-done
		})

		<-started // run-1 starts under concurrency=1

		// Switch 1 -> 0 (automatic): run-2 and run-3 start while run-1 is still active.
		writeConfigFile(t, cfgPath, withRepo(`{"concurrency":0,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`, repo))
		<-started
		<-started

		// Switch 0 -> 1 (number): running work finishes without being cancelled.
		writeConfigFile(t, cfgPath, withRepo(`{"concurrency":1,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`, repo))
		waitUntil(t, "reloaded back to concurrency 1", func() bool {
			ag.mu.Lock()
			defer ag.mu.Unlock()
			return ag.concurrency == 1
		})
		close(release)
		waitUntil(t, "all 3 runs finished", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.receipts) == 3
		})
	})

	t.Run("hosted L3 takes no worker runs when concurrency is 0", func(t *testing.T) {
		skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{
			{Leased: true, Run: &domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}},
		}}
		ag := New(Config{
			NodeID: "node-alice", StateDir: t.TempDir(), HeartbeatInterval: 5 * time.Millisecond, PollInterval: 5 * time.Millisecond,
			NodeConfig: NodeConfig{HostL3: &HostL3Spec{Member: "alice", Runtime: "claude"}},
		}, client, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
		ag.hostL3.brief, ag.hostL3.journal, ag.hostL3.probe = nil, nil, nil
		ag.hostL3.launchOverride = func(context.Context, string) error { return nil }
		ag.hostL3.aliveOverride = func() bool { return true }

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx, ctx) }()
		waitUntil(t, "host L3 sent heartbeat", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.heartbeats) >= 2
		})
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run = %v", err)
		}
		client.mu.Lock()
		receipts := len(client.receipts)
		client.mu.Unlock()
		if receipts != 0 {
			t.Fatalf("hosted L3 executed %d runs, want 0", receipts)
		}
	})
}

func TestLeasesRenewWhileRootScanStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const gib = uint64(1 << 30)
		started := make(chan domain.ID, 2)
		release := make(chan struct{})
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				started <- req.RunID
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd-alice": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}}}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{
			{Leased: true, Run: &domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunCoordinator, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}, Brief: "{}"},
			{Leased: true, Run: &domain.Run{ID: "run-2", DossierID: ptr(domain.ID("d-2")), Role: domain.RunCoordinator, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 2}, Brief: "{}"},
		}}
		const interval = 10 * time.Second
		var holdMachine atomic.Bool
		machineBlocked := make(chan struct{}, 1)
		releaseMachine := make(chan struct{})
		machine := func() Machine {
			if holdMachine.Load() {
				select {
				case machineBlocked <- struct{}{}:
				default:
				}
				<-releaseMachine
			}
			return Machine{cpuSome60: new(0.0), Cores: 2, CPUSet: 2, MemoryTotal: 16 * gib, MemoryAvailable: 12 * gib}
		}
		ag := New(Config{
			NodeID: "node-alice", HeartbeatInterval: interval, PollInterval: time.Second,
			NodeConfig: NodeConfig{Concurrency: 2, Runtimes: []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}}},
			Machine:    machine,
		}, client, host, nil, nil, nil, wallClock{}).(*agent)
		scans := 0
		releaseScan := make(chan struct{}, 1)
		scanStopped := make(chan struct{})
		ag.inspectRootUsage = func(ctx context.Context, _ ...string) RootReport {
			scans++
			select {
			case <-releaseScan:
				return RootReport{Bytes: map[string]int64{"runs": 5}}
			case <-ctx.Done():
				close(scanStopped)
				return RootReport{}
			}
		}
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		claimCtx, stopClaim := context.WithCancel(ctx)
		defer stopClaim()
		done := make(chan struct{})
		var runErr error
		go func() {
			defer close(done)
			runErr = ag.Run(claimCtx, ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()

		<-started
		<-started
		synctest.Wait()
		if scans != 1 {
			t.Fatalf("started %d scans, want one", scans)
		}

		// Model the ledger deadline using the last successful heartbeat before each expiry.
		checkRenewals := func(after time.Time, wantRoots bool) {
			t.Helper()
			expiry := after.Add(dispatch.LeaseTTL)
			count := 0
			for _, hb := range client.heartbeatSnapshot() {
				if !hb.NodeNow.After(after) {
					continue
				}
				if !hb.NodeNow.Before(expiry) || len(hb.Leases) != 2 ||
					hb.Leases[0].RunID != "run-1" || hb.Leases[0].LeaseEpoch != 1 ||
					hb.Leases[1].RunID != "run-2" || hb.Leases[1].LeaseEpoch != 2 {
					t.Fatalf("missed renewal before %s: %+v", expiry, hb)
				}
				expiry = hb.NodeNow.Add(dispatch.LeaseTTL)
				count++
				if wantRoots {
					if roots, ok := hb.Roots.(*RootReport); !ok || roots.Bytes["runs"] != 5 {
						t.Fatalf("last finished report = %+v", hb.Roots)
					}
				} else if hb.Roots != nil {
					t.Fatalf("reported an unfinished measurement: %+v", hb.Roots)
				}
			}
			if want := int(time.Since(after) / interval); count != want || !time.Now().Before(expiry) {
				t.Fatalf("renewed both runs %d times, want %d by %s", count, want, expiry)
			}
		}

		before := time.Now()
		time.Sleep(rootReportInterval + 3*interval)
		synctest.Wait()
		checkRenewals(before, false)
		body, err := json.Marshal(client.lastHeartbeat())
		if err != nil || strings.Contains(string(body), `"roots"`) {
			t.Fatalf("initial heartbeat should omit roots: %s (%v)", body, err)
		}
		if scans != 1 {
			t.Fatalf("started %d scans while the first was blocked", scans)
		}

		// Finish the first scan and let the second block. The first result stays visible.
		releaseScan <- struct{}{}
		synctest.Wait()
		holdMachine.Store(true)
		defer func() {
			if holdMachine.Load() {
				close(releaseMachine)
			}
		}()
		before = time.Now()
		time.Sleep(rootReportInterval + 3*interval)
		synctest.Wait()
		checkRenewals(before, true)
		if len(machineBlocked) == 0 {
			t.Fatal("the lease poller did not reach the blocked machine sample")
		}
		if scans != 2 {
			t.Fatalf("started %d scans, want one refresh", scans)
		}

		stopClaim()
		synctest.Wait()
		select {
		case <-scanStopped:
		default:
			t.Fatal("scan still running while the node drains")
		}
		holdMachine.Store(false)
		close(releaseMachine)
		close(release)
		<-done
		if runErr != nil {
			t.Fatalf("Run = %v", runErr)
		}
		if got := len(client.receipts); got != 2 {
			t.Fatalf("finished %d runs, want two", got)
		}
	})
}

// modelRun is a queued run that waits for a model and needs no repository.
func modelRun(id domain.ID) kernel.PullLeaseResult {
	return kernel.PullLeaseResult{Leased: true, Brief: "{}", Run: &domain.Run{
		ID: id, DossierID: ptr("item-" + id), Role: domain.RunCoordinator, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1,
	}}
}

// roomForOne has 4.25 of 16 GiB available: one more run fits above the free reserve.
func roomForOne() Machine {
	return Machine{cpuSome60: new(0.0), Cores: 8, MemoryTotal: 16 << 30, MemoryAvailable: 17 << 28}
}

// aliceNode is a qualified node with one runtime and one pool.
func aliceNode(t *testing.T, cfg Config, client KernelClient, rt *fakeRuntime) *agent {
	t.Helper()
	cfg.NodeID, cfg.HeartbeatInterval, cfg.PollInterval, cfg.ProbeInterval = "node-alice", 10*time.Second, time.Second, time.Hour
	cfg.Stderr = &syncBuffer{}
	if cfg.Runtimes == nil {
		cfg.Runtimes = []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}}
	}
	rt.probeResp = plugin.ProbeResponse{OK: true}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd-alice": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}}}
	ag := New(cfg, client, host, nil, nil, nil, nil).(*agent)
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	return ag
}

// runNode runs ag in the synctest bubble and returns the func that stops it.
func runNode(t *testing.T, ag *agent) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	return func() {
		t.Helper()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	}
}

func (c *fakeKernelClient) heartbeatSnapshot() []kernel.HeartbeatRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.heartbeats)
}

func (c *fakeKernelClient) lastHeartbeat() kernel.HeartbeatRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heartbeats[len(c.heartbeats)-1]
}

// TestStartingRunStaysCharged keeps the memory reading unchanged, as it is while a started run has
// not allocated yet: the room for one run admits one until the model answers or the run ends.
func TestStartingRunStaysCharged(t *testing.T) {
	for name, next := range map[string]func(func(plugin.Event) error) error{
		"model answers": func(emit func(plugin.Event) error) error { return emit(plugin.Event{Progress: "reading"}) },
		"launch fails":  func(func(plugin.Event) error) error { return errors.New("no such program") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, proceed := make(chan domain.ID, 2), make(chan struct{})
				client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{modelRun("run-1"), modelRun("run-2")}}
				ag := aliceNode(t, Config{Machine: roomForOne}, client, &fakeRuntime{
					startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
						if err := emit(plugin.Event{SessionID: "session"}); err != nil {
							return err
						}
						started <- req.RunID
						select {
						case <-proceed:
						case <-ctx.Done():
							return ctx.Err()
						}
						if err := next(emit); err != nil {
							return err
						}
						<-ctx.Done()
						return ctx.Err()
					},
				})
				stop := runNode(t, ag)
				defer stop()
				time.Sleep(time.Minute)
				synctest.Wait()
				if len(started) != 1 {
					t.Fatalf("%d runs started with memory for one", len(started))
				}
				if got := client.lastHeartbeat().Capacity.Reason; !strings.HasPrefix(got, "memory") {
					t.Fatalf("reported limit = %q, want memory", got)
				}
				proceed <- struct{}{}
				time.Sleep(time.Minute)
				synctest.Wait()
				if len(started) != 2 {
					t.Fatalf("%d runs started after the charge ended, want 2", len(started))
				}
			})
		})
	}
	t.Run("nothing queued", func(t *testing.T) {
		ag := aliceNode(t, Config{Machine: roomForOne}, &fakeKernelClient{}, &fakeRuntime{})
		for range 2 {
			if worked, err := ag.RunOnce(t.Context()); worked || err != nil {
				t.Fatalf("RunOnce = %v, %v", worked, err)
			}
		}
		if got, _ := ag.capacity(); !got.Allowed {
			t.Fatalf("an empty pull kept its charge: %+v", got)
		}
	})
}

func TestRunOnceNeedsMemoryForAModelRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{modelRun("run-1")}}
		ag := aliceNode(t, Config{Machine: func() Machine {
			return Machine{cpuSome60: new(0.0), Cores: 8, MemoryTotal: 8 << 30, MemoryAvailable: 3 << 29}
		}}, client, &fakeRuntime{})
		worked, err := ag.RunUntilLeased(t.Context(), time.Minute, nil)
		var full *RunCapacityError
		if worked || !errors.As(err, &full) || full.Limit != LimitMemory || len(client.pulls) != 1 {
			t.Fatalf("RunUntilLeased = %v, %v with %d runs queued; want the memory limit and the run still queued", worked, err, len(client.pulls))
		}

		// A verifier run waits for no model.
		client.pulls = append(client.pulls, verifierRunPull(t, "verify-1"))
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || client.receipts[0].RunID != "verify-1" {
			t.Fatalf("RunOnce = %v, %v with receipts %+v, want the verifier run", worked, err, client.receipts)
		}
	})
}

// probeLedger answers a probe with the pool state L0 would store.
type probeLedger struct {
	*fakeKernelClient
	pool domain.PoolSnapshot
}

func (c *probeLedger) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	if _, err := c.fakeKernelClient.ReportProbe(ctx, req); err != nil {
		return domain.PoolSnapshot{}, err
	}
	c.pool = broker.New(nil).ClassifyProbe(c.pool, broker.ProbeInput{
		PoolID: req.PoolID, OK: req.OK, ErrorClass: req.ErrorClass, RetryAt: req.RetryAt, At: time.Now(),
		RemainingUnits: req.RemainingUnits, CapacityUnits: req.CapacityUnits, RemainingPercent: req.RemainingPercent,
		QuotaUnavailable: req.QuotaUnavailable, QuotaWindow: req.QuotaWindow,
	}).Snapshot
	return c.pool, nil
}

// TestPoolGateFollowsDispatch reaches both closed states of the only pool through its probe.
func TestPoolGateFollowsDispatch(t *testing.T) {
	setup := func(t *testing.T, spec RuntimeSpec, resp plugin.ProbeResponse) (*probeLedger, chan domain.ID, func()) {
		started := make(chan domain.ID, 1)
		client := &probeLedger{fakeKernelClient: &fakeKernelClient{pulls: []kernel.PullLeaseResult{modelRun("run-1")}}}
		rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
			started <- req.RunID
			return nil
		}}
		spec.Name, spec.Command, spec.PoolID = "alice", "cmd-alice", "pool-alice"
		ag := aliceNode(t, Config{NodeConfig: NodeConfig{Runtimes: []RuntimeSpec{spec}}}, client, rt)
		rt.probeResp = resp
		if err := ag.probePool(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		return client, started, runNode(t, ag)
	}
	closed := func(t *testing.T, client *probeLedger, started chan domain.ID) {
		t.Helper()
		synctest.Wait()
		if got := client.lastHeartbeat().Capacity.Reason; len(started) != 0 || !strings.HasPrefix(got, "pool") {
			t.Fatalf("%d runs started, reported limit %q; want none and the pool", len(started), got)
		}
	}
	t.Run("credential failure recovers after RetryAt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, started, stop := setup(t, RuntimeSpec{}, plugin.ProbeResponse{
				Error: &plugin.RuntimeError{Class: plugin.ErrorAuth, Message: "expired", RetryAt: ptr(time.Now().Add(2 * time.Minute))},
			})
			defer stop()
			time.Sleep(time.Minute)
			closed(t, client, started)
			client.mu.Lock()
			probes := len(client.probes)
			client.mu.Unlock()
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			client.mu.Lock()
			newProbes := len(client.probes) - probes
			client.mu.Unlock()
			if len(started) != 1 || newProbes != 0 {
				t.Fatalf("after RetryAt %d runs started with %d new probes, want 1 and 0", len(started), newProbes)
			}
		})
	})
	t.Run("reading at the reserve", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, started, stop := setup(t, RuntimeSpec{Reserve: ptr(20.0)}, plugin.ProbeResponse{OK: true, RemainingPercent: ptr(20.0)})
			defer stop()
			time.Sleep(time.Minute)
			closed(t, client, started)
		})
	})
}

// stalledHost holds the qualification of cmd-bob until release closes.
type stalledHost struct {
	*fakeHost
	release chan struct{}
}

func (h *stalledHost) QualifyRuntime(ctx context.Context, rt plugin.Runtime, req plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	if rt == h.runtimes["cmd-bob"] {
		select {
		case <-h.release:
		case <-ctx.Done():
			return plugin.ProbeSuiteResult{}, ctx.Err()
		}
	}
	return h.fakeHost.QualifyRuntime(ctx, rt, req)
}

func TestLeasesRenewWhileAReloadQualifies(t *testing.T) {
	const alice, bob = `{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}`, `{"name":"bob","command":"cmd-bob","pool_id":"pool-bob"}`
	for _, name := range []string{"qualified", "shut down"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), NodeConfigName)
			writeConfigFile(t, path, `{"concurrency":1,"runtimes":[`+alice+`]}`)
			synctest.Test(t, func(t *testing.T) {
				client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{modelRun("run-1"), modelRun("run-2")}}
				ag := aliceNode(t, Config{ConfigFile: path, Concurrency: 1}, client, &fakeRuntime{
					startHandler: func(ctx context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
						<-ctx.Done()
						return ctx.Err()
					},
				})
				host := &stalledHost{fakeHost: ag.host.(*fakeHost), release: make(chan struct{})}
				host.runtimes["cmd-bob"] = &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
				host.qualifyRes["cmd-bob"] = plugin.ProbeSuiteResult{Passed: true}
				ag.host = host
				stop := runNode(t, ag)
				defer stop()
				time.Sleep(15 * time.Second)
				synctest.Wait()
				if got := client.lastHeartbeat(); len(got.Leases) != 2 || got.Capacity.More != 1 {
					t.Fatalf("at concurrency 1: %d coordinator leases, limit %q", len(got.Leases), got.Capacity.Reason)
				}

				writeConfigFile(t, path, `{"runtimes":[`+alice+`,`+bob+`]}`)
				time.Sleep(dispatch.LeaseTTL + 30*time.Second)
				synctest.Wait()
				beats := client.heartbeatSnapshot()
				if want := int((dispatch.LeaseTTL + 30*time.Second) / (10 * time.Second)); len(beats) < want {
					t.Fatalf("%d heartbeats, want at least %d", len(beats), want)
				}
				last := beats[len(beats)-1]
				if len(last.Leases) != 2 || !strings.HasPrefix(last.Capacity.Reason, "automatic (") || !slices.Equal(last.Runtimes, []string{"alice", "bob"}) {
					t.Fatalf("while bob qualifies: %d leases, limit %q, runtimes %v", len(last.Leases), last.Capacity.Reason, last.Runtimes)
				}
				// The pool of bob opens before the switch. Until then no run may start on it.
				if !slices.Equal(last.Capacity.Checking, []string{"bob"}) {
					t.Fatalf("while bob qualifies: checking %v, want bob", last.Capacity.Checking)
				}
				// L0 retires a pool that a heartbeat leaves out, and its first probe comes before the switch.
				if !slices.Equal(last.PoolIDs, []domain.ID{"pool-alice", "pool-bob"}) {
					t.Fatalf("while bob qualifies: pools %v, want the joining one too", last.PoolIDs)
				}
				if name == "shut down" {
					return // stop must end the qualification
				}
				close(host.release)
				time.Sleep(20 * time.Second)
				synctest.Wait()
				if last := client.lastHeartbeat(); !slices.Equal(last.Runtimes, []string{"alice", "bob"}) || len(last.Capacity.Checking) != 0 || len(last.Leases) != 2 {
					t.Fatalf("after the qualification: runtimes %v, checking %v, %d leases", last.Runtimes, last.Capacity.Checking, len(last.Leases))
				}
			})
		})
	}
}

func TestRunMemoryCapacityOnBusyNode(t *testing.T) {
	const gib = MemoryPerRun
	clock := &fixedClock{at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	machine := Machine{cpuSome60: new(0.0), Cores: 32, MemoryTotal: 125 * gib, MemoryAvailable: 41 * gib,
		runMemory: func(marks []string) (map[string]uint64, error) {
			samples := make(map[string]uint64, len(marks))
			for _, mark := range marks {
				samples[mark] = 8_500_000_000 / 14
			}
			return samples, nil
		}}
	a := &agent{cfg: Config{Machine: func() Machine { return machine }}, clock: clock,
		memoryEstimates: map[domain.ID]map[domain.RunRole]uint64{"": {
			domain.RunWorker:   344 * gib / 100,
			domain.RunReviewer: 227 * gib / 100,
			domain.RunVerifier: 218 * gib / 100,
		}}}
	for i := range 14 {
		role := domain.RunWorker
		switch i {
		case 11, 12:
			role = domain.RunReviewer
		case 13:
			role = domain.RunVerifier
		}
		id := domain.ID(fmt.Sprintf("run-%d", i))
		t.Cleanup(a.countRun(domain.Run{ID: id, Role: role}))
		a.markRunMemory(id, string(id))
	}
	a.capacity()
	clock.at = clock.at.Add(10 * time.Minute)
	got, _ := a.capacity()
	if got.More < 7 {
		t.Fatalf("41 GiB available with 14 runs using 8.5 GB: %+v, want room for seven more workers", got)
	}
	a.activeVerifiers += 2
	if withChecks, _ := a.capacity(); withChecks.More != got.More {
		t.Fatalf("parallel commands changed worker room from %d to %d", got.More, withChecks.More)
	}
	machine.MemoryAvailable = gib + gib/2
	if short, room := a.capacity(); short.Allowed || short.Limit != LimitMemory || room.ModelRoom(domain.RunReviewer) != 0 || room.Verifiers != 0 {
		t.Fatalf("room with 1.5 GiB available = %+v, want no starts", room)
	}
	machine.MemoryAvailable = 41 * gib
	for i := range 11 {
		id := domain.ID(fmt.Sprintf("starting-%d", i))
		t.Cleanup(a.countRun(domain.Run{ID: id, Role: domain.RunWorker}))
	}
	if starting, _ := a.capacity(); starting.Allowed || starting.Limit != LimitMemory {
		t.Fatalf("room with eleven more workers starting = %+v, want no worker starts", starting)
	}
}

func TestWriterAndCheckMemoryThreshold(t *testing.T) {
	const gib = MemoryPerRun
	for _, tc := range []struct {
		name                     string
		available, worker, check uint64
		idle                     bool
		wantWorkers, wantChecks  int
	}{
		{name: "below shared threshold", available: 7*gib - 1, worker: 4 * gib, check: 2 * gib},
		{name: "at shared threshold", available: 7 * gib, worker: 4 * gib, check: 2 * gib, wantWorkers: 1, wantChecks: 1},
		{name: "idle exception", available: 2 * gib, worker: 4 * gib, check: 2 * gib, idle: true, wantWorkers: 1, wantChecks: 1},
		{name: "no estimates", available: 4 * gib, wantWorkers: 2, wantChecks: 2},
		{name: "checks only", available: 6 * gib, check: 2 * gib, wantWorkers: 4, wantChecks: 1},
		{name: "writers only", available: 10 * gib, worker: 4 * gib, wantWorkers: 1, wantChecks: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machine := Machine{Cores: 16, MemoryTotal: 32 * gib, MemoryAvailable: tc.available,
				cpuSome60: new(0.0), runMemory: func([]string) (map[string]uint64, error) { return nil, nil }}
			a := &agent{cfg: Config{Machine: func() Machine { return machine }}}
			estimates := map[domain.RunRole]uint64{}
			if tc.worker > 0 {
				estimates[domain.RunWorker] = tc.worker
			}
			if tc.check > 0 {
				estimates[domain.RunVerifier] = tc.check
			}
			a.memoryEstimates = map[domain.ID]map[domain.RunRole]uint64{"": estimates}
			if !tc.idle {
				defer a.countRun(domain.Run{ID: "review", Role: domain.RunReviewer})() // Reserves 1 GiB.
			}
			_, room := a.capacity()
			if room.More != tc.wantWorkers || room.Verifiers != tc.wantChecks {
				t.Fatalf("room = %d writers and %d checks, want %d and %d", room.More, room.Verifiers, tc.wantWorkers, tc.wantChecks)
			}
		})
	}
}

func TestWriterLeasesWhenCheckFinishes(t *testing.T) {
	const gib = MemoryPerRun
	writer := modelRun("waiting-writer")
	writer.Run.Role = domain.RunWorker
	check := kernel.PullLeaseResult{Leased: true, Run: &domain.Run{ID: "waiting-check", Role: domain.RunVerifier}}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{writer, check}}
	machine := Machine{Cores: 16, MemoryTotal: 32 * gib, MemoryAvailable: 7*gib - 1,
		cpuSome60: new(0.0), runMemory: func([]string) (map[string]uint64, error) { return nil, nil }}
	a := aliceNode(t, Config{Machine: func() Machine { return machine }}, client, &fakeRuntime{})
	a.memoryEstimates = map[domain.ID]map[domain.RunRole]uint64{"": {
		domain.RunWorker: 4 * gib, domain.RunVerifier: 2 * gib,
	}}
	defer a.countRun(domain.Run{ID: "review", Role: domain.RunReviewer})()
	finishCheck := a.countRun(domain.Run{ID: "running-check", Role: domain.RunVerifier})
	claim := func() kernel.PullLeaseResult {
		t.Helper()
		_, pull, done, err := a.claimRun(t.Context(), t.Context(), "", nil)
		if done != nil {
			t.Cleanup(done)
		}
		if err != nil {
			t.Fatal(err)
		}
		return pull
	}
	before := claim()
	finishCheck()
	machine.MemoryAvailable = 7 * gib
	if before.Leased {
		t.Errorf("leased %s while the running check still held its reservation", before.Run.ID)
	}
	after := claim()
	if !after.Leased {
		t.Fatal("no lease after the check finished")
	}
	if after.Run.ID != writer.Run.ID {
		t.Fatalf("leased %s after the check finished, want %s", after.Run.ID, writer.Run.ID)
	}
}

func TestRunMemoryCapacity(t *testing.T) {
	const gib = MemoryPerRun
	clock := &fixedClock{at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	var memoryErr error
	var use uint64
	machine := Machine{cpuSome60: new(0.0), Cores: 32, MemoryTotal: 20 * gib, MemoryAvailable: 13 * gib,
		runMemory: func(marks []string) (map[string]uint64, error) {
			samples := map[string]uint64{}
			for _, mark := range marks {
				samples[mark] = use
			}
			return samples, memoryErr
		}}
	a := &agent{cfg: Config{Machine: func() Machine { return machine }}, clock: clock}
	a.memoryEstimates = map[domain.ID]map[domain.RunRole]uint64{"": {
		domain.RunWorker: 4 * gib, domain.RunReviewer: 2 * gib, domain.RunVerifier: 6 * gib,
	}}
	_, room := a.capacity()
	if room.More != 1 || room.ModelRoom(domain.RunReviewer) != 5 || room.Verifiers != 1 {
		t.Fatalf("room with learned estimates = %+v", room)
	}
	for _, want := range []string{"worker 4.00 GiB", "review 2.00 GiB", "check 6.00 GiB", "recent process tree peaks"} {
		if !strings.Contains(room.Memory, want) {
			t.Fatalf("memory report %q lacks %q", room.Memory, want)
		}
	}

	run := domain.Run{ID: "growing", Role: domain.RunWorker}
	finish := a.countRun(run)
	a.markRunMemory(run.ID, "growing-mark")
	a.settleRun(run.ID)
	use = gib
	machine.MemoryAvailable = 10 * gib // The worker still reserves 3 GiB, and admission keeps 6 GiB free for a check.
	_, room = a.capacity()
	if room.More != 0 || room.ModelRoom(domain.RunReviewer) != 2 || room.Verifiers != 0 {
		t.Fatalf("room while worker starts = %+v", room)
	}
	clock.at = clock.at.Add(runMemoryWindow)
	_, room = a.capacity()
	if room.More != 1 {
		t.Fatalf("room after the startup estimate expires = %+v, want one worker", room)
	}
	use = 5 * gib
	machine.MemoryAvailable = 6 * gib
	_, room = a.capacity()
	if room.More != 0 || room.ModelRoom(domain.RunReviewer) != 2 {
		t.Fatalf("room immediately after use rises = %+v", room)
	}
	use = gib
	machine.MemoryAvailable = 10 * gib
	clock.at = clock.at.Add(runMemoryWindow - time.Second)
	_, room = a.capacity()
	if room.More != 0 {
		t.Fatalf("room before the peak expires = %+v, want no worker starts", room)
	}
	clock.at = clock.at.Add(time.Second)
	_, room = a.capacity()
	if room.More != 1 {
		t.Fatalf("room after the peak expires = %+v, want one worker", room)
	}
	machine.MemoryAvailable = 6 * gib
	memoryErr = errors.New("cannot read process PSS")
	_, room = a.capacity()
	if room.More != 2 || room.Verifiers != 2 || !strings.Contains(room.Memory, "cannot read process PSS") {
		t.Fatalf("room and reason on measurement failure = %+v", room)
	}
	memoryErr = nil
	finish()

	_, room = a.capacity()
	if room.More != 1 || room.Verifiers != 1 {
		t.Fatalf("idle node should admit one run on the previous memory rule: %+v", room)
	}
	a.memoryEstimates = nil
	_, room = a.capacity()
	if room.More != 5 || !strings.Contains(room.Memory, "no recent samples") {
		t.Fatalf("room with no ledger estimates = %+v", room)
	}
}

func TestRunOnceSamplesMemoryBetweenPullAndReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var use atomic.Uint64
		sampled := make(chan struct{}, 1)
		started, finish := make(chan struct{}), make(chan struct{})
		pull := modelRun("run-1")
		pull.Run.Role = domain.RunReviewer
		pull.Run.DossierID = nil
		pull.Run.TriggerKind = domain.RuleReviewKind("example")
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
		a := aliceNode(t, Config{Machine: func() Machine {
			machine := roomForOne()
			machine.runMemory = func(marks []string) (map[string]uint64, error) {
				if len(marks) == 0 {
					return nil, nil
				}
				select {
				case sampled <- struct{}{}:
				default:
				}
				return map[string]uint64{marks[0]: use.Load()}, nil
			}
			return machine
		}}, client, &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
			close(started)
			<-finish
			return nil
		}})
		done := make(chan error, 1)
		go func() {
			_, err := a.RunOnce(t.Context())
			done <- err
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("RunOnce returned before starting the reviewer: %v, receipts %+v", err, client.receipts)
		}
		use.Store(4 * MemoryPerRun)
		time.Sleep(memorySampleInterval)
		synctest.Wait()
		select {
		case <-sampled:
		default:
			t.Error("no process memory sample while the run was active")
		}
		close(finish)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 || client.receipts[0].ProcessUsage == nil ||
			client.receipts[0].ProcessUsage.PeakBytes == nil || *client.receipts[0].ProcessUsage.PeakBytes != 4*MemoryPerRun {
			t.Fatalf("completed run peak missing from receipt: %+v", client.receipts)
		}
	})
}

func TestRunMemoryReserveIgnoresMachineSize(t *testing.T) {
	const gib = MemoryPerRun
	large := Machine{cpuSome60: new(0.0), Cores: 32, MemoryTotal: 128 * gib, MemoryAvailable: 13 * gib}
	// On a 128 GiB host with 13 GiB available, 20% of total (25.6 GiB) would block
	// concurrent runs, but measured estimates derive the reserve from run need.
	got := CheckRunCapacity(RunCapacityInput{
		Machine: large, ExpectedMemory: 4 * gib, AllowFirstRun: true,
	})
	if !got.Allowed || got.More != 2 {
		t.Fatalf("128 GiB host with 13 GiB available and 4 GiB need = %+v, want Allowed=true More=2", got)
	}
	// Once one worker is granted (4 GiB reserved, none allocated yet), one more still fits.
	got = CheckRunCapacity(RunCapacityInput{
		Active: 1, Machine: large, ExpectedMemory: 4 * gib, UnallocatedMemory: 4 * gib,
	})
	if !got.Allowed || got.More != 1 {
		t.Fatalf("128 GiB host with 1 active worker (4 GiB reserved) = %+v, want Allowed=true More=1", got)
	}
	// A machine that is really short starts none.
	short := Machine{cpuSome60: new(0.0), Cores: 32, MemoryTotal: 128 * gib, MemoryAvailable: gib + gib/2}
	got = CheckRunCapacity(RunCapacityInput{
		Machine: short, ExpectedMemory: 4 * gib, AllowFirstRun: true,
	})
	if got.Allowed || got.More != 0 || got.Limit != LimitMemory {
		t.Fatalf("short host with 1.5 GiB available = %+v, want Allowed=false More=0 Limit=memory", got)
	}
}

type memoryPullClient struct {
	fakeKernelClient
	requests []kernel.PullLeaseRequest
}

func (c *memoryPullClient) PullLease(_ context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	c.requests = append(c.requests, req)
	if req.WantMemory {
		return kernel.PullLeaseResult{Memory: map[domain.ID]map[domain.RunRole]uint64{
			"": {domain.RunVerifier: 6 * MemoryPerRun}, "repo-1": {domain.RunVerifier: 32 * MemoryPerRun},
		}}, nil
	}
	return kernel.PullLeaseResult{}, nil
}

func TestRestartUsesLedgerMemoryBeforeFirstPull(t *testing.T) {
	client := &memoryPullClient{}
	machine := Machine{cpuSome60: new(0.0), Cores: 32, MemoryTotal: 16 * MemoryPerRun, MemoryAvailable: 13 * MemoryPerRun,
		runMemory: func([]string) (map[string]uint64, error) { return nil, nil }}
	a := aliceNode(t, Config{
		Machine: func() Machine { return machine },
		ReadNamedResources: func() map[string]domain.NamedResourceStatus {
			return map[string]domain.NamedResourceStatus{"compile": {Total: 1, Held: 1, Waiting: []domain.ID{"waiting"}}}
		},
	}, client, &fakeRuntime{})
	if worked, err := a.RunOnce(t.Context()); worked || err != nil {
		t.Fatalf("RunOnce = %v, %v; want an empty queue", worked, err)
	}
	if len(client.heartbeats) != 0 || len(client.requests) != 2 || !client.requests[0].WantMemory || client.requests[1].WantMemory {
		t.Fatalf("want a memory exchange followed by one ordinary lease pull, got %+v", client.requests)
	}
	room := client.requests[1].Capacity
	if resource := room.NamedResources["compile"]; resource.Total != 1 || resource.Held != 1 || !slices.Equal(resource.Waiting, []domain.ID{"waiting"}) {
		t.Fatalf("first ordinary pull resource = %+v, want one occupied place and one waiter", resource)
	}
	if room.Verifiers != 1 || !strings.Contains(room.Memory, "check 6.00 GiB (recent process tree peaks)") {
		t.Fatalf("first ordinary pull capacity = %+v, want one verifier from the ledger estimate", room)
	}
	if scoped := room.ByRepo["repo-1"]; scoped.Verifiers != 1 || !strings.Contains(scoped.Memory, "check 32.00 GiB") {
		t.Fatalf("room for repository = %+v, want one verifier even above total memory", scoped)
	}
}

func TestAdmissionFollowsMachineAndWriterLimit(t *testing.T) {
	const gib = MemoryPerRun
	machine := Machine{Cores: 16, MemoryTotal: 64 * gib, MemoryAvailable: 17 * gib,
		cpuSome60: new(0.0), memoryFull60: new(0.0),
		runMemory: func([]string) (map[string]uint64, error) { return nil, nil }}
	a := New(Config{Machine: func() Machine { return machine }}, nil, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
	a.memoryEstimates = map[domain.ID]map[domain.RunRole]uint64{"": {
		domain.RunWorker: 4 * gib, domain.RunVerifier: 3 * gib,
	}}

	t.Run("automatic checks follow memory", func(t *testing.T) {
		_, room := a.capacity()
		if room.More != 3 || room.Verifiers != 4 {
			t.Fatalf("room = %d workers and %d verifiers, want 3 and 4", room.More, room.Verifiers)
		}
		run := domain.Run{ID: "check", Role: domain.RunVerifier}
		defer a.countRun(run)()
		if _, room := a.capacity(); room.Verifiers != 3 {
			t.Fatalf("room with unmeasured verifier = %d, want 3", room.Verifiers)
		}
		if width := a.admitChecks(4, 0, true, run); width != 4 {
			t.Fatalf("parallel check width = %d, want 4", width)
		}
		if _, room := a.capacity(); room.Verifiers != 3 || room.More != 2 {
			t.Fatalf("room while parallel checks start = %+v, want unchanged reservation (3 verifiers, 2 workers)", room)
		}
		for range 3 {
			a.releaseCheckSlot()
		}
	})
	t.Run("pressure unavailable", func(t *testing.T) {
		machine.cpuSome60 = nil
		defer func() { machine.cpuSome60 = new(0.0) }()
		_, room := a.capacity()
		if room.More != 2 || room.Verifiers != 2 || !strings.Contains(room.Reason, "safe default") {
			t.Fatalf("fallback capacity = %+v", room)
		}
	})
	t.Run("limits count their own runs", func(t *testing.T) {
		a.concurrency, a.verifierConfigured = 1, 1
		defer a.countRun(domain.Run{ID: "review", Role: domain.RunReviewer})()
		defer a.countRun(domain.Run{ID: "audit", Role: domain.RunAuditor})()
		defer a.countRun(domain.Run{ID: "check", Role: domain.RunVerifier})()
		_, room := a.capacity()
		if room.More != 1 || room.Verifiers != 0 {
			t.Fatalf("room = %d workers and %d verifiers, want 1 and 0", room.More, room.Verifiers)
		}
		defer a.countRun(domain.Run{ID: "writer", Role: domain.RunWorker})()
		c, room := a.capacity()
		if c.Limit != LimitConfigured || room.More != 0 || room.ModelRoom(domain.RunCoordinator) == 0 {
			t.Fatalf("room at writer limit = %+v", room)
		}
	})
}

func TestCheckRunMemoryReservedOnce(t *testing.T) {
	const gib = MemoryPerRun
	clock := &fixedClock{at: baseTime}
	var use uint64
	cpuSome, memFull := 0.0, 0.0
	machine := Machine{
		Cores: 16, MemoryTotal: 64 * gib, MemoryAvailable: 24 * gib,
		cpuSome60: &cpuSome, memoryFull60: &memFull,
		runMemory: func(marks []string) (map[string]uint64, error) {
			samples := make(map[string]uint64, len(marks))
			for _, mark := range marks {
				samples[mark] = use
			}
			return samples, nil
		},
	}
	a := New(Config{Machine: func() Machine { return machine }}, nil, nil, nil, nil, nil, clock).(*agent)
	a.memoryEstimates = map[domain.ID]map[domain.RunRole]uint64{"": {
		domain.RunWorker: 4 * gib, domain.RunVerifier: 6 * gib,
	}}

	t.Run("three commands reserve earlier tree peak once", func(t *testing.T) {
		run := domain.Run{ID: "check-peak", Role: domain.RunVerifier}
		defer a.countRun(run)()
		a.capacity()
		if width := a.admitChecks(3, 0, true, run); width != 3 {
			t.Fatalf("parallel check width = %d, want 3", width)
		}
		defer func() {
			for range 2 {
				a.releaseCheckSlot()
			}
		}()
		_, reserved, _ := a.memoryCapacity(machine, "")
		if reserved != 6*gib {
			t.Fatalf("reserved for 3 parallel commands = %d GiB, want 6 GiB", reserved/gib)
		}
		if _, room := a.capacity(); room.More != 3 {
			t.Fatalf("writer room while 3 commands run = %d, want 3", room.More)
		}
	})

	t.Run("real use above estimate governs reservation", func(t *testing.T) {
		run := domain.Run{ID: "check-above", Role: domain.RunVerifier}
		defer a.countRun(run)()
		a.markRunMemory(run.ID, "check-above-mark")
		a.capacity()
		if width := a.admitChecks(3, 0, true, run); width != 3 {
			t.Fatalf("parallel check width = %d, want 3", width)
		}
		defer func() {
			for range 2 {
				a.releaseCheckSlot()
			}
		}()
		use = 8 * gib
		a.readRunMemory(machine.runMemory)
		_, reserved, _ := a.memoryCapacity(machine, "")
		if reserved != 0 {
			t.Fatalf("reserved at 8 GiB current use = %d GiB, want 0 (8 GiB already in host memory)", reserved/gib)
		}
		use = 3 * gib
		clock.at = clock.at.Add(time.Minute)
		a.readRunMemory(machine.runMemory)
		_, reserved, _ = a.memoryCapacity(machine, "")
		if reserved != 5*gib {
			t.Fatalf("reserved after 8 GiB peak drops to 3 GiB = %d GiB, want 5 GiB", reserved/gib)
		}
		use = 0
	})

	t.Run("no samples uses default once", func(t *testing.T) {
		prev := a.memoryEstimates
		a.memoryEstimates = nil
		defer func() { a.memoryEstimates = prev }()
		run := domain.Run{ID: "check-default", Role: domain.RunVerifier}
		defer a.countRun(run)()
		a.capacity()
		if width := a.admitChecks(3, 0, true, run); width != 3 {
			t.Fatalf("parallel check width = %d, want 3", width)
		}
		defer func() {
			for range 2 {
				a.releaseCheckSlot()
			}
		}()
		_, reserved, _ := a.memoryCapacity(machine, "")
		if reserved != gib {
			t.Fatalf("reserved without samples = %d GiB, want 1 GiB", reserved/gib)
		}
	})

	t.Run("extra commands still obey check places and pressure", func(t *testing.T) {
		run := domain.Run{ID: "check-gates", Role: domain.RunVerifier}
		defer a.countRun(run)()
		a.verifierConfigured = 2
		defer func() { a.verifierConfigured = 0 }()
		a.capacity()
		if width := a.admitChecks(3, 0, true, run); width != 2 {
			t.Fatalf("width with 2 check places = %d, want 2", width)
		}
		a.releaseCheckSlot()

		cpuSome = maxSomeCPUPressure + 1
		if width := a.admitChecks(3, 0, true, run); width != 1 {
			t.Fatalf("width under CPU pressure = %d, want 1", width)
		}
		cpuSome = 0

		memFull = maxFullMemoryPressure + 1
		if width := a.admitChecks(3, 0, true, run); width != 1 {
			t.Fatalf("width under memory pressure = %d, want 1", width)
		}
		memFull = 0
	})
}
