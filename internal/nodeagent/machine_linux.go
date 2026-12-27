//go:build linux

package nodeagent

import (
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/plugin"
)

// hostMachine reads this process's live CPU set and system memory from /proc.
func hostMachine() Machine {
	m := Machine{Cores: runtime.NumCPU(), runMemory: plugin.RunMemory}
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			if rest, ok := strings.CutPrefix(line, "Cpus_allowed_list:"); ok {
				if n := parseCPUList(rest); n > 0 {
					m.CPUSet = n
				}
				break
			}
		}
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		m.MemoryTotal, m.MemoryAvailable = parseMemInfo(data)
	}
	readMemoryPressure("/proc/pressure/memory", &m)
	return m
}

func readMemoryPressure(path string, m *Machine) {
	data, err := os.ReadFile(path)
	if err != nil {
		m.MemoryPressureUnavailable = err.Error()
		return
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "full" {
			continue
		}
		if value, ok := strings.CutPrefix(fields[2], "avg60="); ok {
			if full, err := strconv.ParseFloat(value, 64); err == nil && full >= 0 && full <= 100 {
				m.memoryFull60 = &full
				return
			}
		}
	}
	m.MemoryPressureUnavailable = "missing or invalid full avg60 in " + path
}
