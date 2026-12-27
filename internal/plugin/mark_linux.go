package plugin

import (
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type procMarkEntry struct {
	startTime uint64
	exe       string
	marks     []string
}

var (
	myUID = uint32(os.Geteuid())

	markMu      sync.Mutex
	markStarted = map[string]uint64{}
	procCache   = map[int]procMarkEntry{}

	// environReads counts /proc/<pid>/environ reads for tests in this package.
	environReads atomic.Int64
)

func recordMarkStart(mark string) {
	ticks := bootTicks()
	if ticks == 0 {
		return
	}
	markMu.Lock()
	defer markMu.Unlock()
	if len(markStarted) >= 4096 {
		cutoff := ticks - min(ticks, 24*3600*100)
		for k, v := range markStarted {
			if v < cutoff {
				delete(markStarted, k)
			}
		}
	}
	markStarted[mark] = ticks
}

func minMarkStart(marks []string) uint64 {
	markMu.Lock()
	defer markMu.Unlock()
	var minStart uint64
	for _, m := range marks {
		start, ok := markStarted[m]
		if !ok || start == 0 {
			return 0
		}
		if minStart == 0 || start < minStart {
			minStart = start
		}
	}
	return minStart
}

func bootTicks() uint64 {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	field, _, _ := strings.Cut(string(data), " ")
	secStr, fracStr, _ := strings.Cut(field, ".")
	sec, err := strconv.ParseUint(secStr, 10, 64)
	if err != nil {
		return 0
	}
	var centi uint64
	if len(fracStr) >= 2 {
		centi, _ = strconv.ParseUint(fracStr[:2], 10, 64)
	} else if len(fracStr) == 1 {
		centi, _ = strconv.ParseUint(fracStr, 10, 64)
		centi *= 10
	}
	// Subtract 1 tick (10 ms) so a process started in the same centisecond is never skipped.
	ticks := sec*100 + centi
	if ticks > 0 {
		return ticks - 1
	}
	return 0
}

func sameUser(dir string) bool {
	var st syscall.Stat_t
	return syscall.Stat(dir, &st) == nil && st.Uid == myUID
}

func readProcStat(dir string) (state string, ppid int, startTime uint64, ok bool) {
	data, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return "", 0, 0, false
	}
	// The command name can contain spaces and parentheses; remaining fields follow the last ')'.
	line := string(data)
	close := strings.LastIndexByte(line, ')')
	if close < 0 || close+2 >= len(line) {
		return "", 0, 0, false
	}
	fields := strings.Fields(line[close+2:])
	if len(fields) < 2 {
		return "", 0, 0, false
	}
	ppid, _ = strconv.Atoi(fields[1])
	const startTimeField = 19 // field 22 overall, 0-based after pid and comm
	if len(fields) > startTimeField {
		startTime, _ = strconv.ParseUint(fields[startTimeField], 10, 64)
	}
	return fields[0], ppid, startTime, true
}

func cachedProcessMarks(proc, dir string, pid int, startTime uint64) []string {
	if proc != "/proc" || startTime == 0 {
		return processMarks(dir)
	}
	exe, err := os.Readlink(dir + "/exe")
	if err != nil || exe == "" {
		return processMarks(dir)
	}
	markMu.Lock()
	entry, ok := procCache[pid]
	markMu.Unlock()
	if ok && entry.startTime == startTime && entry.exe == exe {
		return entry.marks
	}
	marks, nonEmpty := readProcessMarks(dir)
	if nonEmpty {
		markMu.Lock()
		procCache[pid] = procMarkEntry{startTime: startTime, exe: exe, marks: marks}
		markMu.Unlock()
	}
	return marks
}

func pruneProcCache(entries []os.DirEntry) {
	markMu.Lock()
	if len(procCache) < 4096 {
		markMu.Unlock()
		return
	}
	markMu.Unlock()
	live := make(map[int]struct{}, len(entries))
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			live[pid] = struct{}{}
		}
	}
	markMu.Lock()
	for pid := range procCache {
		if _, ok := live[pid]; !ok {
			delete(procCache, pid)
		}
	}
	markMu.Unlock()
}

// EndMarked ends every process that carries any of marks: SIGTERM, and SIGKILL after 250 ms. It
// returns when none is left, and reports false where processes cannot be found by their mark.
func EndMarked(marks ...string) bool {
	var want []string
	for _, mark := range marks {
		if mark != "" {
			want = append(want, mark)
		}
	}
	if len(want) == 0 {
		return true
	}
	minStart := minMarkStart(want)
	started := time.Now()
	// A process that is just being started shows no environment for a moment, so look twice.
	for round, clear := 0, 0; clear < 2; round++ {
		elapsed := time.Since(started)
		if round > 0 && elapsed >= 2*time.Second {
			log.Printf("plugin: processes of a run did not end after SIGKILL")
			break
		}
		sig := syscall.SIGTERM
		if elapsed >= 250*time.Millisecond {
			sig = syscall.SIGKILL
		}
		found, err := signalMarked(want, minStart, sig)
		if err != nil {
			return false
		}
		if clear++; found {
			clear = 0
		}
		if clear >= 2 {
			break
		}
		wait := 20 * time.Millisecond
		if found && round > 0 {
			wait = 50 * time.Millisecond
		}
		time.Sleep(wait)
	}
	return true
}

func signalMarked(want []string, minStart uint64, sig syscall.Signal) (found bool, err error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	self := os.Getpid()
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		dir := "/proc/" + e.Name()
		if !sameUser(dir) {
			continue
		}
		state, _, startTime, ok := readProcStat(dir)
		if !ok || state == "Z" || state == "X" {
			continue
		}
		if minStart > 0 && startTime > 0 && startTime < minStart {
			continue
		}
		if !hasAnyMark(cachedProcessMarks("/proc", dir, pid, startTime), want) {
			continue
		}
		// The handle stays with this process when its number is used again, so read the mark
		// again under it.
		p, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if hasAnyMark(processMarks(dir), want) {
			found = true
			_ = p.Signal(sig)
		}
		_ = p.Release()
	}
	pruneProcCache(entries)
	return found, nil
}

func hasAnyMark(marks, want []string) bool {
	for _, m := range want {
		if slices.Contains(marks, m) {
			return true
		}
	}
	return false
}

func processMarks(dir string) []string {
	marks, _ := readProcessMarks(dir)
	return marks
}

func readProcessMarks(dir string) ([]string, bool) {
	environReads.Add(1)
	env, err := os.ReadFile(dir + "/environ")
	if err != nil || len(env) == 0 {
		return nil, false
	}
	return marksIn(strings.Split(string(env), "\x00")), true
}
