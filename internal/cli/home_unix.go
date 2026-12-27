//go:build unix

package cli

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// privateDirectory names the directory it rejects, since it checks any directory a
// caller must keep private (the ledger home, but also a node token file's own parent,
// an exported artifact's destination, and others): a bare "ledger home" message would
// misattribute the failure when the directory in question is not actually the ledger
// home.
func privateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || !owned(info) {
		return fmt.Errorf("%s must be a directory owned by the current user with mode 0700", path)
	}
	return nil
}

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func openPrivate(path string, flags int) (*os.File, error) {
	file, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !owned(info)) {
		err = errors.New("ledger files must be regular files accessible only by their owner")
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// listenLocked is called only while the ledger writer lock is held.
func listenLocked(home string) (*net.UnixListener, error) {
	path := filepath.Join(home, socketName)
	if limit := len(syscall.RawSockaddrUnix{}.Path) - 1; len(path) > limit {
		return nil, fmt.Errorf("Unix socket path is too long for directory %q (%d bytes, limit %d)", home, len(path), limit)
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 || !owned(info) {
			return nil, errors.New("watch socket path is occupied by another file")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func lockHandle(file *os.File, exclusive bool) error {
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errWriterActive
	}
	return err
}

func serverSupported() error { return nil }
