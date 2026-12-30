package plugin

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/testutil/testcmd"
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
			result, err := NewCommandVerifier(t.TempDir()).Verify(merge.WithCommandEnv(t.Context(), entry), VerifyRequest{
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
	for deadline := time.Now().Add(testcmd.WaitTimeout); running(t, second) || running(t, third); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the end of the run left a process")
		}
	}
}

// A process can acquire a mark across exec while keeping its PID, start time and executable.
func TestEndMarkedAfterSameExecutableExec(t *testing.T) {
	entry, mark := NewMark(nil)
	cmd := exec.Command("sh", "-c", `
		echo ready
		read -r go || exit
		export "$1"
		exec "$0" -c 'echo marked; read -r done'
	`, "sh", entry)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := bufio.NewScanner(out)
	expect := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("shell output = %q, %v; want %q", lines.Text(), lines.Err(), want)
		}
	}
	expect("ready")
	EndMarked(mark)
	if !running(t, cmd.Process.Pid) {
		t.Fatal("cleanup ended the unmarked shell")
	}
	if _, err := io.WriteString(in, "go\n"); err != nil {
		t.Fatal(err)
	}
	expect("marked")
	dir := "/proc/" + strconv.Itoa(cmd.Process.Pid)
	_, _, start, ok := readProcStat(dir)
	if !ok || start == 0 {
		t.Fatal("cannot read shell start time")
	}
	if found, err := signalMarked([]string{mark}, start+1, syscall.SIGTERM); found || err != nil {
		t.Fatalf("scan with a later cutoff = %t, %v; want a skipped process", found, err)
	}

	entry2, mark2 := NewMark(nil)
	other := exec.Command("sleep", "600")
	other.Env = []string{entry2}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	EndMarked(mark, mark2)
	if running(t, cmd.Process.Pid) {
		t.Fatal("the shell survived cleanup after exec with the mark")
	}
	if running(t, other.Process.Pid) {
		t.Fatal("cleanup left the process with the second mark")
	}
}
