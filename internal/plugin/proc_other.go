//go:build !unix

package plugin

import "os/exec"

func configureDetachedProcess(_ *exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func terminateProcessGroup(_ *exec.Cmd) bool { return false }

func deprioritizeProcess(_ *exec.Cmd) {}
