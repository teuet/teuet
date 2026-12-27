//go:build unix

package merge

import (
	"os"
	"syscall"
)

func execRealGit(realGit string, args []string) {
	if err := syscall.Exec(realGit, append([]string{realGit}, args...), os.Environ()); err != nil {
		os.Exit(1)
	}
}
