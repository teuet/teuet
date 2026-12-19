//go:build unix

package nodeagent

import "syscall"

// processGroupAlive reports whether any process still belongs to pgid.
func processGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	return syscall.Kill(-pgid, 0) == nil
}

func signalGroup(pgid int, sig groupSignal) {
	if pgid <= 0 {
		return
	}
	switch sig {
	case signalTerm:
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	case signalKill:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}
