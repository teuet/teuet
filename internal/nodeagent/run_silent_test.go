package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
}

// An adapter that never reports Progress cannot be judged by silence.
func TestRunWithoutProgressIsNotEndedBySilence(t *testing.T) {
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
	}, client, host, &fakeKeystore{}, wm, nil, nil, fixedClock{baseTime})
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
	if got.SessionID != "" || got.Prompt != "the full original brief" {
		t.Fatalf("Start = session %q prompt %q, want a fresh session with the full brief", got.SessionID, got.Prompt)
	}
	if filepath.Clean(got.CWD) != filepath.Clean(predecessor.Path) {
		t.Fatalf("Start CWD = %q, want the predecessor worktree %q", got.CWD, predecessor.Path)
	}
}
