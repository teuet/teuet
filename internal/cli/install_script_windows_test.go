package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
			// The CI parent runs PowerShell 7. Let Windows PowerShell
			// initialize its own module path for its built-in cmdlets.
			if shell == "powershell.exe" {
				cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
					name, _, _ := strings.Cut(entry, "=")
					return strings.EqualFold(name, "PSModulePath")
				})
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install.test.ps1: %v\n%s", err, out)
			}
		})
	}
}
