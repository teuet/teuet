//go:build linux

package nodeagent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// processStartTime reads pid's kernel-reported start time (clock ticks since boot)
// from /proc/<pid>/stat, field 22. The kernel reassigns that field whenever a pid is
// reused by a new process, so comparing it against a previously recorded value is how
// reapOrphans tells its own process apart from a later, unrelated one with the same
// pid (SPEC §9.11).
func processStartTime(pid int) (uint64, bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// comm (field 2) is parenthesized and may itself contain spaces or parens; the
	// remaining fields start right after its last closing ')'.
	line := string(data)
	close := strings.LastIndexByte(line, ')')
	if close < 0 || close+2 >= len(line) {
		return 0, false
	}
	fields := strings.Fields(line[close+2:])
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

// tempDirOf returns the TMPDIR a process was started with, or "".
func tempDirOf(pid string) string {
	env, _ := os.ReadFile("/proc/" + pid + "/environ")
	for entry := range strings.SplitSeq(string(env), "\x00") {
		if dir, ok := strings.CutPrefix(entry, "TMPDIR="); ok {
			return dir
		}
	}
	return ""
}

// rootProcesses finds the processes that run in one of roots, were started from it or have their
// TMPDIR there. It reads kernel-resolved cwd and exe links, including unlinked paths.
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
		for _, path := range []string{cwd, exe, tempDirOf(e.Name())} {
			if path == "" {
				continue
			}
			path = strings.TrimSuffix(path, " (deleted)")
			for _, root := range roots {
				if root == "" {
					continue
				}
				abs, err := filepath.Abs(root)
				if err == nil && pathWithinDir(path, abs) {
					found = append(found, RootProcess{PID: pid, Path: path})
					break
				}
			}
		}
	}
	return found, nil
}

func killRootProcesses(roots ...string) {
	processes, _ := rootProcesses(roots)
	for _, p := range processes {
		// Verify the path again immediately before signalling to avoid acting on a stale scan.
		now, _ := rootProcesses([]string{p.Path})
		for _, current := range now {
			if current.PID == p.PID {
				_ = syscall.Kill(p.PID, syscall.SIGKILL)
				break
			}
		}
	}
}
