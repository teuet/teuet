//go:build unix

package testutil

import (
	"errors"
	"syscall"
)

// ProcessGone reports whether a process ID no longer belongs to a live process.
func ProcessGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
