package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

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
			terminateRecorded(row)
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

// A run's directory holds the record of its owner and, beside it, the directory the run sees as
// TMPDIR. So a run that empties or removes its TMPDIR neither loses the record nor frees the name.
const (
	runOwnerName = "owner"
	runTempName  = "tmp"
)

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
		return dir, initRunDir(dir, run.ID, false)
	}
}

func initRunDir(dir string, runID domain.ID, diskFallback bool) error {
	err := cas.RestrictAccess(dir)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, runOwnerName), []byte(runID), 0o600)
	}
	if err == nil {
		err = os.Mkdir(filepath.Join(dir, runTempName), 0o700)
	}
	if short := shortRunDir(dir); err == nil && short != dir {
		err = os.Symlink(dir, short)
		if diskFallback && merge.CheckoutOutOfSpace(err) {
			err = nil
		}
	}
	if err != nil {
		_ = removeTree(dir)
		return err
	}
	return nil
}

const verifierDiskPrefix = ".verifier-"

func (a *agent) verifierDiskDir(runID domain.ID) string {
	m, ok := a.worktrees.(*gitWorktreeManager)
	if !ok || m.baseDir == "" {
		return ""
	}
	base, err := WorktreeRoot(m.baseDir)
	if err != nil {
		return ""
	}
	return filepath.Join(base, verifierDiskPrefix+string(domain.SHA256Hex([]byte(runID))))
}

func makeVerifierDiskDir(dir string, runID domain.ID) error {
	log.Printf("nodeagent: temporary filesystem is full for verifier run %s, using the node worktree directory", runID)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	return initRunDir(dir, runID, true)
}

func runTempDir(dir string) string {
	if short := shortRunDir(dir); short != dir {
		if target, _ := os.Readlink(short); target == dir {
			dir = short
		}
	}
	return filepath.Join(dir, runTempName)
}

func removeEndedRunDir(dir string, runID domain.ID) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}
	ownerPath := filepath.Join(dir, runOwnerName)
	owner, err := os.ReadFile(ownerPath)
	if errors.Is(err, os.ErrNotExist) || err == nil && string(owner) != string(runID) {
		return nil
	}
	if err != nil {
		return err
	}
	short := shortRunDir(dir)
	if target, _ := os.Readlink(short); short != dir && target == dir {
		_ = os.Remove(short)
	}
	return removeRunDir(dir)
}

// Before the first lease, stop leftover adapters (§9.11) and finish interrupted
// checkouts even when the node has no work to claim.
func (a *agent) start(ctx context.Context) {
	a.startOnce.Do(func() {
		_ = reapOrphans(a.registry)
		a.sweepEndedRuns()
		ctx = merge.WithCheckoutNotices(ctx, a.stderr())
		for _, root := range a.repoRoots() {
			if root == "" {
				continue
			}
			if err := merge.RecoverCheckout(ctx, root); err != nil {
				fmt.Fprintf(a.stderr(), "Cannot recover checkout %q: %v\n", root, err)
			}
		}
	})
}

func (a *agent) sweepEndedRuns() {
	rows, _ := a.activeRuns.load()
	var dead []ActiveRun
	var marks []string
	for _, row := range rows {
		if !activeRunAlive(row) {
			dead = append(dead, row)
			if row.Mark != "" {
				marks = append(marks, row.Mark)
			}
		}
	}
	if len(dead) == 0 {
		return
	}
	plugin.EndMarked(marks...)
	for _, row := range dead {
		a.cleanEndedRunDir(row)
	}
}

func (a *agent) cleanEndedRun(row ActiveRun) {
	plugin.EndMarked(row.Mark)
	a.cleanEndedRunDir(row)
}

func (a *agent) cleanEndedRunDir(row ActiveRun) {
	clean := func() bool {
		err := removeEndedRunDir(row.TempDir, row.RunID)
		if row.Role == string(domain.RunVerifier) {
			if disk := a.verifierDiskDir(row.RunID); disk != "" && disk != filepath.FromSlash(row.TempDir) {
				err = errors.Join(err, removeEndedRunDir(disk, row.RunID))
			}
		}
		if err != nil {
			if !row.Ended {
				log.Printf("nodeagent: remove the directory %s of run %s: %v", filepath.ToSlash(row.TempDir), row.RunID, filepath.ToSlash(err.Error()))
			}
			return false
		}
		return true
	}
	if a.activeRuns == nil {
		clean()
		return
	}
	checked := false
	err := a.activeRuns.mutate(func(rows []ActiveRun) ([]ActiveRun, bool) {
		checked = true
		i := slices.IndexFunc(rows, func(r ActiveRun) bool { return r.RunID == row.RunID })
		if i >= 0 && (rows[i].Mark != row.Mark || rows[i].NodePID != row.NodePID || rows[i].NodeStartTime != row.NodeStartTime) {
			return rows, false
		}
		if i < 0 {
			if clean() {
				return rows, false
			}
			row.Ended = true
			return append(rows, row), true
		}
		row.Ended = rows[i].Ended
		if clean() {
			return slices.Delete(rows, i, i+1), true
		}
		rows[i].Ended = true
		return rows, !row.Ended
	})
	if err != nil && !checked {
		clean()
	}
}
