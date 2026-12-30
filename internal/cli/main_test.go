package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// TestMain pins a restrictive umask for the whole package. The ledger home must be exactly
// 0700 (privateDirectory in home.go), but t.TempDir honors the ambient umask, so a permissive
// CI umask (022) would create 0755 homes and fail that check. Pinning 0077 makes the
// private-home tests environment-independent.
func TestMain(m *testing.M) {
	if os.Getenv(testUpgradeDoctor) == "1" && len(os.Args) > 1 && os.Args[1] == "--home" {
		for _, arg := range os.Args[1:] {
			fmt.Fprintln(os.Stderr, arg)
		}
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == "test-wire-command" {
		os.Exit(runTestWireCommand(os.Args[2:]))
	}
	if len(os.Args) == 1 {
		if inbox := os.Getenv(testOutageInbox); inbox != "" {
			os.Exit(runTestOutageNotifier(inbox))
		}
	}

	nodeagent.CurrentMachine = func() nodeagent.Machine { // whatever the host is doing
		return nodeagent.Machine{Cores: 16, MemoryTotal: 64 << 30, MemoryAvailable: 60 << 30}
	}
	testcmd.IsolateGitConfig()
	setTestUmask()
	for _, key := range []string{"TEUET_L3_SESSION", "TEUET_HOME", "TEUET_HOST_L3_MEMBER"} {
		if err := os.Unsetenv(key); err != nil {
			panic(err)
		}
	}

	// Reuse the environment's build and module caches before overriding HOME so Go
	// invocations in tests do not populate empty caches inside the temporary home.
	for _, key := range []string{"GOCACHE", "GOMODCACHE"} {
		if os.Getenv(key) != "" {
			continue
		}
		if out, err := exec.Command("go", "env", key).Output(); err == nil {
			if cache := strings.TrimSpace(string(out)); cache != "" {
				_ = os.Setenv(key, cache)
			}
		}
	}

	// Keep commands that use the default ledger path away from the operator's profile.
	home, err := os.MkdirTemp("", "teuet-cli-home-*")
	if err != nil {
		panic(err)
	}
	if err := setTestHome(home); err != nil {
		panic(err)
	}
	// Give package tests a Git identity without replacing an explicit GIT_CONFIG_GLOBAL.
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "alice"},
		{"GIT_AUTHOR_EMAIL", "alice@example.invalid"},
		{"GIT_COMMITTER_NAME", "alice"},
		{"GIT_COMMITTER_EMAIL", "alice@example.invalid"},
	} {
		if err := os.Setenv(kv[0], kv[1]); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func testExecutable(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func requireTestServer(t *testing.T) {
	t.Helper()
	skipOnWindows(t, "the teuet server does not run on Windows")
}

func skipOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

func TestGoCachesSurviveTheTestHome(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("the Go cache fixture requires go on PATH")
	}
	home := filepath.Clean(os.Getenv("HOME"))
	if home == "" || home == "." {
		t.Fatalf("HOME is unset or empty: %q", home)
	}
	for _, key := range []string{"GOCACHE", "GOMODCACHE"} {
		out, err := exec.CommandContext(t.Context(), "go", "env", key).Output()
		if err != nil {
			t.Fatalf("go env %s: %v", key, err)
		}
		cache := filepath.Clean(strings.TrimSpace(string(out)))
		if cache == "" || cache == "." {
			t.Fatalf("go env %s is empty", key)
		}
		rel, err := filepath.Rel(home, cache)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("go env %s = %q lies inside test HOME %q", key, cache, home)
		}
	}
}
