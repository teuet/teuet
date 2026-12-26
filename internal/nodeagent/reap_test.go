//go:build linux

package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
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

// TestRunEndEndsOnlyItsProcesses: a process of the run in a session of its own ends with the run. One
// that somebody else started in the worktree goes on.
func TestRunEndEndsOnlyItsProcesses(t *testing.T) {
	var own, other *exec.Cmd
	runWithHandler(t, func(req plugin.StartRequest) {
		start := func(env ...string) *exec.Cmd {
			cmd := exec.Command("setsid", "sleep", "600")
			cmd.Dir, cmd.Env = req.CWD, append(os.Environ(), env...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			return cmd
		}
		own, other = start(markOf(req)), start()
	})
	if _, ok := processStartTime(own.Process.Pid); ok {
		t.Error("a process of the run still runs")
	}
	if _, ok := processStartTime(other.Process.Pid); !ok {
		t.Error("a process that the run did not start was ended")
	}
}

func TestDoctorReportsStrayProcessesAndRootBytes(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "nested")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	if err := os.WriteFile(data, []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(data, filepath.Join(root, "link")); err != nil {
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

func TestPartlySetUpNodeReportsMissingRoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "missing")
		a := &agent{cfg: Config{StateDir: state, HeartbeatInterval: time.Second}}
		stop := a.maybeStartRunHeartbeat(t.Context())
		defer stop()
		synctest.Wait()
		report := a.roots.Load()
		if report == nil || report.Unavailable != "" {
			t.Fatalf("root report = %+v", report)
		}
		if size, ok := report.Bytes[filepath.Join(state, "runs")]; !ok || size != 0 {
			t.Fatalf("missing root = %d, %v", size, ok)
		}
	})
}
