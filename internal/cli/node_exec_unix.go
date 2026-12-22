//go:build unix

package cli

import (
	"os"
	"syscall"
)

func replaceNodeProcess(path string) error {
	return syscall.Exec(path, os.Args, os.Environ())
}
