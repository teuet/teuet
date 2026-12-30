//go:build linux

package nodeagent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// processStartTime reads pid's kernel-reported start time (clock ticks since boot)
// from /proc/<pid>/stat, field 22. The kernel reassigns that field whenever a pid is
// reused by a new process, so comparing it against a previously recorded value is how
// reapOrphans tells its own process apart from a later, unrelated one with the same
// pid (SPEC §9.11).
func processStartTime(pid int) (uint64, bool) {
	fields := processStat(pid)
	const starttimeField = 19 // field 22 overall, 0-based after dropping pid and comm
	if len(fields) <= starttimeField || fields[0] == "Z" || fields[0] == "X" {
		return 0, false
	}
	v, err := strconv.ParseUint(fields[starttimeField], 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func processStat(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	// comm (field 2) is parenthesized and may itself contain spaces or parens; the
	// remaining fields start right after its last closing ')'.
	line := string(data)
	close := strings.LastIndexByte(line, ')')
	if close < 0 || close+2 >= len(line) {
		return nil
	}
	return strings.Fields(line[close+2:])
}

// rootProcesses finds the processes that run in one of roots or were started from it. It reads
// kernel-resolved cwd and exe links, including unlinked paths.
func rootProcesses(roots []string) ([]RootProcess, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var found []RootProcess
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		cwd, _ := os.Readlink("/proc/" + e.Name() + "/cwd")
		exe, _ := os.Readlink("/proc/" + e.Name() + "/exe")
		for _, path := range []string{cwd, exe} {
			if path == "" {
				continue
			}
			path = strings.TrimSuffix(path, " (deleted)")
			for _, root := range roots {
				if root == "" {
					continue
				}
				abs, err := filepath.Abs(realPath(root))
				if err == nil && pathWithinDir(path, abs) {
					found = append(found, RootProcess{PID: pid, Path: path})
					break
				}
			}
		}
	}
	return found, nil
}
