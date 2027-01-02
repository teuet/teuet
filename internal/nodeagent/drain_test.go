package nodeagent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"github.com/teuet/teuet/internal/work"
)

// countingPullClient counts PullLease calls so a test can assert the node stopped
// claiming new leases, on top of a fakeKernelClient's existing behavior.
type countingPullClient struct {
	*fakeKernelClient
	pulls atomic.Int64
}

func (c *countingPullClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	c.pulls.Add(1)
	return c.fakeKernelClient.PullLease(ctx, req)
}

func TestDrainStopsPullAfterCapacitySample(t *testing.T) {
	claimCtx, drain := context.WithCancel(t.Context())
	client := &countingPullClient{fakeKernelClient: &fakeKernelClient{}}
	ag := New(Config{NodeID: "node-1", Machine: func() Machine {
		drain()
		return Machine{Cores: 8}
	}}, client, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
	ag.pollLeases(claimCtx, t.Context(), nil)
	if got := client.pulls.Load(); got != 0 {
		t.Fatalf("PullLease called %d times after drain started during capacity sampling", got)
	}
}

// TestNodeDrainFinishesInFlightRun verifies that the leased run succeeds and Run
// returns nil once draining completes (SPEC §8.1).
func TestNodeDrainFinishesInFlightRun(t *testing.T) {
	run := domain.Run{ID: "run-1", Role: domain.RunWorker, Runtime: "fake", WorktreePath: t.TempDir(), LeaseEpoch: 1}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}}},
	}

	started := make(chan struct{})
	release := make(chan struct{})
	rt := &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}

	ag := New(Config{
		NodeID: "node-1", Concurrency: 1, HeartbeatInterval: 5 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
	}, client, host, nil, nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	claimCtx, cancelClaim := context.WithCancel(t.Context())
	runCtx, cancelRun := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- ag.Run(claimCtx, runCtx)
	}()
	t.Cleanup(func() { cancelClaim(); cancelRun(); <-done })

	select {
	case <-started:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for the run to start")
	}

	cancelClaim()

	select {
	case <-done:
		t.Fatal("Run returned before its in-flight run finished")
	default:
	}

	close(release) // let the in-flight run finish

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil after a clean drain", err)
		}
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for Run to return after the in-flight run finished")
	}

	client.mu.Lock()
	receipts := client.receipts
	client.mu.Unlock()
	if len(receipts) != 1 || receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v, want one succeeded receipt for the in-flight run", receipts)
	}
}

// TestDrainFinishesRunningCheckAndLeavesWaitingOne drains a node with one verifier slot and the
// default limit: the running check may take as long as the longest measured run, and the check
// that waits for the slot is never leased, so another node can take it (SPEC §8.1).
func TestDrainFinishesRunningCheckAndLeavesWaitingOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newPerRunGate("v-alice", "v-bob")
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{gatedVerifierPull(t, "v-alice"), gatedVerifierPull(t, "v-bob")}}
		ag := New(Config{NodeID: "node-alice", Concurrency: 1, VerifierConcurrency: 1},
			client, nil, nil, nil, &gatedVerifier{gate: gate}, wallClock{})
		claimCtx, drain := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(claimCtx, t.Context()) }()
		<-gate.started

		drain()
		time.Sleep(70 * time.Minute)
		synctest.Wait()
		if gate.activeCount() != 1 {
			t.Fatal("the running check was cancelled before the drain limit")
		}
		gate.release("v-alice")
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 || client.receipts[0].RunID != "v-alice" || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipts = %+v, want v-alice succeeded", client.receipts)
		}
		if len(client.pulls) != 1 || client.pulls[0].Run.ID != "v-bob" {
			t.Fatalf("queued = %+v, want v-bob not leased", client.pulls)
		}
	})
}

type directLedgerClient struct {
	*fakeKernelClient
	svc  kernel.Service
	node domain.Principal
}

func (c directLedgerClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	return c.svc.PullLease(ctx, c.node, req)
}

func (c directLedgerClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	return c.svc.Heartbeat(ctx, c.node, req)
}

func (c directLedgerClient) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	return c.svc.LiveMessages(ctx, c.node, req)
}

func (c directLedgerClient) SyncNodeDeclaration(ctx context.Context, req kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	return c.svc.SyncNodeDeclaration(ctx, c.node, req)
}

func (c directLedgerClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	return c.svc.ReportProbe(ctx, c.node, req)
}

func (c directLedgerClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	return c.svc.RecordReceipt(ctx, c.node, req)
}

func (c directLedgerClient) TerminalDossiers(ctx context.Context, ids []domain.ID) ([]domain.ID, error) {
	var terminal []domain.ID
	for _, id := range ids {
		if d, err := c.svc.Dossier(ctx, id); err == nil && domain.TerminalState(d.State) {
			terminal = append(terminal, id)
		}
	}
	return terminal, nil
}

type atomicIDs struct{ next atomic.Int64 }

func (ids *atomicIDs) NewID() domain.ID {
	return domain.ID(fmt.Sprintf("id-%d", ids.next.Add(1)))
}

// drainLedger is a ledger with one node of alice and one repository.
type drainLedger struct {
	t       *testing.T
	db      store.Database
	clock   domain.Clock
	svc     kernel.Service
	client  directLedgerClient
	alice   domain.Principal
	kr      domain.ID
	repo    domain.ID
	repoDir string
}

func newDrainLedger(t *testing.T, start time.Time) drainLedger {
	ctx, ids := t.Context(), &atomicIDs{}
	l := drainLedger{t: t, db: openTestLedger(t), clock: newAnchoredClock(start), repoDir: testRepository(t),
		alice: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}}
	l.svc = kernel.New(l.db, l.clock, ids, kernel.Config{}, nil, work.New(ids))
	l.client = directLedgerClient{&fakeKernelClient{}, l.svc, domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode}}
	repo, err := l.svc.RegisterRepository(ctx, l.alice, l.repoDir)
	l.check(err)
	l.repo = repo.ID
	_, err = l.svc.RegisterNode(ctx, l.alice, kernel.RegisterNodeRequest{
		ID: l.client.node.ID, Owner: l.alice.ID, TokenHash: domain.SHA256Hex([]byte("alice-token")),
		AcceptFrom: []domain.ID{l.alice.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"fake"},
	})
	l.check(err)
	obj, err := l.svc.CreateObjective(ctx, l.alice, "Rolling restart", 1)
	l.check(err)
	kr, err := l.svc.CreateKeyResult(ctx, l.alice, obj.ID, "Zero idle gap")
	l.check(err)
	l.kr = kr.ID
	return l
}

func (l drainLedger) check(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
}

func (l drainLedger) item(goal, path string) domain.Dossier {
	l.t.Helper()
	d, err := l.svc.CreateDossier(l.t.Context(), l.alice, domain.DossierDraft{
		KRID: l.kr, Owner: l.alice.ID, Intent: domain.IntentDraft{Goal: goal},
		RepoTargets: []domain.RepoTarget{{RepoID: l.repo, PathsHint: []string{path}}},
	})
	l.check(err)
	return d
}

// process is a qualified process of the node whose runs all go to handler.
func (l drainLedger) process(cfg Config, worktrees string, handler func(context.Context, plugin.StartRequest, func(plugin.Event) error) error) *agent {
	l.t.Helper()
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": {probeResp: plugin.ProbeResponse{OK: true}, startHandler: handler}},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	cfg.NodeID, cfg.RepoRoots = l.client.node.ID, map[domain.ID]string{l.repo: l.repoDir}
	cfg.Runtimes = []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-alice", Models: []string{"m-1"}}}
	ag := New(cfg, l.client, host, NewGitWorktreeManager(worktrees), nil, nil, l.clock).(*agent)
	l.check(ag.Qualify(l.t.Context()))
	return ag
}

func commitFile(ctx context.Context, dir, name string) error {
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o600); err != nil {
		return err
	}
	if _, err := runTestGit(ctx, dir, "add", name); err != nil {
		return err
	}
	_, err := runTestGit(ctx, dir, "commit", "-m", "add "+name)
	return err
}

// TestAuditOfTheDayRunsBeforeTheWorker forces the order in which a rolling restart once stood still.
// On this day the audit sample draws alice's item, so the process that is about to drain first runs
// an audit, which never has a checkout, and takes alice's work beside it. A handler that then ends the
// goroutine of the audit leaves its lease open: the two leases fill both places of the new process.
func TestAuditOfTheDayRunsBeforeTheWorker(t *testing.T) {
	l := newDrainLedger(t, time.Date(2026, time.December, 30, 0, 13, 0, 0, time.UTC))
	ctx := t.Context()
	l.item("Long run for alice", "alice.txt")

	started, endAudit, release := make(chan plugin.StartRequest, 1), make(chan struct{}), make(chan struct{})
	old := l.process(Config{StateDir: t.TempDir(), CASRoot: t.TempDir(), Concurrency: 1}, t.TempDir(),
		func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			started <- req
			if req.Env["TEUET_RUN_ROLE"] == string(domain.RunAuditor) {
				<-endAudit
				runtime.Goexit() // as t.Fatal does
			}
			<-release
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		})
	l.check(old.sendHeartbeat(ctx))
	l.check(l.svc.Sweep(ctx))
	runOnce := func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = old.RunOnce(ctx)
		}()
		return done
	}
	auditDone := runOnce()
	audit := <-started
	workerDone := runOnce()
	defer func() { close(release); <-workerDone }()
	deadline := time.Now().Add(testcmd.WaitTimeout)
	for workerLeased := false; !workerLeased; time.Sleep(5 * time.Millisecond) {
		l.check(l.db.View(ctx, func(r store.Reader) error {
			runs, err := r.ActiveRuns(ctx)
			workerLeased = slices.ContainsFunc(runs, func(r domain.Run) bool { return r.Role == domain.RunWorker && r.NodeID != "" })
			return err
		}))
		if time.Now().After(deadline) {
			close(endAudit)
			t.Fatal("alice's work was not leased beside the audit")
		}
	}
	noCheckout := checkCheckout(ctx, audit.CWD)
	close(endAudit)
	if role := audit.Env["TEUET_RUN_ROLE"]; role != string(domain.RunAuditor) || noCheckout == nil {
		t.Fatalf("first run = %s in %s, want an audit without a checkout", role, audit.CWD)
	}
	<-auditDone
	worker := <-started
	l.check(checkCheckout(ctx, worker.CWD))

	bob := l.item("Second run for bob", "bob.txt")
	l.check(l.svc.Sweep(ctx))
	pull := func() kernel.PullLeaseResult {
		res, err := l.client.PullLease(ctx, kernel.PullLeaseRequest{NodeID: l.client.node.ID, Capacity: &domain.NodeCapacity{More: 2}})
		l.check(err)
		return res
	}
	if res := pull(); res.Leased {
		t.Fatalf("leased %+v beside the open audit", res.Run)
	}
	_, err := l.client.RecordReceipt(ctx, kernel.RunReceipt{RunID: audit.RunID, LeaseEpoch: 1, Outcome: domain.RunFailed, ErrorClass: string(plugin.ErrorFailure)})
	l.check(err)
	if res := pull(); !res.Leased || *res.Run.DossierID != bob.ID {
		t.Fatalf("leased %+v after the audit ended, want bob's run", res.Run)
	}
}

// TestNewProcessWorksWhileOldDrains runs two agents of one node against one ledger:
// the old one finishes a long run and delivers it while the new one starts first,
// takes another run, and finishes it without waiting for the old one to drain.
func TestNewProcessWorksWhileOldDrains(t *testing.T) {
	ctx := t.Context()
	l := newDrainLedger(t, liveClockStart)
	db, svc, check := l.db, l.svc, l.check
	dAlice := l.item("Long run for alice", "alice.txt")

	stateDir := t.TempDir()
	wtDir := t.TempDir()
	casDir := t.TempDir()

	oldStarted := make(chan domain.ID, 1)
	releaseOld := make(chan struct{})
	oldAg := l.process(Config{
		StateDir: stateDir, CASRoot: casDir,
		Concurrency: 1, HeartbeatInterval: 10 * time.Millisecond, PollInterval: 5 * time.Millisecond,
	}, wtDir,
		func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := commitFile(ctx, req.CWD, "alice.txt"); err != nil {
				return err
			}
			oldStarted <- req.RunID
			select {
			case <-releaseOld:
			case <-ctx.Done():
				return ctx.Err()
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		})
	check(svc.Sweep(ctx))

	oldClaimCtx, cancelOldClaim := context.WithCancel(ctx)
	oldRunCtx, cancelOldRun := context.WithCancel(ctx)
	oldDone := make(chan error, 1)
	go func() {
		defer close(oldDone)
		oldDone <- oldAg.Run(oldClaimCtx, oldRunCtx)
	}()
	t.Cleanup(func() {
		cancelOldClaim()
		cancelOldRun()
		<-oldDone
	})

	var oldRunID domain.ID
	select {
	case oldRunID = <-oldStarted:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for old agent to start long run")
	}

	// Queue a second dossier for bob before starting the new process.
	dBob := l.item("Second run for bob", "bob.txt")
	check(svc.Sweep(ctx))

	newFinished := make(chan domain.ID, 1)
	var newCommitted atomic.Bool
	newAg := l.process(Config{
		StateDir: stateDir, CASRoot: casDir,
		Concurrency: 2, HeartbeatInterval: 20 * time.Millisecond, PollInterval: 5 * time.Millisecond,
	}, wtDir,
		func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if newCommitted.CompareAndSwap(false, true) {
				if err := commitFile(ctx, req.CWD, "bob.txt"); err != nil {
					return err
				}
				newFinished <- req.RunID
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		})

	// Start the new process FIRST, then immediately send drain (SIGTERM) to the old one.
	newClaimCtx, cancelNewClaim := context.WithCancel(ctx)
	newRunCtx, cancelNewRun := context.WithCancel(ctx)
	newDone := make(chan error, 1)
	go func() {
		defer close(newDone)
		newDone <- newAg.Run(newClaimCtx, newRunCtx)
	}()
	t.Cleanup(func() {
		cancelNewClaim()
		cancelNewRun()
		<-newDone
	})

	cancelOldClaim()

	// Wait until the new process has reported its heartbeat and become current.
	deadline := time.Now().Add(testcmd.WaitTimeout)
	for {
		var inst string
		_ = db.View(ctx, func(r store.Reader) error {
			if hb, err := r.NodeHeartbeat(ctx, l.client.node.ID); err == nil {
				inst = hb.Instance
			}
			return nil
		})
		if inst == newAg.instance {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("new agent never became current instance (got %q, want %q)", inst, newAg.instance)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The new process must claim, execute, and deliver dBob while oldAg is still blocked.
	select {
	case <-newFinished:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("new agent did not execute bob's run while old agent drained")
	}
	deadline = time.Now().Add(testcmd.WaitTimeout)
	for {
		gotBob, err := svc.Dossier(ctx, dBob.ID)
		check(err)
		if gotBob.Delivery != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bob's delivery was not recorded while old agent drained")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Old run must still be visible in active-runs.json while in flight.
	active, err := ListActiveRuns(stateDir)
	check(err)
	if !slices.ContainsFunc(active, func(r ActiveRun) bool { return r.RunID == oldRunID }) {
		t.Fatalf("active runs = %+v, want old run %s still present", active, oldRunID)
	}

	// Let the old agent finish its long run and deliver it.
	close(releaseOld)
	select {
	case err := <-oldDone:
		check(err)
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for old agent to finish draining")
	}

	cancelNewClaim()
	select {
	case err := <-newDone:
		check(err)
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for new agent to stop")
	}

	gotAlice, err := svc.Dossier(ctx, dAlice.ID)
	check(err)
	if gotAlice.Delivery == nil {
		t.Fatal("alice's delivery from draining old agent was not recorded")
	}

	check(db.View(ctx, func(r store.Reader) error {
		open := domain.AlertOpen
		alerts, err := r.Alerts(ctx, &open)
		if err != nil {
			return err
		}
		for _, a := range alerts {
			if a.Kind == domain.AlertNodeDuplicate {
				t.Fatalf("unexpected node_duplicate alert: %+v", a)
			}
		}
		return nil
	}))
}

// poolReportCounter counts the pool reports of one process.
type poolReportCounter struct {
	directLedgerClient
	reports atomic.Int64
}

func (c *poolReportCounter) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	c.reports.Add(1)
	return c.directLedgerClient.ReportProbe(ctx, req)
}

// TestDrainingNodeReportsNoPool drains an old process with an outdated reserve while a new one
// has read the current one from node.json: only the new one speaks for the pool (SPEC §8.5).
func TestDrainingNodeReportsNoPool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	data, err := emptyLedger()
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) { testDrainingNodeReportsNoPool(t, path) })
}

func testDrainingNodeReportsNoPool(t *testing.T, ledger string) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.OpenSQLite(ctx, ledger)
	check(err)
	defer db.Close()
	clock, ids := newAnchoredClock(liveClockStart), &atomicIDs{}
	svc := kernel.New(db, clock, ids, kernel.Config{}, nil, work.New(ids))
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	node := domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode}
	repoDir := testRepository(t)
	repo, err := svc.RegisterRepository(ctx, alice, repoDir)
	check(err)
	_, err = svc.RegisterNode(ctx, alice, kernel.RegisterNodeRequest{
		ID: node.ID, Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("alice-token")),
		AcceptFrom: []domain.ID{alice.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"alice", "bob"},
	})
	check(err)
	obj, err := svc.CreateObjective(ctx, alice, "Rolling restart", 1)
	check(err)
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Pools stay open")
	check(err)
	_, err = svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Long run"},
		RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"alice.txt"}}},
	})
	check(err)

	path := filepath.Join(t.TempDir(), NodeConfigName)
	reserve := func(alice, bob int) {
		writeConfigFile(t, path, fmt.Sprintf(`{"concurrency":1,"repo_roots":{%q:%q},"runtimes":[
			{"name":"alice","command":"cmd-alice","pool_id":"pool-alice","models":["a1"],"reserve":%d},
			{"name":"bob","command":"cmd-bob","pool_id":"pool-bob","models":["b1"],"reserve":%d}]}`, repo.ID, repoDir, alice, bob))
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	process := func() (*agent, *poolReportCounter) {
		config, err := ParseNodeConfig(mustRead(t, path))
		check(err)
		client := &poolReportCounter{directLedgerClient: directLedgerClient{fakeKernelClient: &fakeKernelClient{}, svc: svc, node: node}}
		probe := plugin.ProbeResponse{OK: true, RemainingPercent: new(80.0)}
		host := &fakeHost{
			runtimes: map[string]*fakeRuntime{"cmd-bob": {probeResp: probe}, "cmd-alice": {
				probeResp: probe,
				startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
					started <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					return emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "limit"}})
				},
			}},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}, "cmd-bob": {Passed: true}},
		}
		ag := New(Config{
			NodeID: node.ID, NodeConfig: config, ConfigFile: path, StateDir: t.TempDir(), CASRoot: t.TempDir(), Stderr: io.Discard,
			HeartbeatInterval: 15 * time.Second, PollInterval: time.Second, ProbeInterval: time.Minute, DrainTimeout: time.Hour,
		}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, clock).(*agent)
		check(ag.Qualify(ctx))
		return ag, client
	}
	pool := func(when string, id domain.ID, circuit domain.CircuitState, reserve *float64) {
		t.Helper()
		check(db.View(ctx, func(r store.Reader) error {
			p, err := r.Pool(ctx, id)
			if err == nil && (p.Circuit != circuit || !reflect.DeepEqual(p.ReservePercent, reserve)) {
				t.Fatalf("%s: pool = %+v, want circuit %s", when, p, circuit)
			}
			return err
		}))
	}
	// pass lets the timers of the old process fire for d and waits for what they start.
	pass := func(d time.Duration) {
		time.Sleep(d)
		synctest.Wait()
	}

	reserve(20, 100) // the run can only go to alice
	old, oldClient := process()
	check(svc.Sweep(ctx))
	claimCtx, drain := context.WithCancel(ctx)
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- old.Run(claimCtx, runCtx) }()
	<-started
	reserve(100, 30)
	pass(20 * time.Second)

	drain()
	before := oldClient.reports.Load()
	pass(time.Minute)
	if oldClient.reports.Load() == before {
		t.Fatal("a process that drains without a successor stopped reporting its pools")
	}
	pool("drain without a successor", "pool-alice", domain.CircuitOpen, new(100.0))
	pool("drain without a successor", "pool-bob", domain.CircuitClosed, new(30.0))

	next, _ := process()
	check(next.sendHeartbeat(ctx))
	pass(20 * time.Second) // the old process hears of the new one
	reserve(10, 10)
	check(next.checkHeartbeatConfig(ctx))
	check(next.sendHeartbeat(ctx))
	before = oldClient.reports.Load()
	pass(time.Minute)
	pool("after the probe timer of the old process", "pool-alice", domain.CircuitClosed, new(10.0))
	pool("after the probe timer of the old process", "pool-bob", domain.CircuitClosed, new(10.0))

	close(release)
	check(<-done)
	pool("after a run that ended on quota", "pool-alice", domain.CircuitOpen, nil) // a receipt carries no reserve
	if got := oldClient.reports.Load(); got != before {
		t.Fatalf("the superseded process reported its pools %d times", got-before)
	}
}

// drainDuringPull starts the drain while L0 answers a pull.
type drainDuringPull struct {
	*fakeKernelClient
	drain context.CancelFunc
}

func (c drainDuringPull) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	pull, err := c.fakeKernelClient.PullLease(ctx, req)
	c.drain()
	if ctx.Err() != nil {
		return kernel.PullLeaseResult{}, ctx.Err() // L0 has granted the lease and the answer is lost
	}
	return pull, err
}

func TestDrainKeepsTheLeaseOfAPullOnItsWay(t *testing.T) {
	run := domain.Run{ID: "run-1", Role: domain.RunMerge, LeaseEpoch: 1}
	claimCtx, drain := context.WithCancel(t.Context())
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run}}}
	ag := New(Config{NodeID: "node-1"}, drainDuringPull{client, drain}, nil, nil, nil, nil, wallClock{})
	if err := ag.Run(claimCtx, t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(client.receipts) != 1 || client.receipts[0].RunID != run.ID {
		t.Fatalf("receipts = %+v, want one for the granted lease", client.receipts)
	}
}

// TestDrainWaitsForRunWithinWallLimit verifies that a run with 100 minutes left until the
// default 2-hour wall limit finishes and delivers after drain begins, and that a run with
// a longer per-run WallCap is also allowed to finish (SPEC §8.1).
type unavailableReceiptClient struct {
	*fakeKernelClient
	firstAttempt chan struct{}
	attempts     int
	lastOutcome  domain.RunOutcome
}

func (c *unavailableReceiptClient) RecordReceipt(_ context.Context, receipt kernel.RunReceipt) (domain.Run, error) {
	c.lastOutcome = receipt.Outcome
	c.attempts++
	if c.attempts == 1 {
		close(c.firstAttempt)
	}
	return domain.Run{}, io.EOF
}

func TestDrainDeadlineStopsReceiptRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := domain.Run{ID: "verifier", Role: domain.RunVerifier, DossierID: ptr(domain.ID("dossier")), LeaseEpoch: 1}
		client := &unavailableReceiptClient{
			fakeKernelClient: &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Brief: `{"checks":[{"id":"probe"}]}`,
			}}},
			firstAttempt: make(chan struct{}),
		}
		verifier := &fakeVerifier{results: map[domain.ID]plugin.VerifyResult{"probe": {Result: domain.VerificationPass}}}
		node := New(Config{NodeID: "node", DrainTimeout: time.Second}, client, nil, nil, nil, verifier, nil)
		claims, drain := context.WithCancel(t.Context())
		defer drain()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second+interruptedReceiptTimeout+time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- node.Run(claims, ctx) }()
		<-client.firstAttempt

		drain()
		if err := <-done; err != nil || ctx.Err() != nil || client.attempts < 2 || client.lastOutcome != domain.RunCancelled {
			t.Fatalf("drain returned %v with parent context %v after %d attempts, last outcome %s", err, ctx.Err(), client.attempts, client.lastOutcome)
		}
	})
}

func TestDrainWaitsForRunWithinWallLimit(t *testing.T) {
	cases := []struct {
		name           string
		wallCap        *time.Duration
		beforeDrain    time.Duration
		afterDrainWait time.Duration
		drainOnPull    bool
	}{
		{
			name:           "default wall with 100m left",
			beforeDrain:    20 * time.Minute,
			afterDrainWait: 99 * time.Minute,
		},
		{
			name:           "custom wall longer than default",
			wallCap:        ptr(3 * time.Hour),
			beforeDrain:    10 * time.Minute,
			afterDrainWait: 2*time.Hour + 30*time.Minute,
		},
		{
			name:           "custom wall leased as drain begins",
			wallCap:        ptr(3 * time.Hour),
			afterDrainWait: 2*time.Hour + 30*time.Minute,
			drainOnPull:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wtDir := t.TempDir()
			casDir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				run := domain.Run{
					ID: "run-1", DossierID: ptr(domain.ID("dossier-1")),
					Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1,
				}
				baseClient := &fakeKernelClient{
					pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, WallCap: tc.wallCap}},
				}
				claimCtx, drain := context.WithCancel(t.Context())
				defer drain()
				var client KernelClient = baseClient
				if tc.drainOnPull {
					client = drainDuringPull{baseClient, drain}
				}
				started := make(chan struct{})
				release := make(chan struct{})
				rt := &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					if err := os.WriteFile(filepath.Join(req.CWD, "output", "result.txt"), []byte("delivered\n"), 0o600); err != nil {
						return err
					}
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				}}
				host := &fakeHost{
					runtimes:   map[string]*fakeRuntime{"cmd": rt},
					qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
				}
				ag := New(Config{
					NodeID: "node-1", CASRoot: casDir, Concurrency: 1,
					Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
				}, client, host, NewGitWorktreeManager(wtDir), nil, nil, wallClock{})
				if err := ag.Qualify(t.Context()); err != nil {
					t.Fatal(err)
				}

				done := make(chan error, 1)
				go func() { done <- ag.Run(claimCtx, t.Context()) }()
				<-started

				if !tc.drainOnPull {
					time.Sleep(tc.beforeDrain)
					drain()
				}
				time.Sleep(tc.afterDrainWait)
				synctest.Wait()

				select {
				case err := <-done:
					t.Fatalf("node stopped before the run finished (err=%v, receipts=%+v)", err, baseClient.receipts)
				default:
				}

				close(release)
				if err := <-done; err != nil {
					t.Fatalf("Run = %v, want nil", err)
				}
				if len(baseClient.receipts) != 1 {
					t.Fatalf("receipts = %+v, want one receipt", baseClient.receipts)
				}
				r := baseClient.receipts[0]
				if r.Outcome != domain.RunSucceeded || r.DeliverySHA256 == nil || *r.DeliverySHA256 == "" ||
					!slices.ContainsFunc(r.BundleFiles, func(f domain.BundleFile) bool { return f.Path == "result.txt" }) {
					t.Fatalf("receipt = %+v, want succeeded delivery with result.txt bundle", r)
				}
			})
		})
	}
}

func TestDrainStopsIdleNodeImmediatelyAndSecondSignalCancelsRuns(t *testing.T) {
	t.Run("idle stops at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := &fakeKernelClient{}
			ag := New(Config{NodeID: "node-1", Concurrency: 1}, client, nil, nil, nil, nil, wallClock{})
			claimCtx, drain := context.WithCancel(t.Context())
			defer drain()
			done := make(chan error, 1)
			go func() { done <- ag.Run(claimCtx, t.Context()) }()
			synctest.Wait()

			start := time.Now()
			drain()
			if err := <-done; err != nil {
				t.Fatalf("Run = %v, want nil", err)
			}
			if elapsed := time.Since(start); elapsed >= time.Second {
				t.Fatalf("idle drain took %v, want immediate stop", elapsed)
			}
			hbs := client.heartbeatSnapshot()
			if len(hbs) == 0 || !hbs[len(hbs)-1].Draining {
				t.Fatalf("final heartbeat = %+v, want draining=true on clean exit", hbs)
			}
		})
	})

	t.Run("active drain reports draining before next heartbeat tick", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			run := domain.Run{ID: "run-1", Role: domain.RunWorker, Runtime: "fake", WorktreePath: t.TempDir(), LeaseEpoch: 1}
			client := &fakeKernelClient{
				pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}}},
			}
			started := make(chan struct{})
			release := make(chan struct{})
			rt := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
			}
			ag := New(Config{
				NodeID: "node-1", Concurrency: 1, HeartbeatInterval: time.Hour, PollInterval: time.Millisecond,
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
			}, client, host, nil, nil, nil, wallClock{})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			claimCtx, drain := context.WithCancel(t.Context())
			defer drain()
			done := make(chan error, 1)
			go func() { done <- ag.Run(claimCtx, t.Context()) }()
			<-started
			synctest.Wait()

			drain()
			synctest.Wait()
			hbs := client.heartbeatSnapshot()
			if len(hbs) == 0 || !hbs[len(hbs)-1].Draining || len(hbs[len(hbs)-1].Leases) != 1 {
				t.Fatalf("heartbeats while draining = %+v, want immediate draining=true with active lease", hbs)
			}

			close(release)
			if err := <-done; err != nil {
				t.Fatalf("Run = %v, want nil", err)
			}
			hbs = client.heartbeatSnapshot()
			if last := hbs[len(hbs)-1]; !last.Draining || len(last.Leases) != 0 {
				t.Fatalf("final heartbeat = %+v, want draining=true with no leases", last)
			}
		})
	})

	t.Run("second signal cancels active run", func(t *testing.T) {
		testForcedStop(t, 0)
	})
}

func TestForcedStopSendsInterruptedReceipt(t *testing.T) {
	t.Run("second signal", func(t *testing.T) { testForcedStop(t, 0) })
	t.Run("drain limit", func(t *testing.T) { testForcedStop(t, time.Second) })
}

func testForcedStop(t *testing.T, limit time.Duration) {
	worktree := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		run := domain.Run{ID: "run-1", Role: domain.RunWorker, Runtime: "fake", WorktreePath: worktree, LeaseEpoch: 1}
		client := &fakeKernelClient{
			pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}}},
		}
		started := make(chan struct{})
		cancelled := make(chan struct{})
		rt := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{SessionID: "session"}); err != nil {
				return err
			}
			if err := emit(plugin.Event{Usage: &plugin.Usage{
				Tokens: ptr(int64(42)), Cost: ptr(0.5), Basis: ptr(domain.BasisMeasured),
			}}); err != nil {
				return err
			}
			close(started)
			<-ctx.Done()
			close(cancelled)
			return ctx.Err()
		}}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		ag := New(Config{
			NodeID: "node-1", Concurrency: 1, DrainTimeout: limit,
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
		}, client, host, nil, nil, nil, wallClock{})
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}

		claimCtx, drain := context.WithCancel(t.Context())
		defer drain()
		runCtx, cancelRuns := context.WithCancel(t.Context())
		defer cancelRuns()
		done := make(chan error, 1)
		go func() { done <- ag.Run(claimCtx, runCtx) }()
		<-started

		drain()
		synctest.Wait()
		start := time.Now()
		if limit == 0 {
			cancelRuns()
		}
		<-cancelled
		if err := <-done; err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed >= limit+time.Second {
			t.Fatalf("stop took %v, want cancellation at the limit", elapsed)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		r := client.receipts[0]
		if r.Outcome != domain.RunCancelled || r.RunID != run.ID || r.LeaseEpoch != run.LeaseEpoch ||
			r.Tokens == nil || *r.Tokens != 42 || r.Cost == nil || *r.Cost != 0.5 || r.CostBasis == nil || *r.CostBasis != domain.BasisMeasured ||
			r.SessionID != "session" || r.ProcessUsage == nil || r.DeliverySHA256 != nil || r.ErrorClass != "" {
			t.Fatalf("interrupted receipt = %+v", r)
		}
	})
}
