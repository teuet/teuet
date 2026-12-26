package plugin

import (
	"errors"
	"os/exec"
)

func configureDetachedProcess(_ *exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func terminateProcessGroup(_ *exec.Cmd) bool { return false }

func deprioritizeProcess(_ *exec.Cmd) {}

func startDetachedProcess(*exec.Cmd) error {
	return errors.New("detached process management is not yet supported on Windows")
}
