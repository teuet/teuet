//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func waitForResourceTestSignal() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	fmt.Fprintln(os.Stdout, os.Getpid())
	<-signals
	os.Exit(42)
}

func TestUseForwardsSignal(t *testing.T) {
	run := startResourceTest(t, resourceTestHome(t, 1), "compile", "signal")
	run.started(t)
	if err := run.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := run.cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("exit = %v", err)
	}
}

// A shell tool that reaches its time limit may kill the whole group, holder included.
func TestUseKeepsWaitAndHoldAfterKilledGroup(t *testing.T) {
	home := resourceTestHome(t, 1)
	holder := startResourceTest(t, home, "compile")
	holder.started(t)
	killed := func(ready func(domain.NamedResourceUsage) bool, begin func(resourceTestRun)) {
		t.Helper()
		receipts := filepath.Join(t.TempDir(), "receipts")
		t.Setenv(nodeagent.ResourceReceiptsEnv, receipts)
		cmd := resourceTestCLI(t, home, "compile")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		run := startResourceTestCommand(t, cmd)
		begin(run)
		read := func() (usage domain.NamedResourceUsage) {
			files, _ := filepath.Glob(filepath.Join(receipts, "use-*"))
			if len(files) == 1 {
				var all map[string]domain.NamedResourceUsage
				if data, err := os.ReadFile(files[0]); err == nil && json.Unmarshal(data, &all) == nil {
					usage = all["compile"]
				}
			}
			return usage
		}
		for deadline := time.Now().Add(testcmd.WaitTimeout); !ready(read()); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("resource usage was never recorded: %+v", read())
			}
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
		if got := read(); !ready(got) {
			t.Errorf("usage after SIGKILL = %+v", got)
		}
	}
	killed(func(u domain.NamedResourceUsage) bool { return u.WaitSeconds > 0 && u.HeldSeconds == 0 },
		func(run resourceTestRun) { run.waiting(t) })
	killed(func(u domain.NamedResourceUsage) bool { return u.WaitSeconds > 0 && u.HeldSeconds > 0 },
		func(run resourceTestRun) { run.waiting(t); holder.finish(t); run.started(t) })
}
