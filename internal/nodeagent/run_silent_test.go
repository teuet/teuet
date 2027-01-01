package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func shortenSilentLimit(t *testing.T) {
	old := runSilentLimit
	runSilentLimit = 30 * time.Millisecond
	t.Cleanup(func() { runSilentLimit = old })
}

// A worker that reported Progress and then emits nothing is ended with an environment
// failure that names the limit.
func TestSilentRunIsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shortenSilentLimit(t)
		client, _, done := wallRun(t, nil, func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			_ = emit(plugin.Event{Progress: "thinking"})
			<-ctx.Done()
			return ctx.Err()
		})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		r := client.receipts[0]
		if r.Outcome != domain.RunFailed || r.ErrorClass != string(plugin.ErrorEnvironment) ||
			!strings.HasPrefix(r.ErrorMessage, "run_silent") || !strings.Contains(r.ErrorMessage, runSilentLimit.String()) {
			t.Fatalf("receipt = %+v, want an environment run_silent failure naming the limit", r)
		}
	})
}

func TestRunningCommandIsNotSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shortenSilentLimit(t)
		start := time.Now()
		client, _, done := wallRun(t, nil, func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{Progress: "item.started command_execution: make"}); err != nil {
				return err
			}
			// The adapter reports open commands periodically even when they produce no output.
			for range 4 {
				time.Sleep(runSilentLimit / 2)
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := emit(plugin.Event{Progress: "still running: 1 open"}); err != nil {
					return err
				}
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipts = %+v, want one success", client.receipts)
		}
		for _, hb := range client.heartbeats {
			for _, lease := range hb.Leases {
				if lease.LastEventAt.Sub(start) > runSilentLimit {
					return
				}
			}
		}
		t.Fatal("no heartbeat reported command progress beyond the silence limit")
	})
}

// An adapter that never reports Progress cannot be judged by silence.
func TestRunWithoutProgressIsNotEndedBySilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shortenSilentLimit(t)
		client, _, done := wallRun(t, nil, func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			_ = emit(plugin.Event{Output: "working"})
			time.Sleep(4 * runSilentLimit)
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipts = %+v, want one success", client.receipts)
		}
	})
}

// A run carrying the predecessor and node but no session starts a fresh session with the
// full brief in the predecessor's worktree.
func TestFreshSessionReusesWorktree(t *testing.T) {
	repo := testRepository(t)
	wm := NewGitWorktreeManager(t.TempDir())
	dossierID := domain.ID("d-1")
	predecessor, err := wm.Prepare(t.Context(), repo, dossierID, "run-A", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(predecessor.Path, "partial.txt"), []byte("alice's unfinished work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{
		ID: "run-B", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
		ResumeNodeID: "node-1", ResumeRunID: "run-A",
	}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, Run: &run, Brief: "the full original brief", PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
	}}}
	ag := New(Config{
		NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
	}, client, host, wm, nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(rt.resumeReqs) != 0 || len(rt.startReqs) != 1 {
		t.Fatalf("want one Start and no Resume, got start=%d resume=%d", len(rt.startReqs), len(rt.resumeReqs))
	}
	got := rt.startReqs[0]
	if got.SessionID != "" || !strings.Contains(got.Prompt, transferHead) || !strings.HasSuffix(got.Prompt, "the full original brief") {
		t.Fatalf("Start = session %q prompt %q, want a fresh session with transfer note and full brief", got.SessionID, got.Prompt)
	}
	if filepath.Clean(got.CWD) != filepath.Clean(predecessor.Path) {
		t.Fatalf("Start CWD = %q, want the predecessor worktree %q", got.CWD, predecessor.Path)
	}
}

// A worker that stops reports the commit it left behind, and its last message.
func TestStoppedWorkerReportsItsCommit(t *testing.T) {
	for _, commits := range []bool{true, false} {
		repo := testRepository(t)
		cas := t.TempDir()
		dossierID := domain.ID("d-1")
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				if commits {
					if err := os.WriteFile(filepath.Join(req.CWD, "work.txt"), []byte("alice's work\n"), 0o600); err != nil {
						return err
					}
					gitIn(t, req.CWD, "add", ".")
					gitIn(t, req.CWD, "commit", "-m", "work")
				}
				_ = emit(plugin.Event{Output: "I need the name of the flag"})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: "run-A", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true, Run: &run, Brief: "work", PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
		}}}
		ag := New(Config{
			NodeID: "node-1", CASRoot: cas, RepoRoots: map[domain.ID]string{"repo-1": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		r := client.receipts[0]
		if r.Outcome != domain.RunFailed || r.ErrorClass != "failure" || r.DeliverySHA256 != nil ||
			!strings.HasSuffix(r.ErrorMessage, "I need the name of the flag") {
			t.Fatalf("receipt = %+v, want a failure with the last message and no delivery", r)
		}
		reported := false
		for _, art := range r.Artifacts {
			if art.Type != domain.ArtifactCommit {
				continue
			}
			oid, err := plugin.ReadCommit(cas, art.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			gitIn(t, repo, "cat-file", "-e", oid+":work.txt")
			reported = true
		}
		if reported != commits || (len(r.FileStats) == 1) != commits {
			t.Fatalf("commit reported = %v with stats %v, want %v", reported, r.FileStats, commits)
		}
	}
}

// The heartbeat says that a process is gone only when the adapter named one at the start.
func TestHeartbeatReportsAProcessThatIsGone(t *testing.T) {
	for _, tc := range []struct {
		started, now int
		gone         bool
	}{{100, 100, false}, {100, 0, true}, {0, 0, false}} {
		ag := &agent{
			activeLeases:  map[domain.ID]int64{"run": 1},
			activeAdapter: map[domain.ID]plugin.Runtime{"run": &fakeRuntime{pgid: tc.now}},
			hadProcess:    map[domain.ID]bool{"run": tc.started != 0},
		}
		if got := ag.snapshotLeases()[0].ProcessGone; got != tc.gone {
			t.Fatalf("process %d then %d: gone = %v, want %v", tc.started, tc.now, got, tc.gone)
		}
	}
}
