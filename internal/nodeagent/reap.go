package nodeagent

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"
)

// reapGrace is how long a reaped process group is given to exit after SIGTERM before
// it is SIGKILLed. It is a var so tests can shorten it; there is no runtime knob.
var reapGrace = 10 * time.Second

// reapPollInterval is how often terminateGroup checks whether a signaled group has
// exited, while waiting out reapGrace.
var reapPollInterval = 20 * time.Millisecond

// reapOrphans reads the node's adapter process registry and reaps every row that is
// still the same process the node recorded: a SIGTERM, then (after reapGrace) a
// SIGKILL, to the whole process group (SPEC §9.11). A row whose process group no
// longer exists is simply dropped. A row whose pid now belongs to a different process
// — its start time no longer matches what was recorded — is also dropped, but no
// signal is ever sent for it: the node touches only processes it recorded itself, and
// an unknown process is never killed (K1). It must run before the node claims its
// first lease; the lease that a reaped run held is not this function's concern — with
// no heartbeat from this (restarted) node for it, L0's existing lease-expiry sweep
// (§8.4) reclaims it as lease_lost on its own.
func reapOrphans(reg *processRegistry) error {
	if reg == nil {
		return nil
	}
	rows, err := reg.load()
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, row := range rows {
		if !processGroupAlive(row.PGID) {
			continue
		}
		if start, ok := processStartTime(row.PID); ok && start == row.StartTime {
			terminateGroup(row.PGID)
		}
	}
	return reg.rewrite(nil)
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
