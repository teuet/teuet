//go:build unix

package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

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
