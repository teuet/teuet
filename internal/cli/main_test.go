package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/nodeagent"
)

// TestMain pins a restrictive umask for the whole package. The ledger home must be exactly
// 0700 (privateDirectory in home.go), but t.TempDir honors the ambient umask, so a permissive
// CI umask (022) would create 0755 homes and fail that check. Pinning 0077 makes the
// private-home tests environment-independent.
func TestMain(m *testing.M) {
	nodeagent.CurrentMachine = func() nodeagent.Machine { // whatever the host is doing
		return nodeagent.Machine{Cores: 16, MemoryTotal: 64 << 30, MemoryAvailable: 60 << 30}
	}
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
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func requireTestServer(t *testing.T) {
	t.Helper()
	if err := serverSupported(); err != nil {
		t.Skip(err)
	}
}

func TestGoCachesSurviveTheTestHome(t *testing.T) {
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
