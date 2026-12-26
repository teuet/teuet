//go:build unix

package nodeagent

import (
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// processGroupAlive reports whether any process still belongs to pgid.
func processGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	return syscall.Kill(-pgid, 0) == nil
}

// processAlive reports whether pid exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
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

func lockFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			break
		}
		if err != syscall.EINTR {
			_ = f.Close()
			return nil, err
		}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// Unix socket paths have at most 103 bytes on macOS and 107 on Linux, and a run's tools bind sockets
// with names up to socketNameLen bytes inside TMPDIR.
const (
	maxTmpdirSocketPath = 103
	socketNameLen       = 40
)

func shortRunDir(dir string) string {
	if len(filepath.Join(dir, runTempName))+1+socketNameLen <= maxTmpdirSocketPath {
		return dir
	}
	return "/tmp/t-" + string(domain.SHA256Hex([]byte(dir)))[:16]
}

func terminateRecorded(row registryRow) { terminateGroup(row.PGID) }

func removeRunDir(dir string) error { return removeTree(dir) }

// reapGrace is how long a reaped process group is given to exit after SIGTERM before
// it is SIGKILLed. It is a var so tests can shorten it; there is no runtime knob.
var reapGrace = 10 * time.Second

// reapPollInterval is how often terminateGroup checks whether a signaled group has
// exited, while waiting out reapGrace.
var reapPollInterval = 20 * time.Millisecond

// terminateGroup sends SIGTERM to pgid, waits up to reapGrace for it to exit, and
// SIGKILLs it if it has not.
func terminateGroup(pgid int) {
	signalGroup(pgid, signalTerm)
	deadline := time.Now().Add(reapGrace)
	for time.Now().Before(deadline) {
		if !processGroupAlive(pgid) {
			return
		}
		time.Sleep(reapPollInterval)
	}
	signalGroup(pgid, signalKill)
}

// groupSignal is the small, OS-independent set of signals terminateGroup sends; the
// unix and non-unix builds map it to their own signal type (or a no-op).
type groupSignal int

const (
	signalTerm groupSignal = iota
	signalKill
)
