package cli

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWindowsInstallScript(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.test.ps1"))
	if err != nil {
		t.Fatal(err)
	}

	for _, shell := range []string{"powershell.exe", "pwsh.exe"} {
		t.Run(shell, func(t *testing.T) {
			path, err := exec.LookPath(shell)
			if err != nil {
				if shell == "pwsh.exe" {
					t.Skip("PowerShell 7 is not installed")
				}
				t.Fatal(err)
			}
			cmd := exec.Command(path, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install.test.ps1: %v\n%s", err, out)
			}
		})
	}
}
