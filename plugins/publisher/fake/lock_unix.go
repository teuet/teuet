//go:build unix

package main

import (
	"errors"
	"os"
	"syscall"
)

// lock keeps a call of the node and the people outside from overwriting each other's change.
func (s store) lock() (unlock func(), err error) {
	if err := os.MkdirAll(s.path(), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.path("lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
