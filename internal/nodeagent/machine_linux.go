//go:build linux

package nodeagent

import (
	"os"
	"runtime"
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
	return m
}
