//go:build !windows

package nodeagent

import "syscall"

func worktreePathKey(path string) string { return path }

// Git's housekeeping would write the linked objects of a clone once more into a pack of its own.
var cloneConfig = []string{"-c", "maintenance.auto=false"}
var scratchConfig []string

func checkWritable(dir string) error {
	const writeAndSearch = 3
	return syscall.Access(dir, writeAndSearch)
}
