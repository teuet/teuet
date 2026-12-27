//go:build linux

package nodeagent

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/plugin"
)

// hostMachine reads the live CPU set, system memory, and pressure from /proc.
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
	m.memoryFull60, m.MemoryPressureUnavailable = readPressure("/proc/pressure/memory", "full")
	m.cpuSome60, m.CPUPressureUnavailable = readPressure("/proc/pressure/cpu", "some")
	return m
}

func readPressure(path, stall string) (*float64, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err.Error()
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != stall {
			continue
		}
		if value, ok := strings.CutPrefix(fields[2], "avg60="); ok {
			if average, err := strconv.ParseFloat(value, 64); err == nil && average >= 0 && average <= 100 {
				return &average, ""
			}
		}
	}
	return nil, fmt.Sprintf("missing or invalid %s avg60 in %s", stall, path)
}
