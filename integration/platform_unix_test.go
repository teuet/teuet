//go:build unix

package integration

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func serverTestPlatform() bool {
	// The ledger home must be exactly 0700 (internal/cli/home.go). t.TempDir honors the
	// ambient umask, so a permissive CI umask (022) would create 0755 homes and fail that
	// check. Pin a restrictive umask so private-home tests are environment-independent.
	syscall.Umask(0o077)
	return true
}

func waitWriterLock(t *testing.T, home string) {
	t.Helper()
	lock, err := os.Open(filepath.Join(home, "writer.lock"))
	if err != nil {
		t.Errorf("open writer.lock: %v", err)
		return
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Errorf("close writer.lock: %v", err)
		}
	}()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if err == nil {
			break
		}
		if err != syscall.EINTR {
			t.Errorf("lock writer.lock: %v", err)
			return
		}
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Errorf("unlock writer.lock: %v", err)
	}
}
