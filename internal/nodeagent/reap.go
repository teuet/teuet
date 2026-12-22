package nodeagent

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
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

// runTmpdirOwnerFile is written inside a run's temporary directory and holds the run's
// sanitized id, so a sweep removes only directories this run created.
const runTmpdirOwnerFile = "owner"

// maxTmpdirSocketPath is the longest TMPDIR-plus-socket path the run environment may
// produce: unix socket paths are capped at 108 bytes (sun_path), and a run's tools
// bind sockets with names up to socketNameLen bytes inside TMPDIR.
const (
	maxTmpdirSocketPath = 100
	socketNameLen       = 40
)

// runTmpdir is the short, per-run TMPDIR for the sanitized run id. It lives outside the
// long worktree and state paths so unix socket paths fit (see maxTmpdirSocketPath).
func runTmpdir(id string) string {
	if len(id) > 8 {
		id = id[:8]
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return filepath.Join(xdg, "teuet", id)
	}
	return filepath.Join("/tmp", "teuet-run-"+id)
}

// prepareRunTmpdir creates the run's 0700 TMPDIR and records the run as its owner.
func prepareRunTmpdir(id string) (string, error) {
	dir := runTmpdir(id)
	if len(dir)+1+socketNameLen > maxTmpdirSocketPath {
		return "", fmt.Errorf("run tmpdir %q is too long for unix sockets", dir)
	}
	removeRunTmpdir(id) // a leftover of an earlier attempt at this same run
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, runTmpdirOwnerFile), []byte(id), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// removeRunTmpdir stops the processes still using the run's TMPDIR and removes it. A
// directory whose owner record names another run is left alone.
func removeRunTmpdir(id string) {
	dir := runTmpdir(id)
	owner, err := os.ReadFile(filepath.Join(dir, runTmpdirOwnerFile))
	if err != nil || string(owner) != id {
		return
	}
	killRootProcesses(dir)
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			if info, err := d.Info(); err == nil && info.Mode().Perm()&0o200 == 0 {
				_ = os.Chmod(path, info.Mode().Perm()|0o200)
			}
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("nodeagent: remove run tmpdir %s: %v", dir, err)
	}
}
