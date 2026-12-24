package testutil

import (
	"os"
	"testing"
	"time"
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
		// A Git process of a stopped node can still write here for a moment.
		err := os.RemoveAll(dir)
		for deadline := time.Now().Add(WaitTimeout); err != nil && time.Now().Before(deadline); err = os.RemoveAll(dir) {
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil {
			t.Error(err)
		}
	})
	return dir
}
