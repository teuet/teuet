//go:build unix

package cli

import (
	"os"
	"syscall"
)

func setTestUmask() { syscall.Umask(0o077) }

func setTestHome(home string) error { return os.Setenv("HOME", home) }
