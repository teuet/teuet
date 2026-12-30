package nodeagent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// registryFileName is the node-local adapter process registry, written 0600 under
// Config.StateDir (SPEC §9.11).
const registryFileName = "adapter-processes.json"

// registryRow records one adapter process group the node started to execute a run
// still in flight, so a node restarted after a crash can recognize and reap it.
// PGID equals the leader's own PID (detachedCommand makes it its own group leader);
// StartTime is the leader's OS-reported start time, which pins the row to that exact
// process and not to whatever later reuses its pid (SPEC §9.11).
type registryRow struct {
	RunID         domain.ID `json:"run_id"`
	LeaseEpoch    int64     `json:"lease_epoch"`
	PGID          int       `json:"pgid"`
	PID           int       `json:"pid"`
	StartTime     uint64    `json:"pid_start_time"`
	NodePID       int       `json:"node_pid,omitempty"`
	NodeStartTime uint64    `json:"node_start_time,omitempty"`
}

// rowRegistry is one small node-local list kept across process restarts: a JSON array
// file of T, one row per run, replaced atomically on every change. Concurrent node
// processes sharing StateDir serialize mutations through mu and a lock file. A nil
// *rowRegistry (Config.StateDir unset) makes every method a no-op, so the feature is
// opt-in and costs nothing when disabled.
type rowRegistry[T any] struct {
	mu    sync.Mutex
	path  string
	runID func(T) domain.ID
}

// newRowRegistry returns the registry in the named file under stateDir, or nil if
// stateDir is empty.
func newRowRegistry[T any](stateDir, name string, runID func(T) domain.ID) *rowRegistry[T] {
	if stateDir == "" {
		return nil
	}
	return &rowRegistry[T]{path: filepath.Join(stateDir, name), runID: runID}
}

// load returns the rows, treating a missing or empty file as none.
func (r *rowRegistry[T]) load() ([]T, error) {
	if r == nil {
		return nil, nil
	}
	var data []byte
	err := cas.RetrySharing(func() error {
		var err error
		data, err = os.ReadFile(r.path)
		return err
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var rows []T
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// rewrite atomically replaces the registry's contents with rows, 0600: a temp file in
// the same directory, written and closed, then renamed over the registry file.
func (r *rowRegistry[T]) rewrite(rows []T) error {
	if r == nil {
		return nil
	}
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".nodeagent-registry-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := errors.Join(tmp.Chmod(0o600), cas.RestrictAccess(tmp.Name())); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return cas.RetrySharing(func() error { return os.Rename(tmp.Name(), r.path) })
}

// mutate serializes a read-modify-write across goroutines and node processes sharing
// the registry file. When fn reports no change, the file is left untouched.
func (r *rowRegistry[T]) mutate(fn func([]T) ([]T, bool)) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	unlock, err := lockFile(r.path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	rows, err := r.load()
	if err != nil {
		return err
	}
	next, changed := fn(rows)
	if !changed {
		return nil
	}
	return r.rewrite(next)
}

// record persists row, replacing any existing row for the same run.
func (r *rowRegistry[T]) record(row T) error {
	return r.mutate(func(rows []T) ([]T, bool) {
		id := r.runID(row)
		rows = slices.DeleteFunc(rows, func(existing T) bool { return r.runID(existing) == id })
		return append(rows, row), true
	})
}

// forget removes runID's row, if any.
func (r *rowRegistry[T]) forget(runID domain.ID) error {
	return r.mutate(func(rows []T) ([]T, bool) {
		n := len(rows)
		rows = slices.DeleteFunc(rows, func(existing T) bool { return r.runID(existing) == runID })
		return rows, len(rows) != n
	})
}

// processRegistry is the node's adapter process registry.
type processRegistry = rowRegistry[registryRow]

// newProcessRegistry returns the registry under stateDir, or nil if stateDir is empty.
func newProcessRegistry(stateDir string) *processRegistry {
	return newRowRegistry(stateDir, registryFileName, func(row registryRow) domain.ID { return row.RunID })
}

// recordAdapterRun registers run.ID in the node's adapter process registry against the
// OS process rt is currently running on, so a crash of this node leaves behind a row a
// restarted node can find and reap (SPEC §9.11). It returns a func that removes the
// row again; call it once the run has ended, success or failure, so a normal run end
// leaves no row behind. Nothing is recorded when the registry is disabled or the
// adapter's process identity cannot be read (e.g. a fake adapter in tests, or any
// adapter on a platform this package cannot introspect): the returned func is then a
// no-op too.
func (a *agent) recordAdapterRun(rt plugin.Runtime, run domain.Run) func() {
	if a.registry == nil {
		return func() {}
	}
	pid, ok := rt.Pgid()
	if !ok {
		return func() {}
	}
	start, ok := processStartTime(pid)
	if !ok {
		return func() {}
	}
	nodePID := os.Getpid()
	nodeStart, _ := processStartTime(nodePID)
	row := registryRow{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, PGID: pid, PID: pid, StartTime: start,
		NodePID: nodePID, NodeStartTime: nodeStart,
	}
	if err := a.registry.record(row); err != nil {
		return func() {}
	}
	return func() { _ = a.registry.forget(run.ID) }
}

// recordActiveRun registers run on the node's active-run list for `teuet node
// runs`/`teuet node attach` (dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ), for as long as
// this node is executing it. Unlike recordAdapterRun/registryRow (crash recovery
// only, gated on reading the adapter's OS process identity), this is recorded for
// every run whenever the registry is enabled. The returned function ends the run
// and removes its row once the directory has been cleaned.
func (a *agent) recordActiveRun(run domain.Run, tempDir, mark string) func() {
	var dossierID domain.ID
	if run.DossierID != nil {
		dossierID = *run.DossierID
	}
	nodePID := os.Getpid()
	nodeStart, _ := processStartTime(nodePID)
	leasedAt := a.now()
	if run.LeasedAt != nil {
		leasedAt = *run.LeasedAt
	}
	row := ActiveRun{
		RunID: run.ID, DossierID: dossierID, Role: string(run.Role), Runtime: run.Runtime, LeasedAt: leasedAt,
		NodePID: nodePID, NodeStartTime: nodeStart, TempDir: filepath.ToSlash(tempDir), Mark: mark,
	}
	_ = a.activeRuns.record(row)
	return func() { a.cleanEndedRun(row) }
}
