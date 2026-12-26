package plugin

import (
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// EndMarked ends every process that carries mark: SIGTERM, and SIGKILL after 250 ms. It returns
// when none is left, and reports false where processes cannot be found by their mark.
func EndMarked(mark string) bool {
	if mark == "" {
		return true
	}
	// A process that is just being started shows no environment for a moment, so look twice.
	for round, clear := 0, 0; clear < 2; round++ {
		if round == 100 {
			log.Printf("plugin: processes of a run did not end after SIGKILL")
			break
		}
		sig := syscall.SIGTERM
		if round >= 12 {
			sig = syscall.SIGKILL
		}
		found, err := signalMarked(mark, sig)
		if err != nil {
			return false
		}
		if clear++; found {
			clear = 0
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

func signalMarked(mark string, sig syscall.Signal) (found bool, err error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !hasMark(pid, mark) {
			continue
		}
		// The handle stays with this process when its number is used again, so read the mark
		// again under it.
		p, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if hasMark(pid, mark) {
			found = true
			_ = p.Signal(sig)
		}
		_ = p.Release()
	}
	return found, nil
}

func hasMark(pid int, mark string) bool {
	return slices.Contains(processMarks("/proc/"+strconv.Itoa(pid)), mark)
}

func processMarks(dir string) []string {
	env, _ := os.ReadFile(dir + "/environ")
	return marksIn(strings.Split(string(env), "\x00"))
}
