//go:build linux

package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func inspectProcessTree(_ context.Context, rootPID int) *hostedProcesses {
	return inspectPIDs(context.Background(), linuxProcessTree(rootPID))
}

func inspectPIDs(_ context.Context, pids []int) *hostedProcesses {
	if len(pids) == 0 {
		return nil
	}
	return &hostedProcesses{
		pids:         pids,
		startTokenFn: linuxStartToken,
		runsWaitFn:   linuxRunsL3Wait,
		loadOpenFiles: func() []string {
			return linuxOpenFiles(pids)
		},
	}
}

func processStartToken(_ context.Context, pid int) (string, bool) {
	return linuxStartToken(pid)
}

func linuxStartToken(pid int) (string, bool) {
	start, ok := processStartTime(pid)
	if !ok {
		return "", false
	}
	return strconv.FormatUint(start, 10), true
}

func linuxProcessTree(pid int) []int {
	if pid <= 0 {
		return nil
	}
	tree := map[int][]int{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	for _, e := range entries {
		childPID, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// Field 4 (after the `(comm)` field, which may itself contain spaces/parens) is the
		// parent PID.
		closeParen := strings.LastIndexByte(string(data), ')')
		if closeParen < 0 {
			continue
		}
		fields := strings.Fields(string(data)[closeParen+1:])
		if len(fields) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		tree[ppid] = append(tree[ppid], childPID)
	}
	pids := []int{pid}
	seen := map[int]bool{pid: true}
	for i := 0; i < len(pids); i++ {
		for _, child := range tree[pids[i]] {
			if !seen[child] {
				pids = append(pids, child)
				seen[child] = true
			}
		}
	}
	return pids
}

func linuxRunsL3Wait(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return false
	}
	return hasL3WaitArgs(strings.Split(strings.TrimRight(string(data), "\x00"), "\x00"))
}

func linuxOpenFiles(pids []int) []string {
	var files []string
	seen := map[string]bool{}
	for _, pid := range pids {
		dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		fds, _ := os.ReadDir(dir)
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil || !filepath.IsAbs(target) || seen[target] {
				continue
			}
			seen[target] = true
			files = append(files, target)
		}
	}
	return files
}
