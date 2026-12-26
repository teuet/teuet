package cdp

import (
	"os/exec"
	"testing"
)

func requireBrowserPlatform(t testing.TB) {
	t.Helper()
	t.Skip("the Chromium pipe test harness requires Unix process groups and file descriptors")
}

func configureBrowserProcess(*exec.Cmd) {}

func killBrowserProcess(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
