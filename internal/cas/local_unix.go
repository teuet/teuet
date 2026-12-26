//go:build unix

package cas

import (
	"errors"
	"os"
	"syscall"
)

// SyncDir fsyncs a directory so renames and unlinks inside it are durable.
func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	if errors.Is(syncErr, syscall.EINVAL) {
		syncErr = nil
	}
	return errors.Join(syncErr, dir.Close())
}

// OpenNoFollow opens a file without following a link at name.
func OpenNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// RetrySharing calls fn directly on systems where an open file can be removed.
func RetrySharing(fn func() error) error { return fn() }

// RestrictAccess leaves the mode set by the caller in effect.
func RestrictAccess(string) error { return nil }
