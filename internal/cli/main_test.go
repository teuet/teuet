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
//
// It also points TEUET_HOME at an empty directory, so a command run without --home never
// reaches the operator's real home: a fleet worker runs with TEUET_HOME set, and `node run`
// there would start a live node agent under the joined node's identity.
func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	home, err := os.MkdirTemp("", "teuet-cli-home-*")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("TEUET_HOME", home); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
