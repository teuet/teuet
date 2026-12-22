//go:build linux

package nodeagent

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	ag := New(Config{NodeID: "node", StateDir: state, Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}}, RepoRoots: map[domain.ID]string{"repo": repo}}, client, host, &fakeKeystore{}, NewGitWorktreeManager(base), nil, nil, fixedClock{baseTime})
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

func TestRunEnvHasPerRunTmpdir(t *testing.T) {
	var dir string
	runWithHandler(t, func(req plugin.StartRequest) {
		dir = req.Env["TMPDIR"]
		if dir == "" || req.Env["GOTMPDIR"] != dir {
			t.Fatalf("temporary environment: %v", req.Env)
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("temporary directory: %v", err)
		}
	})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("run directory remains: %v", err)
	}
}

// TestRunTmpdirIsShortAndOwned: a run's TMPDIR is a short 0700 directory that records
// its run as owner, and a unix socket with a 40-byte name binds inside it (sun_path).
func TestRunTmpdirIsShortAndOwned(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	var dir string
	runWithHandler(t, func(req plugin.StartRequest) {
		dir = req.Env["TMPDIR"]
		if !strings.HasPrefix(dir, "/tmp/teuet-run-") {
			t.Fatalf("TMPDIR is not the short run directory: %q", dir)
		}
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("TMPDIR mode: %v %v", info, err)
		}
		owner, err := os.ReadFile(filepath.Join(dir, "owner"))
		if err != nil || string(owner) != "run-a" {
			t.Fatalf("owner record: %q %v", owner, err)
		}
		if len(dir)+1+40 > 100 {
			t.Fatalf("TMPDIR %q leaves no room for a socket name", dir)
		}
		ln, err := net.Listen("unix", filepath.Join(dir, strings.Repeat("s", 40)))
		if err != nil {
			t.Fatalf("unix socket under TMPDIR: %v", err)
		}
		ln.Close()
	})
}

// TestReaperRemovesRunTmpdir: a run's short TMPDIR left by a crashed run is removed
// with the run's other leftovers when its dossier's worktree is reclaimed.
func TestReaperRemovesRunTmpdir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	repo := testRepository(t)
	wm := NewGitWorktreeManager(t.TempDir())
	if _, err := wm.Prepare(t.Context(), repo, "d-done", "r1", false, ""); err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/teuet-run-r1"
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if err := os.WriteFile(filepath.Join(tmp, "owner"), []byte("r1"), 0o600); err != nil {
		t.Fatal(err)
	}

	client := terminalClient{&fakeKernelClient{}, map[domain.ID]bool{"d-done": true}}
	ag := New(Config{NodeID: "node"}, client, nil, nil, wm, nil, nil, fixedClock{baseTime}).(*agent)
	if err := ag.reclaimWorktrees(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("run tmpdir survived reclaim: %v", err)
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
	ag := New(Config{NodeID: "node", StateDir: stateDir}, nil, nil, nil, nil, nil, nil, clock).(*agent)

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

func TestRunTmpdirWithReadOnlyTreeIsRemoved(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })

	const runID = "ro-tree"
	dir := runTmpdir(runID)
	nested := filepath.Join(dir, "pkg", "mod", "example.com@v1.0.0")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, runTmpdirOwnerFile), []byte(runID), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "go.mod"), []byte("module example.com\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "outside-link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{nested, filepath.Dir(nested), filepath.Join(dir, "pkg"), dir} {
		if err := os.Chmod(p, 0o555); err != nil {
			t.Fatal(err)
		}
	}

	removeRunTmpdir(runID)

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("run tmpdir survived removal: %v", err)
	}
	data, err := os.ReadFile(outsideFile)
	if err != nil || string(data) != "keep" {
		t.Fatalf("outside file altered: %q %v", data, err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("outside dir permissions altered: %v %v", info, err)
	}
	if info, err := os.Stat(outsideFile); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("outside file permissions altered: %v %v", info, err)
	}
}
