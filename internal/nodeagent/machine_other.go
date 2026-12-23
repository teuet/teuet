//go:build !linux

package nodeagent

import "runtime"

// hostMachine reports the host's CPU count on platforms without /proc.
func hostMachine() Machine {
	return Machine{Cores: runtime.NumCPU()}
}
