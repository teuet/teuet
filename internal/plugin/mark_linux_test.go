package plugin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func running(t *testing.T, pid int) bool {
	t.Helper()
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	state := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))[0]
	return state != "Z" && state != "X"
}

// TestCheckEndsWhatItStarted: a check returns while a child in its group and one in a group of its
// own still run and hold its output. Both are gone with the result, and a process that works in the
// same directory without the mark goes on.
func TestCheckEndsWhatItStarted(t *testing.T) {
	const spec = `sleep 600 & echo $! >> "$PIDS"
		TMPDIR=/ TEUET_RUN_ID=inner setsid sh -c 'trap "" TERM; echo $$ >> "$PIDS"; echo up > "$UP"; while :; do sleep 1; done' &
		read -r up < "$UP"; test -f fixed.txt`
	for name, failOnBase := range map[string]bool{"plain": false, "fail_on_base": true} {
		t.Run(name, func(t *testing.T) {
			repo, base, _ := setupFailOnBaseRepo(t, false)
			pids, up := filepath.Join(t.TempDir(), "pids"), filepath.Join(t.TempDir(), "up")
			if out, err := exec.Command("mkfifo", up).CombinedOutput(); err != nil {
				t.Fatalf("mkfifo: %v: %s", err, out)
			}
			other := exec.Command("sleep", "600")
			other.Dir = repo
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Process.Kill(); _ = other.Wait() }()

			entry, _ := NewMark(os.Environ())
			result, err := NewCommandVerifier(t.TempDir()).Verify(merge.WithMark(t.Context(), entry), VerifyRequest{
				Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: spec, FailOnBase: failOnBase},
				Worktree: repo, BaseOID: base, Env: map[string]string{"PIDS": pids, "UP": up},
			})
			if err != nil || result.Result != domain.VerificationPass {
				t.Fatalf("result = %+v, %v", result, err)
			}
			raw, err := os.ReadFile(pids)
			started, want := strings.Fields(string(raw)), 2
			if failOnBase {
				want = 4
			}
			if err != nil || len(started) != want {
				t.Fatalf("started %q, %v; want %d processes", started, err, want)
			}
			for _, s := range started {
				if pid, _ := strconv.Atoi(s); running(t, pid) {
					t.Errorf("process %d still runs", pid)
				}
			}
			if !running(t, other.Process.Pid) {
				t.Error("a process without the mark was ended")
			}
		})
	}
}

// TestEndMarkedKeepsOtherCommands: the end of one command leaves another of the same run alone, and
// the end of the run reaches both, also below a node that a check starts.
func TestEndMarkedKeepsOtherCommands(t *testing.T) {
	start := func(entry string) int {
		cmd := exec.Command("sleep", "600")
		cmd.Env = append(os.Environ(), entry)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
		return cmd.Process.Pid
	}
	run, runMark := NewMark(os.Environ())
	one, oneMark := NewMark([]string{run})
	two, _ := NewMark([]string{run})
	inner, _ := NewMark([]string{two})
	first, second, third := start(one), start(two), start(inner)
	EndMarked(oneMark)
	if running(t, first) || !running(t, second) || !running(t, third) {
		t.Fatal("the end of a command must reach its own processes only")
	}
	EndMarked("")
	if !running(t, second) {
		t.Fatal("an empty mark ended a process")
	}
	EndMarked(runMark)
	for deadline := time.Now().Add(5 * time.Second); running(t, second) || running(t, third); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the end of the run left a process")
		}
	}
}

// TestEndMarkedFiltersAndCaches verifies that scans skip processes started before the mark, cache
// unmarked processes while their executable is unchanged, re-read after exec, and accept multiple
// marks in one pass.
func TestEndMarkedFiltersAndCaches(t *testing.T) {
	before := exec.Command("sleep", "600")
	if err := before.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Process.Kill(); _ = before.Wait() })
	// Advance past the 10 ms tick granularity of /proc/<pid>/stat starttime.
	time.Sleep(30 * time.Millisecond)

	entry, mark := NewMark(os.Environ())

	after := exec.Command("sleep", "600")
	if err := after.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = after.Process.Kill(); _ = after.Wait() })

	// Start a shell without the mark that later execs sleep with the mark (same pid and start time,
	// different executable).
	ready, goPipe := filepath.Join(t.TempDir(), "ready"), filepath.Join(t.TempDir(), "go")
	for _, fifo := range []string{ready, goPipe} {
		if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo %s: %v: %s", fifo, err, out)
		}
	}
	execer := exec.Command("sh", "-c", `echo up > "$READY"; read -r _ < "$GO"; exec env "$MARK_ENTRY" sleep 600`)
	execer.Env = append(os.Environ(), "READY="+ready, "GO="+goPipe, "MARK_ENTRY="+entry)
	if err := execer.Start(); err != nil {
		t.Fatal(err)
	}
	execDone := make(chan struct{})
	go func() { _ = execer.Wait(); close(execDone) }()
	t.Cleanup(func() { _ = execer.Process.Kill(); <-execDone })
	if _, err := os.ReadFile(ready); err != nil {
		t.Fatalf("wait for shell: %v", err)
	}
	shExe, err := os.Readlink("/proc/" + strconv.Itoa(execer.Process.Pid) + "/exe")
	if err != nil {
		t.Fatal(err)
	}

	readsBefore := environReads.Load()
	EndMarked(mark)
	reads := environReads.Load() - readsBefore

	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var procCount int64
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err == nil {
			procCount++
		}
	}
	if procCount >= 20 && reads >= procCount {
		t.Fatalf("EndMarked read %d environ files for %d processes; expected filtering", reads, procCount)
	}

	// Process started before NewMark was skipped without reading its environ or caching it.
	markMu.Lock()
	_, beforeCached := procCache[before.Process.Pid]
	_, afterCached := procCache[after.Process.Pid]
	markMu.Unlock()
	if beforeCached {
		t.Errorf("process started before mark (pid %d) was cached instead of skipped by start time", before.Process.Pid)
	}
	if !afterCached {
		t.Errorf("unmarked process started after mark (pid %d) was not cached", after.Process.Pid)
	}

	// Re-checking the cached unmarked process performs zero environ reads.
	afterDir := "/proc/" + strconv.Itoa(after.Process.Pid)
	_, _, afterStart, ok := readProcStat(afterDir)
	if !ok || afterStart == 0 {
		t.Fatalf("readProcStat(%s) failed", afterDir)
	}
	r0 := environReads.Load()
	if got := cachedProcessMarks("/proc", afterDir, after.Process.Pid, afterStart); hasAnyMark(got, []string{mark}) {
		t.Fatalf("cachedProcessMarks(after) = %v, should not contain %q", got, mark)
	}
	if got := environReads.Load() - r0; got != 0 {
		t.Fatalf("cached unmarked process triggered %d environ reads, want 0", got)
	}

	// Now let the shell exec into sleep with the mark; EndMarked must notice the exe change.
	if err := os.WriteFile(goPipe, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	execDir := "/proc/" + strconv.Itoa(execer.Process.Pid)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		exe, _ := os.Readlink(execDir + "/exe")
		if exe != "" && exe != shExe {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shell never execed sleep (exe stayed %q)", exe)
		}
	}
	EndMarked(mark)
	if running(t, execer.Process.Pid) {
		t.Fatalf("process %d still running after exec into marked executable", execer.Process.Pid)
	}
	if !running(t, before.Process.Pid) || !running(t, after.Process.Pid) {
		t.Fatal("unmarked process was ended")
	}

	// EndMarked ends multiple marks in one call.
	e1, m1 := NewMark(os.Environ())
	e2, m2 := NewMark(os.Environ())
	startMarked := func(envEntry string) int {
		cmd := exec.Command("sleep", "600")
		cmd.Env = append(os.Environ(), envEntry)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
		return cmd.Process.Pid
	}
	p1, p2 := startMarked(e1), startMarked(e2)
	EndMarked(m1, m2)
	if running(t, p1) || running(t, p2) {
		t.Fatalf("multi-mark EndMarked left processes running: p1=%v p2=%v", running(t, p1), running(t, p2))
	}
}
