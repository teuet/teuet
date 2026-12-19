//go:build !linux

package nodeagent

import "fmt"

// processStartTime has no portable non-Linux implementation; reapOrphans treats an
// unverifiable row the same as an unrelated process and leaves it alone (K1).
func processStartTime(int) (uint64, bool) { return 0, false }

func rootProcesses([]string) ([]RootProcess, error) {
	return nil, fmt.Errorf("/proc scan unavailable on this platform")
}
func killRootProcesses(...string) {}
