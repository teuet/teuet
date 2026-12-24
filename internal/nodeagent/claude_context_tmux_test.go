package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil"
)

func isTeuetWaitRunning(ctx context.Context, member domain.ID) bool {
	return slices.ContainsFunc(paneProcesses(ctx, member), runsL3Wait)
}

func TestHostedIdleProbeTargetIsExact(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "tmux.args")
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(`#!/bin/sh
printf '%s\n' "$@" > "$TMUX_TEST_LOG"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TMUX_TEST_LOG", log)

	if isTeuetWaitRunning(t.Context(), "alice") {
		t.Fatal("probe reported idle without a pane PID")
	}
	args, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	const want = "display-message\n-p\n-t\n=teuet-l3-alice:\n#{pane_pid}\n"
	if string(args) != want {
		t.Fatalf("tmux arguments = %q, want %q", args, want)
	}
}

// TestHostedL3IdleDetectionRealTmux exercises isTeuetWaitRunning (SPEC §8.3,
// requirement 7) against a real tmux server on a private socket, never an injected double: a
// pane runs a fake `teuet l3 wait` that blocks exactly the way the real CLI does (reading
// nothing further until told to), and the real pane-state reader must report the session idle
// while it is blocked there, then busy once it prints and moves on — the same two states
// production rotation decisions depend on.
func TestHostedL3IdleDetectionRealTmux(t *testing.T) {
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	// A tmux unix-domain socket path has a short OS length limit (sun_path, ~104-108 bytes);
	// this worktree's own path is long enough that a socket nested under t.TempDir() can
	// exceed it, so this uses a short-lived directory straight under the system temp root
	// instead.
	sockDir, err := os.MkdirTemp(testutil.ShortTempDir(), "teuet-tmux-*")
	if err != nil {
		t.Fatalf("mkdir socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	prior := tmuxSocketArgs
	tmuxSocketArgs = func() []string { return []string{"-S", sock} }
	t.Cleanup(func() {
		tmuxSocketArgs = prior
		_ = exec.Command("tmux", "-S", sock, "kill-server").Run()
	})

	// A fake `teuet` whose argv is literally ["l3", "wait"]: it blocks on a FIFO open/read —
	// the same "doing nothing until woken" shape as the real `teuet l3 wait` loop — then prints
	// and execs into a differently named process, the same way a session moving on from `l3
	// wait` stops being idle.
	scriptDir := t.TempDir()
	fifo := filepath.Join(scriptDir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	scriptPath := filepath.Join(scriptDir, "teuet")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"l3\" ] && [ \"$2\" = \"wait\" ]; then\n" +
		"  read line < " + fifo + "\n" +
		"  echo woken\n" +
		"  exec sleep 60\n" +
		"fi\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake teuet: %v", err)
	}

	member := domain.ID("alice")
	name := tmuxWindowName(member)
	if out, err := exec.Command("tmux", "-S", sock, "new-session", "-d", "-s", name,
		scriptPath, "l3", "wait").CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session: %v: %s", err, out)
	}

	waitFor(t, "idle while blocked in the fake l3 wait", func() bool {
		return isTeuetWaitRunning(context.Background(), member)
	})

	// Unblock the fake wait: it prints, then execs into `sleep`, a process whose argv no
	// longer names teuet/l3/wait at all.
	f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo for write: %v", err)
	}
	if _, err := f.WriteString("go\n"); err != nil {
		t.Fatalf("write fifo: %v", err)
	}
	_ = f.Close()

	waitFor(t, "busy once the pane printed and moved on", func() bool {
		return !isTeuetWaitRunning(context.Background(), member)
	})
}

// waitFor polls cond until it is true or a bounded deadline passes, for a condition driven by
// a real external process's own scheduling rather than a timing budget under test (no
// wall-clock assertion: the deadline only bounds a flaky real-infra wait, it proves nothing by
// itself).
func waitFor(t *testing.T, want string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
