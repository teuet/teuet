//go:build linux

package plugin

import (
	"os/exec"
	"syscall"
)

// configureDetachedProcess makes the adapter its own process group leader (so
// killProcessGroup can signal the whole group, not just the leader) and, as a first
// line of defence if this node process itself is killed before it can reap the group
// (SPEC §9.11), asks the kernel to SIGKILL the leader when its parent dies. The
// node-local process registry (internal/nodeagent) still exists because Pdeathsig
// reaches only the leader, not any grandchildren it has spawned.
func configureDetachedProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	_ = cmd.Process.Kill()
}
