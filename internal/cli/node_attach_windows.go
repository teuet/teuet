package cli

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/teuet/teuet/internal/domain"
	"golang.org/x/sys/windows"
)

func tryAttachInputLock(file *os.File) (bool, error) {
	// Lock beyond the PID so read-only followers can still read it.
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, &windows.Overlapped{OffsetHigh: 1})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

func lockAttachPublication(stateDir string) (*os.File, error) {
	file, err := openPrivate(filepath.Join(stateDir, "attach-publication.lock"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{}); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func openAttachTmuxWindow(string, domain.ID) error { return nodeOptionsSupported(false, true) }
