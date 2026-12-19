package nodeagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/teuet/teuet/internal/domain"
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
	RunID      domain.ID `json:"run_id"`
	LeaseEpoch int64     `json:"lease_epoch"`
	PGID       int       `json:"pgid"`
	PID        int       `json:"pid"`
	StartTime  uint64    `json:"pid_start_time"`
}

// loadJSONRows reads a JSON array file of T, treating a missing or empty file as no
// rows. It backs every small node-local list the node keeps across process restarts
// (SPEC §9.11 and the active-run list below): one file, one array, one atomic rewrite.
func loadJSONRows[T any](path string) ([]T, error) {
	data, err := os.ReadFile(path)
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

// rewriteJSONRows atomically replaces path's contents with rows, 0600: a temp file in
// the same directory, written and closed, then renamed over path.
func rewriteJSONRows[T any](path string, rows []T) error {
	dir := filepath.Dir(path)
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
	if err := tmp.Chmod(0o600); err != nil {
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
	return os.Rename(tmp.Name(), path)
}

// processRegistry is the single file backing the node's adapter process registry. One
// node process writes it, serialized by mu. A nil *processRegistry (Config.StateDir
// unset) makes every method a no-op, so the feature is opt-in and costs nothing when
// disabled.
type processRegistry struct {
	mu   sync.Mutex
	path string
}

// newProcessRegistry returns the registry under stateDir, or nil if stateDir is empty.
func newProcessRegistry(stateDir string) *processRegistry {
	if stateDir == "" {
		return nil
	}
	return &processRegistry{path: filepath.Join(stateDir, registryFileName)}
}

func (r *processRegistry) load() ([]registryRow, error) {
	if r == nil {
		return nil, nil
	}
	return loadJSONRows[registryRow](r.path)
}

// rewrite atomically replaces the registry's contents with rows, 0600.
func (r *processRegistry) rewrite(rows []registryRow) error {
	if r == nil {
		return nil
	}
	return rewriteJSONRows(r.path, rows)
}

// record persists row, replacing any existing row for the same RunID.
func (r *processRegistry) record(row registryRow) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rows, err := r.load()
	if err != nil {
		return err
	}
	out := rows[:0]
	for _, existing := range rows {
		if existing.RunID != row.RunID {
			out = append(out, existing)
		}
	}
	return r.rewrite(append(out, row))
}

// forget removes runID's row, if any.
func (r *processRegistry) forget(runID domain.ID) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rows, err := r.load()
	if err != nil {
		return err
	}
	out := rows[:0]
	changed := false
	for _, existing := range rows {
		if existing.RunID == runID {
			changed = true
			continue
		}
		out = append(out, existing)
	}
	if !changed {
		return nil
	}
	return r.rewrite(out)
}
