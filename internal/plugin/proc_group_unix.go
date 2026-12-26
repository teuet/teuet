//go:build unix

package plugin

import (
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

func startDetachedProcess(cmd *exec.Cmd) error { return cmd.Start() }
