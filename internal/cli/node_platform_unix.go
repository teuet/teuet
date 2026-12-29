//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/teuet/teuet/internal/domain"
)

func quoteJoinHome(home string) string { return domain.ShellQuote(home) }

func freeDiskBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

func projectFileID(path string) (device, inode uint64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	device, inode = statFileID(info)
	return device, inode, nil
}

func statFileID(info os.FileInfo) (device, inode uint64) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Dev), uint64(stat.Ino)
	}
	return 0, 0
}

// resolveExecutable reports the resolved path of cmd if it both resolves (via PATH when
// it is a bare name) and is executable, matching what os/exec will actually run.
func resolveExecutable(cmd string) (string, error) {
	if !strings.Contains(cmd, string(os.PathSeparator)) {
		return exec.LookPath(cmd)
	}
	info, err := os.Stat(cmd)
	if err != nil {
		return "", err
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", cmd)
	}
	return cmd, nil
}

func tempPathTooLong(dir string) bool { return len(dir)+socketHeadroom >= unixSocketPathLimit }

func nodeOptionsSupported(bool, bool) error { return nil }

func platformToolChecks(context.Context, nodeRunConfig) []doctorCheck {
	return []doctorCheck{checkPathTool("sh"), checkPathTool("git")}
}

func platformWriteChecks(string, nodeRunConfig) []doctorCheck { return nil }

// hideTerminalInput turns off the echo of the terminal on stdin until restore runs.
func setupTerminal(input *os.File) bool {
	cmd := exec.Command("stty", "-g")
	cmd.Stdin = input
	return cmd.Run() == nil
}

func hideTerminalInput() (restore func(), err error) {
	stty := func(args ...string) ([]byte, error) {
		cmd := exec.Command("stty", args...)
		cmd.Stdin = os.Stdin
		return cmd.Output()
	}
	state, err := stty("-g")
	if err != nil {
		return nil, errNoTerminal
	}
	if _, err := stty("-echo"); err != nil {
		return nil, errors.New("could not turn off terminal echo")
	}
	return func() { stty(strings.TrimSpace(string(state))) }, nil
}
