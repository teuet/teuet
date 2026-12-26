//go:build unix

package cli

import (
	"os"
	"syscall"
	"testing"
)

func setTestUmask() { syscall.Umask(0o077) }

func setTestHome(home string) error { return os.Setenv("HOME", home) }

func requirePOSIXUpgradeCandidate(*testing.T) {}
