package testutil

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// ShortTempDir returns the temporary directory, or /tmp when the longest socket path of a
// project space below it (77 bytes) would pass the 107 bytes that Linux allows.
func ShortTempDir() string {
	if dir := os.TempDir(); runtime.GOOS == "windows" || len(dir) <= 30 {
		return dir
	}
	return "/tmp"
}

// SocketDir creates a private directory with room for a Unix socket path,
// regardless of the ambient temporary directory or the test name.
func SocketDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp(ShortTempDir(), "teuet-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A Git process of a stopped node can still write here for a moment.
		err := os.RemoveAll(dir)
		for deadline := time.Now().Add(testcmd.WaitTimeout); err != nil && time.Now().Before(deadline); err = os.RemoveAll(dir) {
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil {
			t.Error(err)
		}
	})
	return dir
}
