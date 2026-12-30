package nodeagent

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

var (
	leaseA = domain.LeaseHeartbeat{RunID: "run-a", LeaseEpoch: 3}
	leaseB = domain.LeaseHeartbeat{RunID: "run-b", LeaseEpoch: 7}
)

// slotRun drives Run over a real repository with leaseA and leaseB queued as worker
// runs of two dossiers. The adapter holds each run in Start until release is closed.
type slotRun struct {
	client  *fakeKernelClient
	host    *fakeHost
	wtBase  string
	started chan plugin.StartRequest
	release chan struct{}
}

func startSlotRun(t *testing.T, concurrency int) *slotRun {
	t.Helper()
	s := &slotRun{wtBase: t.TempDir(), started: make(chan plugin.StartRequest, 2), release: make(chan struct{})}
	var pulls []kernel.PullLeaseResult
	for _, l := range []domain.LeaseHeartbeat{leaseA, leaseB} {
		pulls = append(pulls, kernel.PullLeaseResult{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}}, Run: &domain.Run{
			ID: l.RunID, DossierID: ptr("d-" + l.RunID), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: l.LeaseEpoch,
		}})
	}
	s.client = &fakeKernelClient{pulls: pulls}
	rt := &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		s.started <- req
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	s.host = &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
	ag := New(Config{
		NodeID: "node-1", Concurrency: concurrency, HeartbeatInterval: 5 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		Runtimes:  []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}},
		RepoRoots: map[domain.ID]string{"repo": testRepository(t)},
	}, s.client, s.host, NewGitWorktreeManager(s.wtBase), nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})
	return s
}

func (s *slotRun) awaitStart(t *testing.T, what string) plugin.StartRequest {
	t.Helper()
	select {
	case req := <-s.started:
		return req
	case <-time.After(testcmd.WaitTimeout):
		t.Fatalf("timed out waiting for %s", what)
		return plugin.StartRequest{}
	}
}

// await polls cond under the client lock until it holds.
func (s *slotRun) await(t *testing.T, what string, cond func(*fakeKernelClient) bool) {
	t.Helper()
	for deadline := time.Now().Add(testcmd.WaitTimeout); ; time.Sleep(5 * time.Millisecond) {
		s.client.mu.Lock()
		ok := cond(s.client)
		s.client.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// heartbeatsWith counts the heartbeats that carried exactly these leases (by run ID and
// epoch; LastEventAt is the adapter's own clock and is not fixture-comparable here).
func heartbeatsWith(c *fakeKernelClient, leases ...domain.LeaseHeartbeat) int {
	n := 0
	for _, hb := range c.heartbeats {
		if slices.EqualFunc(hb.Leases, leases, func(a, b domain.LeaseHeartbeat) bool {
			return a.RunID == b.RunID && a.LeaseEpoch == b.LeaseEpoch
		}) {
			n++
		}
	}
	return n
}

// checkReceipts asserts each lease reported success at its own epoch from the
// worktree its adapter ran in, and that the two runs used distinct worktrees.
func (s *slotRun) checkReceipts(t *testing.T, starts ...plugin.StartRequest) {
	t.Helper()
	s.await(t, "both receipts", func(c *fakeKernelClient) bool { return len(c.receipts) == 2 })
	cwd := map[domain.ID]string{}
	for _, req := range starts {
		cwd[req.RunID] = req.CWD
	}
	if cwd[leaseA.RunID] == cwd[leaseB.RunID] {
		t.Fatalf("runs shared a worktree: %v", cwd)
	}
	epochs := map[domain.ID]int64{leaseA.RunID: leaseA.LeaseEpoch, leaseB.RunID: leaseB.LeaseEpoch}
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	if s.client.receipts[0].RunID == s.client.receipts[1].RunID {
		t.Fatalf("receipts = %+v, want one per lease", s.client.receipts)
	}
	for _, r := range s.client.receipts {
		if r.Outcome != domain.RunSucceeded || r.LeaseEpoch != epochs[r.RunID] || r.WorktreePath != cwd[r.RunID] || !pathWithinDir(r.WorktreePath, s.wtBase) {
			t.Fatalf("receipt = %+v, want success at epoch %d in %q under %s", r, epochs[r.RunID], cwd[r.RunID], s.wtBase)
		}
	}
}

// checkExtraAdapters asserts the runs started want adapter processes beyond the
// qualified one, and closed each when its run ended.
func (s *slotRun) checkExtraAdapters(t *testing.T, want int) {
	t.Helper()
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	if len(s.host.extras) != want {
		t.Fatalf("extra adapter processes = %d, want %d", len(s.host.extras), want)
	}
	for _, extra := range s.host.extras {
		extra.mu.Lock()
		closed := extra.closed
		extra.mu.Unlock()
		if !closed {
			t.Fatal("an extra adapter process outlived its run")
		}
	}
}

// Two slots execute two leases at once, each in its own worktree and adapter process,
// and one heartbeat carries both leases at their own epochs.
func TestRunConcurrencyTwoExecutesLeasesInParallel(t *testing.T) {
	s := startSlotRun(t, 2)
	first := s.awaitStart(t, "the first lease to start")
	second := s.awaitStart(t, "the second lease to start while the first holds its slot")
	s.await(t, "a heartbeat carrying both leases", func(c *fakeKernelClient) bool { return heartbeatsWith(c, leaseA, leaseB) > 0 })
	close(s.release)
	s.checkReceipts(t, first, second)
	s.checkExtraAdapters(t, 1)
}

// One slot keeps today's behavior: the second lease stays queued until the first run
// reports, and both runs use the qualified adapter.
func TestRunConcurrencyOneExecutesLeasesSerially(t *testing.T) {
	s := startSlotRun(t, 1)
	first := s.awaitStart(t, "the first lease to start")
	s.await(t, "heartbeats while the only slot is busy", func(c *fakeKernelClient) bool { return heartbeatsWith(c, leaseA) >= 3 })
	s.client.mu.Lock()
	queued := len(s.client.pulls)
	s.client.mu.Unlock()
	if queued != 1 {
		t.Fatalf("queued leases = %d while the only slot was busy, want 1", queued)
	}
	close(s.release)
	second := s.awaitStart(t, "the second lease to start after the first")
	s.checkReceipts(t, first, second)
	s.checkExtraAdapters(t, 0)
}
