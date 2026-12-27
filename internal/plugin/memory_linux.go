package plugin

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// RunMemory totals proportional set size for each run's marked processes and their descendants.
func RunMemory(marks []string) (map[string]uint64, error) {
	return runMemory("/proc", marks)
}

func runMemory(proc string, marks []string) (map[string]uint64, error) {
	totals := make(map[string]uint64, len(marks))
	for _, mark := range marks {
		totals[mark] = 0
	}
	if len(marks) == 0 {
		_, err := readPSS(proc + "/self")
		return totals, err
	}
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, errors.New("cannot list processes")
	}
	minStart := uint64(0)
	if proc == "/proc" {
		minStart = minMarkStart(marks)
	}
	children := map[int][]int{}
	owners := map[int]string{}
	var queue []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		dir := proc + "/" + entry.Name()
		if !sameUser(dir) {
			continue
		}
		state, parent, startTime, ok := readProcStat(dir)
		if !ok || state == "Z" || state == "X" {
			continue
		}
		if minStart > 0 && startTime > 0 && startTime < minStart {
			continue
		}
		children[parent] = append(children[parent], pid)
		for _, mark := range slices.Backward(cachedProcessMarks(proc, dir, pid, startTime)) {
			if _, tracked := totals[mark]; tracked {
				owners[pid] = mark
				queue = append(queue, pid)
				break
			}
		}
	}
	if proc == "/proc" {
		pruneProcCache(entries)
	}
	for i := 0; i < len(queue); i++ {
		pid := queue[i]
		mark := owners[pid]
		for _, child := range children[pid] {
			if _, owned := owners[child]; !owned {
				owners[child] = mark
				queue = append(queue, child)
			}
		}
		pss, err := readPSS(proc + "/" + strconv.Itoa(pid))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // the process has exited
		}
		if err != nil {
			return nil, err
		}
		totals[mark] += pss

	}
	return totals, nil
}

func readPSS(dir string) (uint64, error) {
	data, err := os.ReadFile(dir + "/smaps_rollup")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, statErr := os.Stat(dir + "/stat"); statErr == nil {
				return 0, errors.New("process PSS is unavailable")
			}
		}
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return 0, err
		}
		return 0, errors.New("cannot read process PSS")
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "Pss:"); ok {
			fields := strings.Fields(value)
			if len(fields) == 2 && fields[1] == "kB" {
				if kb, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
					return kb * 1024, nil
				}
			}
			break
		}
	}
	return 0, errors.New("process PSS is unavailable")
}
