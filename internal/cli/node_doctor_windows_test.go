package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNodeDoctorWindowsGitLongPaths(t *testing.T) {
	global := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if err := os.WriteFile(global, []byte("[core]\nlongpaths = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if check := checkGitLongPaths(t.Context(), ""); !check.OK {
		t.Fatalf("global long paths: %+v", check)
	}
	repo := t.TempDir()
	runGit(t, repo, "init")
	if check := checkGitLongPaths(t.Context(), repo); !check.OK {
		t.Fatalf("inherited long paths: %+v", check)
	}
	runGit(t, repo, "config", "core.longpaths", "false")
	if check := checkGitLongPaths(t.Context(), repo); check.OK || !strings.Contains(check.Hint, "--local") {
		t.Fatalf("local long paths override: %+v", check)
	}
}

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
