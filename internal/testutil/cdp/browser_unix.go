//go:build unix

package cdp

import (
	"os/exec"
	"syscall"
	"testing"
)

func requireBrowserPlatform(testing.TB) {}

func configureBrowserProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killBrowserProcess(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
