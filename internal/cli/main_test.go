package cli

import (
	"os"
	"syscall"
	"testing"
)

// TestMain pins a restrictive umask for the whole package. The ledger home must be exactly
// 0700 (privateDirectory in home.go), but t.TempDir honors the ambient umask, so a permissive
// CI umask (022) would create 0755 homes and fail that check. Pinning 0077 makes the
// private-home tests environment-independent.
func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	for _, key := range []string{"TEUET_L3_SESSION", "TEUET_HOME", "TEUET_HOST_L3_MEMBER"} {
		if err := os.Unsetenv(key); err != nil {
			panic(err)
		}
	}

	// Keep commands that use the default ledger path away from the operator's profile.
	home, err := os.MkdirTemp("", "teuet-cli-home-*")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("HOME", home); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
