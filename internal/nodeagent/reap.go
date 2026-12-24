package nodeagent

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// reapGrace is how long a reaped process group is given to exit after SIGTERM before
// it is SIGKILLed. It is a var so tests can shorten it; there is no runtime knob.
var reapGrace = 10 * time.Second

// reapPollInterval is how often terminateGroup checks whether a signaled group has
// exited, while waiting out reapGrace.
var reapPollInterval = 20 * time.Millisecond

// processIdentityAlive reports whether pid is still the recorded process.
// When startTime is non-zero, it requires the kernel-reported start time to match so
// a recycled pid is never mistaken for the original process.
func processIdentityAlive(pid int, startTime uint64) bool {
	if pid <= 0 {
		return false
	}
	if startTime != 0 {
		start, ok := processStartTime(pid)
		return ok && start == startTime
	}
	return processAlive(pid)
}

func rowNodeAlive(row registryRow) bool {
	return processIdentityAlive(row.NodePID, row.NodeStartTime)
}

func rowAdapterAlive(row registryRow) bool {
	return processGroupAlive(row.PGID) && processIdentityAlive(row.PID, row.StartTime)
}

// reapOrphans reads the node's adapter process registry and reaps every row whose owning
// node process is no longer alive and whose adapter is still the same process recorded:
// a SIGTERM, then (after reapGrace) a SIGKILL, to the whole process group (SPEC §9.11).
// Rows owned by a live node process are skipped and kept in the registry so a new node
// process can start while an old one drains. A row whose process group no longer exists
// or whose pid now belongs to a different process is dropped without signaling.
func reapOrphans(reg *processRegistry) error {
	if reg == nil {
		return nil
	}
	rows, err := reg.load()
	if err != nil || len(rows) == 0 {
		return err
	}
	type rowKey struct {
		runID     domain.ID
		pid       int
		startTime uint64
	}
	drop := make(map[rowKey]bool)
	for _, row := range rows {
		if rowNodeAlive(row) {
			continue
		}
		if rowAdapterAlive(row) {
			terminateGroup(row.PGID)
		}
		drop[rowKey{row.RunID, row.PID, row.StartTime}] = true
	}
	if len(drop) == 0 {
		return nil
	}
	return reg.mutate(func(current []registryRow) ([]registryRow, bool) {
		n := len(current)
		current = slices.DeleteFunc(current, func(row registryRow) bool {
			return drop[rowKey{row.RunID, row.PID, row.StartTime}]
		})
		return current, len(current) != n
	})
}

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

// A run's directory holds the record of its owner and, beside it, the directory the run sees as
// TMPDIR. So a run that empties or removes its TMPDIR neither loses the record nor frees the name.
const (
	runOwnerName = "owner"
	runTempName  = "tmp"
)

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

// makeRunDir makes a 0700 directory below the node's TMPDIR, reusing the lowest free number.
// Go caches a test result with the TMPDIR it saw, so checks must see few different ones.
func makeRunDir(run domain.Run) (string, error) {
	base, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	name := "teuet-" + string(run.Role) + "-"
	for n := 1; ; n++ {
		dir := filepath.Join(base, name+strconv.Itoa(n))
		err := os.Mkdir(dir, 0o700)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		err = os.WriteFile(filepath.Join(dir, runOwnerName), []byte(run.ID), 0o600)
		if err == nil {
			err = os.Mkdir(filepath.Join(dir, runTempName), 0o700)
		}
		if short := shortRunDir(dir); err == nil && short != dir {
			err = os.Symlink(dir, short)
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
		return dir, nil
	}
}

// removeRunDir stops the processes that still use the directory of a run and removes it. It
// leaves alone what is no directory or does not name the run as its owner.
func removeRunDir(dir string, runID domain.ID) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return
	}
	owner, err := os.ReadFile(filepath.Join(dir, runOwnerName))
	if err != nil || string(owner) != string(runID) {
		return
	}
	roots, short := []string{dir}, shortRunDir(dir)
	if target, _ := os.Readlink(short); short != dir && target == dir {
		roots = append(roots, short)
	}
	// A signal takes a moment, and a process just being started is not found yet: look again until
	// none is left. Only then may the name become free for another run.
	for range 100 {
		if left, _ := rootProcesses(roots); len(left) == 0 {
			break
		}
		killRootProcesses(roots...)
		time.Sleep(reapPollInterval)
	}
	if len(roots) == 2 {
		_ = os.Remove(short)
	}
	if err := removeTree(dir); err != nil {
		log.Printf("nodeagent: remove the directory %s of run %s: %v", dir, runID, err)
	}
}

// reapLeftovers clears, before the first lease, what a killed process of this node left: its
// adapters, then the directories of its runs (SPEC §9.11).
func (a *agent) reapLeftovers() {
	_ = reapOrphans(a.registry)
	rows, _ := a.activeRuns.load()
	for _, row := range rows {
		if !activeRunAlive(row) {
			removeRunDir(row.TempDir, row.RunID)
			_ = a.activeRuns.forget(row.RunID)
		}
	}
}
