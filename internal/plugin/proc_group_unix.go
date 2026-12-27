//go:build unix

package plugin

import (
	"context"

	"github.com/teuet/teuet/internal/merge"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

func terminateProcessGroup(cmd *exec.Cmd) bool {
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) == nil
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// deprioritizeProcess lowers a child process group's scheduling priority so CPU-bound
// builds, tests, and adapters cannot starve the node agent's heartbeats.
func deprioritizeProcess(cmd *exec.Cmd) {
	nice, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		return
	}
	if runtime.GOOS == "linux" {
		nice = 20 - nice // the raw Linux call returns 20 - nice
	}
	_ = syscall.Setpriority(syscall.PRIO_PGRP, cmd.Process.Pid, min(19, nice+10))
}

type processGroup struct{ cmd *exec.Cmd }

func platformCommand(env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = env
	configureDetachedProcess(cmd)
	return cmd
}

func startDetachedProcess(cmd *exec.Cmd) (*processGroup, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	deprioritizeProcess(cmd)
	return &processGroup{cmd}, nil
}

func (g *processGroup) pid() int        { return g.cmd.Process.Pid }
func (g *processGroup) terminate() bool { return terminateProcessGroup(g.cmd) }
func (g *processGroup) kill()           { killProcessGroup(g.cmd) }
func (g *processGroup) abortExchange(stdin *os.File) {
	g.kill()
	_ = stdin.Close()
}
func (g *processGroup) wait(ctx context.Context) (int, error) {
	err := g.cmd.Wait()
	left := endLeft(g.cmd)
	merge.ObserveProcess(ctx, g.cmd.ProcessState, left || ctx.Err() != nil)
	return g.cmd.ProcessState.ExitCode(), err
}

func commandOutput(text string) string { return text }

// endLeft ends what the returned command of a run left. Without marks on this system it ends the
// process group. A command without a mark belongs to no run, and what it started stays.
func endLeft(cmd *exec.Cmd) bool {
	marks := marksIn(cmd.Env)
	if len(marks) == 0 {
		return false
	}
	supported, found := endMarked(marks[len(marks)-1])
	if !supported {
		killProcessGroup(cmd)
	}
	return found || !supported
}
