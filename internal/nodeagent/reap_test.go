//go:build linux

package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func runWithHandler(t *testing.T, handler func(plugin.StartRequest)) {
	t.Helper()
	repo, base, state := testRepository(t), t.TempDir(), t.TempDir()
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}}, Run: &domain.Run{ID: "run-a", DossierID: ptr(domain.ID("d-a")), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: 1}}}}
	rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		handler(req)
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
	ag := New(Config{NodeID: "node", StateDir: state, Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}}, RepoRoots: map[domain.ID]string{"repo": repo}}, client, host, NewGitWorktreeManager(base), nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRunEndKillsSetsidChildUnderWorktree(t *testing.T) {
	var child *exec.Cmd
	runWithHandler(t, func(req plugin.StartRequest) {
		child = exec.Command("setsid", "sleep", "600")
		child.Dir = req.CWD
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = child.Process.Kill() })
	})
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("detached child survived run")
	}
}

func TestDoctorReportsStrayProcessesAndRootBytes(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "data"), []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "600")
	child.Dir = root
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	report := InspectRoots(root)
	if report.Bytes[root] != 5 {
		t.Fatalf("bytes: %+v", report)
	}
	for _, p := range report.Processes {
		if p.PID == child.Process.Pid && p.Path == root {
			return
		}
	}
	t.Fatalf("missing process: %+v", report)
}

func TestCleanupNeverTouchesProcessesOutsideRoots(t *testing.T) {
	root := t.TempDir()
	child := exec.Command("sleep", "600")
	child.Dir = t.TempDir()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	killRootProcesses(root)
	if err := child.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("outside process killed: %v", err)
	}
}

// TestRootReportCachedWithinTTL covers the heartbeat's root-report cache (SPEC §9.11):
// InspectRoots is too expensive to run on every heartbeat, so a.rootReport() reuses its
// last result for rootCacheTTL and only recomputes once that elapses.
func TestRootReportCachedWithinTTL(t *testing.T) {
	stateDir := t.TempDir()
	runs := filepath.Join(stateDir, "runs")
	if err := os.MkdirAll(runs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runs, "a"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}

	clock := &stepClock{at: baseTime}
	ag := New(Config{NodeID: "node", StateDir: stateDir}, nil, nil, nil, nil, nil, clock).(*agent)

	first := ag.rootReport()
	if first.Bytes[runs] != 5 {
		t.Fatalf("initial bytes: %+v", first)
	}

	if err := os.WriteFile(filepath.Join(runs, "b"), []byte("more bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cached := ag.rootReport(); cached.Bytes[runs] != 5 {
		t.Fatalf("expected cached report within TTL, got %+v", cached)
	}

	clock.at = clock.at.Add(rootCacheTTL + time.Second)
	if fresh := ag.rootReport(); fresh.Bytes[runs] != 15 {
		t.Fatalf("expected recomputed report after TTL, got %+v", fresh)
	}
}
