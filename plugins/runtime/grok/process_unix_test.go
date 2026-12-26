//go:build unix

package main

import (
	"errors"
	"syscall"
	"testing"
)

func requireUnixFixture(testing.TB) {}

func fakeProcessGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
