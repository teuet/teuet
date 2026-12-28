package nodeagent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

// blockingQualifyHost wraps fakeHost so a test can pause one runtime's
// qualification on a channel and observe heartbeats and lease pulls before it finishes.
type blockingQualifyHost struct {
	*fakeHost
	blockRT plugin.Runtime
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *blockingQualifyHost) QualifyRuntime(ctx context.Context, rt plugin.Runtime, req plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	if h.blockRT == nil || rt == h.blockRT {
		h.once.Do(func() {
			if h.started != nil {
				close(h.started)
			}
		})
		select {
		case <-h.release:
		case <-ctx.Done():
			return plugin.ProbeSuiteResult{}, ctx.Err()
		}
	}
	return h.fakeHost.QualifyRuntime(ctx, rt, req)
}

// queuedRoleClient serves queued runs within the reported capacity
// and notifies channels as heartbeats, pulls, and receipts arrive.
type queuedRoleClient struct {
	*fakeKernelClient
	queue       []kernel.PullLeaseResult
	heartbeatCh chan kernel.HeartbeatRequest
	pullCh      chan kernel.PullLeaseRequest
	receiptCh   chan kernel.RunReceipt
}

func (c *queuedRoleClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := c.fakeKernelClient.Heartbeat(ctx, req)
	if err == nil && c.heartbeatCh != nil {
		select {
		case c.heartbeatCh <- req:
		default:
		}
	}
	return res, err
}

func (c *queuedRoleClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	if c.pullCh != nil {
		select {
		case c.pullCh <- req:
		default:
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, item := range c.queue {
		if !item.Leased || item.Run == nil {
			continue
		}
		if !canStart(req, item.Run) {
			continue
		}
		c.queue = append(c.queue[:i], c.queue[i+1:]...)
		return item, nil
	}
	return kernel.PullLeaseResult{}, nil
}

func (c *queuedRoleClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	run, err := c.fakeKernelClient.RecordReceipt(ctx, req)
	if err == nil && c.receiptCh != nil {
		select {
		case c.receiptCh <- req:
		default:
		}
	}
	return run, err
}

func waitChan[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
		var zero T
		return zero
	}
}

// TestHeartbeatBeforeQualification verifies that Run sends its first heartbeat with
// configured runtimes before qualification completes, leases verifier runs (and no
// model runs) while qualification is blocked, starts model work once qualification
// passes, and handles a runtime that fails its check.
func TestHeartbeatBeforeQualification(t *testing.T) {
	t.Run("passing runtime", func(t *testing.T) {
		workerStarted := make(chan domain.ID, 1)
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				workerStarted <- req.RunID
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		qualifyStarted := make(chan struct{})
		releaseQualify := make(chan struct{})
		host := &blockingQualifyHost{
			fakeHost: &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd-alice": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}},
			},
			blockRT: rt,
			started: qualifyStarted,
			release: releaseQualify,
		}
		workerRun := domain.Run{
			ID: "run-worker-alice", DossierID: ptr(domain.ID("d-alice")),
			Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice",
			WorktreePath: t.TempDir(), LeaseEpoch: 1,
		}
		verifierRun := domain.Run{
			ID: "run-verifier-alice", DossierID: ptr(domain.ID("d-alice")),
			Role: domain.RunVerifier, WorktreePath: t.TempDir(), LeaseEpoch: 1,
		}
		client := &queuedRoleClient{
			fakeKernelClient: &fakeKernelClient{},
			queue: []kernel.PullLeaseResult{
				{Leased: true, Run: &workerRun, RepoIDs: []domain.ID{"repo"}, Brief: "worker brief"},
				{Leased: true, Run: &verifierRun, Brief: `{"checks":[{"id":"chk-1","kind":"probe","command":"true","required":true}]}`},
			},
			heartbeatCh: make(chan kernel.HeartbeatRequest, 8),
			receiptCh:   make(chan kernel.RunReceipt, 8),
		}
		verifier := &fakeVerifier{results: map[domain.ID]plugin.VerifyResult{
			"chk-1": {Result: domain.VerificationPass},
		}}
		ag := New(Config{
			NodeID: "node-alice", Concurrency: 1, Stderr: io.Discard,
			HeartbeatInterval: 50 * time.Millisecond, PollInterval: 5 * time.Millisecond,
			Runtimes: []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
		}, client, host, nil, nil, verifier, fixedClock{baseTime})

		claimCtx, cancelClaim := context.WithCancel(t.Context())
		runCtx, cancelRun := context.WithCancel(t.Context())
		t.Cleanup(cancelRun)
		done := make(chan error, 1)
		go func() { done <- ag.Run(claimCtx, runCtx) }()

		// Heartbeat arrives before qualification ends, carrying the configured runtime.
		hb := waitChan(t, client.heartbeatCh, "first heartbeat")
		if !slices.Equal(hb.Runtimes, []string{"alice"}) || !slices.Equal(hb.PoolIDs, []domain.ID{"pool-alice"}) {
			t.Fatalf("first heartbeat = runtimes %v pools %v, want [alice] [pool-alice]", hb.Runtimes, hb.PoolIDs)
		}
		if hb.Capacity == nil || !slices.Equal(hb.Capacity.Checking, []string{"alice"}) {
			t.Fatalf("first heartbeat capacity = %+v, want alice in its first check", hb.Capacity)
		}
		waitChan(t, qualifyStarted, "qualification start")

		// While qualification is still blocked, the verifier run is leased and completes,
		// and the queued model run is NOT leased.
		rcpt := waitChan(t, client.receiptCh, "verifier receipt")
		if rcpt.RunID != verifierRun.ID || rcpt.Outcome != domain.RunSucceeded {
			t.Fatalf("first receipt = %+v, want succeeded verifier %s", rcpt, verifierRun.ID)
		}
		select {
		case id := <-workerStarted:
			t.Fatalf("model run %s started before qualification completed", id)
		default:
		}
		if got := ag.QualifiedRuntimes(); len(got) != 0 {
			t.Fatalf("QualifiedRuntimes() while blocked = %v, want empty", got)
		}

		// Finish qualification: model work now starts and completes.
		close(releaseQualify)
		if id := waitChan(t, workerStarted, "worker run start"); id != workerRun.ID {
			t.Fatalf("started worker run = %s, want %s", id, workerRun.ID)
		}
		rcpt = waitChan(t, client.receiptCh, "worker receipt")
		if rcpt.RunID != workerRun.ID || rcpt.Outcome != domain.RunSucceeded {
			t.Fatalf("worker receipt = %+v, want succeeded %s", rcpt, workerRun.ID)
		}

		cancelClaim()
		if err := waitChan(t, done, "Run exit"); err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	})

	t.Run("failing runtime", func(t *testing.T) {
		badRT := &fakeRuntime{probeResp: plugin.ProbeResponse{
			OK:    false,
			Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "RESOURCE_EXHAUSTED"},
		}}
		qualifyStarted := make(chan struct{})
		releaseQualify := make(chan struct{})
		host := &blockingQualifyHost{
			fakeHost: &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd-bob": badRT},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-bob": {Passed: false, FailureReason: "quota exhausted"}},
			},
			blockRT: badRT,
			started: qualifyStarted,
			release: releaseQualify,
		}
		workerRun := domain.Run{
			ID: "run-worker-bob", DossierID: ptr(domain.ID("d-bob")),
			Role: domain.RunWorker, Runtime: "bob", PoolID: "pool-bob",
			WorktreePath: t.TempDir(), LeaseEpoch: 1,
		}
		client := &queuedRoleClient{
			fakeKernelClient: &fakeKernelClient{},
			queue:            []kernel.PullLeaseResult{{Leased: true, Run: &workerRun, RepoIDs: []domain.ID{"repo"}, Brief: "worker brief"}},
			heartbeatCh:      make(chan kernel.HeartbeatRequest, 8),
		}
		ag := New(Config{
			NodeID: "node-bob", Concurrency: 1,
			HeartbeatInterval: 50 * time.Millisecond, PollInterval: 5 * time.Millisecond,
			Runtimes: []RuntimeSpec{{Name: "bob", Command: "cmd-bob", PoolID: "pool-bob"}},
		}, client, host, nil, nil, nil, fixedClock{baseTime})

		claimCtx, cancelClaim := context.WithCancel(t.Context())
		runCtx, cancelRun := context.WithCancel(t.Context())
		t.Cleanup(cancelClaim)
		t.Cleanup(cancelRun)
		done := make(chan error, 1)
		go func() { done <- ag.Run(claimCtx, runCtx) }()

		hb := waitChan(t, client.heartbeatCh, "first heartbeat")
		if !slices.Equal(hb.Runtimes, []string{"bob"}) {
			t.Fatalf("first heartbeat runtimes = %v, want [bob]", hb.Runtimes)
		}
		waitChan(t, qualifyStarted, "qualification start")

		// Release the failing check: node exits with the qualification error (same as today
		// when no runtime qualifies), never leasing the model run, and reports a failed probe
		// plus a heartbeat omitting bob.
		close(releaseQualify)
		err := waitChan(t, done, "Run exit on failed qualification")
		if err == nil {
			t.Fatal("Run returned nil when no runtime qualified, want error")
		}
		if len(ag.QualifiedRuntimes()) != 0 {
			t.Fatalf("QualifiedRuntimes() = %v, want empty", ag.QualifiedRuntimes())
		}
		if len(badRT.startReqs) != 0 {
			t.Fatalf("failing runtime started %d runs, want 0", len(badRT.startReqs))
		}
		client.mu.Lock()
		probes := slices.Clone(client.probes)
		hbs := slices.Clone(client.heartbeats)
		client.mu.Unlock()
		if len(probes) != 1 || probes[0].OK || probes[0].PoolID != "pool-bob" {
			t.Fatalf("probes = %+v, want one failed probe for pool-bob", probes)
		}
		if last := hbs[len(hbs)-1]; len(last.Runtimes) != 0 {
			t.Fatalf("final heartbeat runtimes = %v, want empty after bob failed", last.Runtimes)
		}
	})

	t.Run("mixed runtimes keep running and retry failed", func(t *testing.T) {
		workerStarted := make(chan domain.ID, 1)
		goodRT := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				workerStarted <- req.RunID
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		workerRun := domain.Run{
			ID: "run-worker-alice", DossierID: ptr(domain.ID("d-alice")),
			Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice",
			WorktreePath: t.TempDir(), LeaseEpoch: 1,
		}
		badRT := &fakeRuntime{probeResp: plugin.ProbeResponse{
			OK:    false,
			Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "RESOURCE_EXHAUSTED"},
		}}
		qualifyStarted := make(chan struct{})
		releaseQualify := make(chan struct{})
		host := &blockingQualifyHost{
			fakeHost: &fakeHost{
				runtimes: map[string]*fakeRuntime{"cmd-alice": goodRT, "cmd-bob": badRT},
				qualifyRes: map[string]plugin.ProbeSuiteResult{
					"cmd-alice": {Passed: true},
					"cmd-bob":   {Passed: false, FailureReason: "quota exhausted"},
				},
			},
			blockRT: badRT,
			started: qualifyStarted,
			release: releaseQualify,
		}
		client := &queuedRoleClient{
			fakeKernelClient: &fakeKernelClient{},
			queue:            []kernel.PullLeaseResult{{Leased: true, Run: &workerRun, RepoIDs: []domain.ID{"repo"}, Brief: "worker brief"}},
			heartbeatCh:      make(chan kernel.HeartbeatRequest, 16),
		}
		clock := &mutableClock{at: baseTime}
		ag := New(Config{
			NodeID: "node-alice", Concurrency: 1, Stderr: io.Discard,
			HeartbeatInterval: 50 * time.Millisecond, PollInterval: 5 * time.Millisecond,
			Runtimes: []RuntimeSpec{
				{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"},
				{Name: "bob", Command: "cmd-bob", PoolID: "pool-bob"},
			},
		}, client, host, nil, nil, nil, clock).(*agent)

		claimCtx, cancelClaim := context.WithCancel(t.Context())
		runCtx, cancelRun := context.WithCancel(t.Context())
		t.Cleanup(cancelRun)
		done := make(chan error, 1)
		go func() { done <- ag.Run(claimCtx, runCtx) }()

		hb := waitChan(t, client.heartbeatCh, "first heartbeat")
		if !slices.Equal(hb.Runtimes, []string{"alice", "bob"}) {
			t.Fatalf("first heartbeat runtimes = %v, want [alice bob]", hb.Runtimes)
		}
		waitChan(t, qualifyStarted, "bob qualification start")
		// Alice passed and takes model work while bob's check is still blocked.
		if id := waitChan(t, workerStarted, "alice run start"); id != workerRun.ID {
			t.Fatalf("started run = %s, want %s", id, workerRun.ID)
		}
		if got := ag.QualifiedRuntimes(); !slices.Equal(got, []string{"alice"}) {
			t.Fatalf("QualifiedRuntimes() while bob is checked = %v, want [alice]", got)
		}
		close(releaseQualify)

		// Wait until a heartbeat arrives omitting bob (only alice remains).
		deadline := time.Now().Add(10 * time.Second)
		for {
			nextHB := waitChan(t, client.heartbeatCh, "post-qualification heartbeat")
			if slices.Equal(nextHB.Runtimes, []string{"alice"}) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("last heartbeat runtimes = %v, want [alice]", nextHB.Runtimes)
			}
		}

		// Bob is scheduled for background retry and rejoins when requalified.
		clock.Advance(defaultRequalifyBackoff)
		if err := ag.requalifyFailed(t.Context()); err != nil {
			t.Fatalf("requalifyFailed: %v", err)
		}
		if got := ag.QualifiedRuntimes(); !slices.Equal(got, []string{"alice", "bob"}) {
			t.Fatalf("QualifiedRuntimes() after retry = %v, want [alice bob]", got)
		}

		cancelClaim()
		if err := waitChan(t, done, "Run exit"); err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	})
}

type rollingRestartClient struct {
	directLedgerClient
	firstHeartbeat  chan struct{}
	resumeHeartbeat chan struct{}
}

func (c *rollingRestartClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	select {
	case <-c.firstHeartbeat:
		select {
		case <-c.resumeHeartbeat:
		case <-ctx.Done():
			return kernel.HeartbeatResult{}, ctx.Err()
		}
	default:
		res, err := c.directLedgerClient.Heartbeat(ctx, req)
		if err == nil {
			close(c.firstHeartbeat)
		}
		return res, err
	}
	return c.directLedgerClient.Heartbeat(ctx, req)
}

// TestRollingRestartHeartbeatBeforeQualification verifies that during a rolling
// restart the new process heartbeats before qualification finishes without retiring
// or marking the old process's pools unavailable, and without taking model work
// away from the old process while checking its runtimes.
func TestRollingRestartHeartbeatBeforeQualification(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	check(err)
	t.Cleanup(func() { _ = db.Close() })

	clock := wallClock{}
	ids := &atomicIDs{}
	svc := kernel.New(db, clock, ids, kernel.Config{}, nil, work.New(ids))

	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	nodeActor := domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode}

	repoDir := testRepository(t)
	repo, err := svc.RegisterRepository(ctx, alice, repoDir)
	check(err)
	_, err = svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{
		ID: nodeActor.ID, Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("alice-token")),
		AcceptFrom: []domain.ID{alice.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"alice"},
	})
	check(err)

	obj, err := svc.CreateObjective(ctx, alice, "Rolling restart", 1)
	check(err)
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Keep working during qualification")
	check(err)

	stateDir := t.TempDir()
	wtDir := t.TempDir()
	casDir := t.TempDir()
	client := directLedgerClient{fakeKernelClient: &fakeKernelClient{}, svc: svc, node: nodeActor}
	oldClient := &rollingRestartClient{
		directLedgerClient: client,
		firstHeartbeat:     make(chan struct{}),
		resumeHeartbeat:    make(chan struct{}),
	}
	spec := RuntimeSpec{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice", Models: []string{"m-1"}}

	oldDoneCh := make(chan domain.ID, 1)
	var oldCommitted atomic.Bool
	oldRT := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if oldCommitted.CompareAndSwap(false, true) {
				if err := os.WriteFile(filepath.Join(req.CWD, "alice.txt"), []byte("alice\n"), 0o600); err != nil {
					return err
				}
				testGit(t, req.CWD, "add", "alice.txt")
				testGit(t, req.CWD, "commit", "-m", "alice change")
				oldDoneCh <- req.RunID
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	oldHost := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd-alice": oldRT},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}},
	}
	oldAg := New(Config{
		NodeID: nodeActor.ID, StateDir: stateDir, CASRoot: casDir,
		Machine: roomForOne, Concurrency: 1, HeartbeatInterval: 20 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		Runtimes: []RuntimeSpec{spec}, RepoRoots: map[domain.ID]string{repo.ID: repoDir},
	}, oldClient, oldHost, NewGitWorktreeManager(wtDir), nil, nil, clock).(*agent)
	check(oldAg.Qualify(ctx))
	oldAg.capacity()

	oldClaimCtx, cancelOldClaim := context.WithCancel(ctx)
	oldRunCtx, cancelOldRun := context.WithCancel(ctx)
	t.Cleanup(cancelOldRun)
	oldStopped := make(chan error, 1)
	go func() { oldStopped <- oldAg.Run(oldClaimCtx, oldRunCtx) }()
	// Leave the old process free to pull while its next heartbeat is delayed.
	waitChan(t, oldClient.firstHeartbeat, "old process heartbeat")

	// Start the new process WITHOUT calling Qualify first, with its check blocked.
	newQualifyStarted := make(chan struct{})
	releaseNewQualify := make(chan struct{})
	newRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	newHost := &blockingQualifyHost{
		fakeHost: &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd-alice": newRT},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}},
		},
		blockRT: newRT,
		started: newQualifyStarted,
		release: releaseNewQualify,
	}
	newAg := New(Config{
		NodeID: nodeActor.ID, StateDir: stateDir, CASRoot: casDir,
		Machine: roomForOne, Concurrency: 1, HeartbeatInterval: 20 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		Runtimes: []RuntimeSpec{spec}, RepoRoots: map[domain.ID]string{repo.ID: repoDir},
	}, client, newHost, NewGitWorktreeManager(wtDir), nil, nil, clock).(*agent)

	newClaimCtx, cancelNewClaim := context.WithCancel(ctx)
	newRunCtx, cancelNewRun := context.WithCancel(ctx)
	t.Cleanup(cancelNewRun)
	newStopped := make(chan error, 1)
	go func() { newStopped <- newAg.Run(newClaimCtx, newRunCtx) }()

	// Wait until the new process has heartbeated and entered its blocked qualification.
	waitChan(t, newQualifyStarted, "new process qualification start")
	check(newAg.sendHeartbeat(ctx))
	var pool domain.PoolSnapshot
	check(db.View(ctx, func(r store.Reader) error {
		var err error
		pool, err = r.Pool(ctx, spec.PoolID)
		return err
	}))
	if pool.Unavailable != "" {
		t.Fatalf("pool unavailable = %q after new process heartbeat, want available", pool.Unavailable)
	}

	// Queue a model item while the new process is still checking its runtime:
	// the old process must take and finish it, and the new process must not start any model run.
	dAlice, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID:        kr.ID,
		Owner:       alice.ID,
		Intent:      domain.IntentDraft{Goal: "Work while new process qualifies"},
		RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"alice.txt"}}},
	})
	check(err)
	check(svc.Sweep(ctx))

	select {
	case <-oldDoneCh:
		close(oldClient.resumeHeartbeat)
	case <-time.After(10 * time.Second):
		check(db.View(ctx, func(r store.Reader) error {
			d, err := r.Dossier(ctx, dAlice.ID)
			if err != nil {
				return err
			}
			pool, err := r.Pool(ctx, spec.PoolID)
			if err != nil {
				return err
			}
			hb, err := r.NodeHeartbeat(ctx, nodeActor.ID)
			if err != nil {
				return err
			}
			t.Logf("ledger dossier state=%s wait=%s pool=%+v", d.State, d.WaitingOn, pool)
			t.Logf("ledger heartbeat instance=%s superseded=%s capacity=%+v", hb.Instance, hb.SupersededInstance, hb.Capacity)
			return nil
		}))
		for _, ag := range []*agent{oldAg, newAg} {
			ag.mu.Lock()
			_, room := ag.capacityLocked()
			ag.mu.Unlock()
			t.Logf("process instance=%s capacity=%+v", ag.instance, room)
		}
		t.Fatal("timed out waiting for old process to execute item while new process qualifies")
	}
	if len(newRT.startReqs) != 0 {
		t.Fatalf("new process started %d model runs before qualification finished", len(newRT.startReqs))
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := svc.Dossier(ctx, dAlice.ID)
		check(err)
		if got.Delivery != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("alice's delivery was not recorded while new process qualified")
		}
		time.Sleep(5 * time.Millisecond)
	}

	close(releaseNewQualify)
	cancelOldClaim()
	cancelNewClaim()
	check(waitChan(t, oldStopped, "old process stop"))
	check(waitChan(t, newStopped, "new process stop"))
}

// checkingClient notes which runtimes are still checked when a probe report arrives.
type checkingClient struct {
	*fakeKernelClient
	agent    *agent
	atReport [][]string
}

func (c *checkingClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	_, room := c.agent.capacity()
	c.atReport = append(c.atReport, room.Checking)
	return c.fakeKernelClient.ReportProbe(ctx, req)
}

// L0 must not see a check as ended before the report that opens the pool.
func TestFirstCheckEndsWithItsReport(t *testing.T) {
	client := &checkingClient{fakeKernelClient: &fakeKernelClient{}}
	ag := New(Config{NodeID: "node-alice", Stderr: io.Discard, Runtimes: []RuntimeSpec{
		{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}, {Name: "bob", Command: "cmd-bob", PoolID: "pool-bob"},
	}}, client, &fakeHost{
		runtimes: map[string]*fakeRuntime{
			"cmd-alice": {probeResp: plugin.ProbeResponse{OK: true}}, "cmd-bob": {probeResp: plugin.ProbeResponse{OK: true}},
		},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}, "cmd-bob": {FailureReason: "no session"}},
	}, nil, nil, nil, fixedClock{baseTime}).(*agent)
	client.agent = ag
	_ = ag.Qualify(t.Context()) // bob fails on purpose
	if len(client.atReport) != 2 || !slices.Equal(client.atReport[0], []string{"alice", "bob"}) || !slices.Equal(client.atReport[1], []string{"bob"}) {
		t.Fatalf("checking at the reports = %v, want [[alice bob] [bob]]", client.atReport)
	}
	if _, room := ag.capacity(); len(room.Checking) != 0 {
		t.Fatalf("checking after both checks = %v, want none", room.Checking)
	}
}
