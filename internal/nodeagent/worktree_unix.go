//go:build !windows

package nodeagent

func worktreePathKey(path string) string { return path }

var cloneConfig, scratchConfig []string
