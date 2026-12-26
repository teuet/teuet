package cli

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNodeDoctorWindowsGitShell(t *testing.T) {
	git, err := exec.LookPath("git.exe")
	if err != nil {
		t.Skip("Git for Windows is not installed on PATH")
	}
	t.Setenv("PATH", filepath.Dir(git))
	if check := checkPathTool("sh"); !check.OK || !strings.EqualFold(filepath.Base(check.Detail), "sh.exe") {
		t.Fatalf("Git shell check: %+v", check)
	}
	t.Setenv("PATH", t.TempDir())
	if check := checkPathTool("sh"); check.OK || !strings.Contains(check.Hint, "Git for Windows") {
		t.Fatalf("missing Git shell check: %+v", check)
	}
}
