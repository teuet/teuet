package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--test-cli":
			os.Args = append(os.Args[:1], os.Args[2:]...)
			main()
		case "--internal-resource-holder":
			main()
		case "--test-resource-command":
			runResourceTestCommand()
		}
	}
	os.Exit(m.Run())
}

func runResourceTestCommand() {
	if len(os.Args) > 2 {
		if os.Args[2] == "signal" {
			waitForResourceTestSignal()
		}
		code, _ := strconv.Atoi(os.Args[2])
		text, _ := io.ReadAll(os.Stdin)
		fmt.Fprint(os.Stdout, string(text))
		fmt.Fprintln(os.Stderr, "command stderr")
		os.Exit(code)
	}
	fmt.Fprintln(os.Stdout, os.Getpid())
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
	os.Exit(0)
}

func resourceTestHome(t *testing.T, total int) string {
	t.Helper()
	home := t.TempDir()
	writeResourceTestConfig(t, home, fmt.Sprintf(`{"resources":{"compile":%d}}`, total))
	return home
}

func writeResourceTestConfig(t *testing.T, home, config string) {
	t.Helper()
	path := filepath.Join(home, "node.json")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cas.RestrictAccess(path); err != nil {
		t.Fatal(err)
	}
}

func resourceTestCLI(t *testing.T, home, spec string, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "--test-cli", "--home", home,
		"--server", "http://example.invalid", "--token-file", filepath.Join(home, "absent"), "use", spec, "--", exe, "--test-resource-command")
	cmd.Args = append(cmd.Args, args...)
	return cmd
}

type resourceTestRun struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout, stderr *bufio.Reader
}

func startResourceTest(t *testing.T, home, spec string, args ...string) resourceTestRun {
	t.Helper()
	return startResourceTestCommand(t, resourceTestCLI(t, home, spec, args...))
}

func startResourceTestCommand(t *testing.T, cmd *exec.Cmd) resourceTestRun {
	t.Helper()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return resourceTestRun{cmd, stdin, bufio.NewReader(stdout), bufio.NewReader(stderr)}
}

func (r resourceTestRun) started(t *testing.T) int {
	t.Helper()
	line, err := r.stdout.ReadString('\n')
	pid, parseErr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || parseErr != nil || pid < 1 {
		diagnostic, _ := io.ReadAll(r.stderr)
		t.Fatalf("command did not announce PID: %q (%v) %s", line, err, diagnostic)
	}
	return pid
}

func (r resourceTestRun) waiting(t *testing.T) {
	t.Helper()
	text, err := r.stderr.ReadString('\n')
	prefix := `Waiting for resource "compile", held by PID(s) `
	pids, ok := strings.CutPrefix(strings.TrimSuffix(strings.TrimSpace(text), "."), prefix)
	if err != nil || !ok {
		t.Fatalf("waiting diagnostic = %q (%v)", text, err)
	}
	for _, field := range strings.Split(pids, ", ") {
		if pid, err := strconv.Atoi(field); err != nil || pid < 1 {
			t.Fatalf("invalid holder PID in %q", text)
		}
	}
}

func (r resourceTestRun) finish(t *testing.T) {
	t.Helper()
	if _, err := io.WriteString(r.stdin, "x"); err != nil {
		t.Fatal(err)
	}
	r.stdin.Close()
	if diagnostics, err := io.ReadAll(r.stderr); err != nil || len(diagnostics) > 0 {
		t.Fatalf("extra stderr = %q (%v)", diagnostics, err)
	}
	if err := r.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestUseParallelCapacity(t *testing.T) {
	home := resourceTestHome(t, 2)
	first := startResourceTest(t, home, "compile")
	first.started(t)
	second := startResourceTest(t, home, "compile")
	second.started(t)
	third := startResourceTest(t, home, "compile")
	third.waiting(t)
	first.finish(t)
	third.started(t)
	second.finish(t)
	third.finish(t)
}

func TestUseMultiPlaceRequests(t *testing.T) {
	home := resourceTestHome(t, 3)
	holder := startResourceTest(t, home, "compile:2")
	holder.started(t)
	first := startResourceTest(t, home, "compile:2")
	second := startResourceTest(t, home, "compile:2")
	first.waiting(t)
	second.waiting(t)
	holder.finish(t)
	// Each contender exits immediately once it starts, so neither test order
	// nor which contender wins can hold the other contender back.
	for _, run := range []resourceTestRun{first, second} {
		if _, err := io.WriteString(run.stdin, "x"); err != nil {
			t.Fatal(err)
		}
	}
	for _, run := range []resourceTestRun{first, second} {
		run.started(t)
		if diagnostics, err := io.ReadAll(run.stderr); err != nil || len(diagnostics) > 0 {
			t.Fatalf("extra stderr = %q (%v)", diagnostics, err)
		}
		if err := run.cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUseKilledHolderReleases(t *testing.T) {
	for _, killWrapper := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrapper=%t", killWrapper), func(t *testing.T) {
			home := resourceTestHome(t, 1)
			run := startResourceTest(t, home, "compile")
			pid := run.started(t)
			waiter := startResourceTest(t, home, "compile")
			waiter.waiting(t)
			target := run.cmd.Process
			if !killWrapper {
				var err error
				target, err = os.FindProcess(pid)
				if err != nil {
					t.Fatal(err)
				}
				defer target.Release()
			}
			if err := target.Kill(); err != nil {
				t.Fatal(err)
			}
			waiter.started(t)
			if _, err := io.ReadAll(run.stdout); err != nil {
				t.Fatal(err)
			}
			if err := run.cmd.Wait(); err == nil {
				t.Fatal("killed process reported success")
			}
			waiter.finish(t)
		})
	}
}

func TestUseExitStreamsAndConfig(t *testing.T) {
	home := resourceTestHome(t, 1)
	cmd := resourceTestCLI(t, home, "compile", "37")
	cmd.Stdin = strings.NewReader("command stdin")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 37 ||
		stdout.String() != "command stdin" || stderr.String() != "command stderr\n" {
		t.Fatalf("exit = %v, stdout = %q, stderr = %q", err, &stdout, &stderr)
	}

	assertRefusal := func(spec, want string) {
		t.Helper()
		out, err := resourceTestCLI(t, home, spec, "0").CombinedOutput()
		if err == nil || !strings.Contains(string(out), want) || !strings.Contains(string(out), "Known resources: compile") {
			t.Fatalf("use %q = %v, %q", spec, err, out)
		}
	}
	assertRefusal("missing", "unknown resource")
	assertRefusal("compile:2", "fewer than the requested")
	writeResourceTestConfig(t, home, `{"resources":{"compile":2}}`)
	if out, err := resourceTestCLI(t, home, "compile:2", "0").CombinedOutput(); err != nil {
		t.Fatalf("updated capacity: %v, %q", err, out)
	}
	writeResourceTestConfig(t, home, `{"typo":true,"resources":{"compile":2}}`)
	assertRefusal("compile", "node.json")
}

func TestUseRecordsWaitAndHoldAfterKilledCommand(t *testing.T) {
	home := resourceTestHome(t, 1)
	holder := startResourceTest(t, home, "compile")
	holder.started(t)

	receipts := filepath.Join(t.TempDir(), "receipts")
	t.Setenv("TEUET_RUN_ID", "run-1")
	t.Setenv(nodeagent.ResourceReceiptsEnv, receipts)
	run := startResourceTest(t, home, "compile")
	run.waiting(t)
	holder.finish(t)
	pid := run.started(t)
	target, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Release()
	if err := target.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := run.cmd.Wait(); err == nil {
		t.Fatal("killed command reported success")
	}
	files, err := os.ReadDir(receipts)
	if err != nil || len(files) != 1 {
		t.Fatalf("receipts = %v, %v", files, err)
	}
	var usage map[string]domain.NamedResourceUsage
	data, err := os.ReadFile(filepath.Join(receipts, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &usage); err != nil {
		t.Fatal(err)
	}
	if got := usage["compile"]; got.WaitSeconds <= 0 || got.HeldSeconds <= 0 {
		t.Fatalf("compile usage = %+v", got)
	}
	// A broken observation directory leaves the command's own status intact.
	t.Setenv(nodeagent.ResourceReceiptsEnv, filepath.Join(receipts, files[0].Name()))
	if out, err := resourceTestCLI(t, home, "compile", "0").CombinedOutput(); err != nil {
		t.Fatalf("use with unavailable accounting: %v, %q", err, out)
	}
}
