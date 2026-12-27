package testcmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestIsolateGitConfigDisablesAutoMaintenance(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "custom-gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "")
	t.Setenv("GIT_CONFIG_COUNT", "")
	t.Setenv("GIT_CONFIG_KEY_0", "")
	t.Setenv("GIT_CONFIG_VALUE_0", "")
	t.Setenv("GIT_CONFIG_KEY_1", "")
	t.Setenv("GIT_CONFIG_VALUE_1", "")

	IsolateGitConfig()

	repo := t.TempDir()
	run := func(env []string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	run(nil, "init", "-q")
	for _, tc := range []struct {
		key, want string
	}{
		{"maintenance.auto", "false"},
		{"gc.auto", "0"},
	} {
		if got := run(nil, "config", "--get", tc.key); got != tc.want {
			t.Fatalf("IsolateGitConfig: git config %s = %q, want %q", tc.key, got, tc.want)
		}
	}

	cleared := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_")
	})
	cleared = append(cleared, GitConfigEnv()...)
	for _, tc := range []struct {
		key, want string
	}{
		{"maintenance.auto", "false"},
		{"gc.auto", "0"},
	} {
		if got := run(cleared, "config", "--get", tc.key); got != tc.want {
			t.Fatalf("GitConfigEnv: git config %s = %q, want %q", tc.key, got, tc.want)
		}
	}
}
