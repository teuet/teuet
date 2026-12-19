package testutil

import (
	"os"
	"testing"
)

// SocketDir creates a private directory with room for a Unix socket path,
// regardless of the ambient temporary directory or the test name.
func SocketDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "teuet-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}
