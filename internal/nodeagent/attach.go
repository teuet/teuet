package nodeagent

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

// ActiveRun is one run this node is currently executing: enough to list it (`teuet
// node runs`) and to attach to it (`teuet node attach`) from a separate CLI
// invocation that cannot reach the running agent process's own memory (dossier
// id-SIDWNWIYLIMY7PIE2QH4MKX4NZ).
type ActiveRun struct {
	RunID         domain.ID `json:"run_id"`
	DossierID     domain.ID `json:"dossier_id,omitempty"`
	Role          string    `json:"role"`
	Runtime       string    `json:"runtime"`
	LeasedAt      time.Time `json:"leased_at"`
	NodePID       int       `json:"node_pid,omitempty"`
	NodeStartTime uint64    `json:"node_start_time,omitempty"`
	// When the node was killed, its next start ends the processes with Mark and removes TempDir.
	TempDir string `json:"temp_dir,omitempty"`
	Mark    string `json:"mark,omitempty"`
	Ended   bool   `json:"ended,omitempty"`
}

func activeRunAlive(r ActiveRun) bool {
	return !r.Ended && (r.NodePID <= 0 || processIdentityAlive(r.NodePID, r.NodeStartTime))
}

// activeRunsFileName is the node-local record of runs this node is currently
// executing, written 0600 under Config.StateDir. It is distinct from the
// crash-recovery adapter process registry (registry.go, registryFileName): that one
// is recorded only when the node could read the adapter's OS process identity, while
// this one is recorded for every run the node executes, unconditionally, so `teuet
// node runs` and `teuet node attach` always see them.
const activeRunsFileName = "active-runs.json"

// activeRunRegistry is the node's active-run list.
type activeRunRegistry = rowRegistry[ActiveRun]

func newActiveRunRegistry(stateDir string) *activeRunRegistry {
	return newRowRegistry(stateDir, activeRunsFileName, func(row ActiveRun) domain.ID { return row.RunID })
}

// ListActiveRuns reports the runs this node is currently executing, for `teuet node
// runs`. An empty or missing StateDir yields no rows: the feature is opt-in like the
// adapter process registry.
func ListActiveRuns(stateDir string) ([]ActiveRun, error) {
	rows, err := newActiveRunRegistry(stateDir).load()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(r ActiveRun) bool { return !activeRunAlive(r) }), nil
}

// runStreamDirName holds each active run's node-local normalized event stream file
// (SPEC; dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ): the same stream the transcript tee
// (transcript.go) buffers for upload, also appended 0600 to this file so `teuet node
// attach` can tail it live from a separate process. It is removed when the run's
// worktree is reclaimed (worktree.go reclaim, agent.go reclaimWorktrees).
const runStreamDirName = "runs"

// runStreamPath returns runID's node-local stream file path under stateDir, or "" if
// either is empty.
func runStreamPath(stateDir string, runID domain.ID) string {
	if stateDir == "" || runID == "" {
		return ""
	}
	return filepath.Join(stateDir, runStreamDirName, domain.FleetPathSegment(string(runID))+".stream")
}

// runStream appends one active run's normalized event lines to its node-local stream
// file. Not safe for concurrent use: one run's onEvent callback writes it from a
// single goroutine. A nil *runStream (StateDir unset) makes every method a no-op.
type runStream struct {
	f *os.File
}

// openRunStream creates (or reopens) runID's stream file for appending, 0600. A nil
// result with a nil error means stateDir is empty: the feature is disabled.
func openRunStream(stateDir string, runID domain.ID) (*runStream, error) {
	path := runStreamPath(stateDir, runID)
	if path == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := cas.RestrictAccess(path); err != nil {
		f.Close()
		return nil, err
	}
	return &runStream{f: f}, nil
}

func (s *runStream) writeLine(line string) {
	if s == nil || s.f == nil || line == "" {
		return
	}
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	_, _ = s.f.WriteString(line)
}

func (s *runStream) Close() error {
	if s == nil || s.f == nil {
		return nil
	}
	return s.f.Close()
}

// removeRunStream deletes runID's node-local stream file, if any: called when the
// run's worktree is reclaimed. A run id with no file is not an error.
func removeRunStream(stateDir string, runID domain.ID) error {
	path := runStreamPath(stateDir, runID)
	if path == "" {
		return nil
	}
	if err := cas.RetrySharing(func() error { return os.Remove(path) }); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ErrRunNotActive reports that a run id passed to FollowRunStream is not currently
// active on this node — unknown, ended, or leased by a different node. FollowRunStream
// never opens (and so never creates) the stream file in this case: attach is strictly
// an observer and only ever looks at a run this node is actually executing.
var ErrRunNotActive = errors.New("run is not active on this node")

// defaultAttachPoll is FollowRunStream's default poll interval when the caller passes
// a non-positive one.
const defaultAttachPoll = 200 * time.Millisecond

// FollowRunStream tails runID's node-local stream file to out, the way `tail -f`
// would, until the run ends (it drops off the node's active-run list, SPEC) or ctx is
// cancelled, whichever comes first. It refuses with ErrRunNotActive, without creating
// any file, when runID is not currently active on this node.
func FollowRunStream(ctx context.Context, stateDir string, runID domain.ID, out io.Writer, poll time.Duration) error {
	if poll <= 0 {
		poll = defaultAttachPoll
	}
	active, err := ListActiveRuns(stateDir)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(active, func(r ActiveRun) bool { return r.RunID == runID }) {
		return ErrRunNotActive
	}

	path := runStreamPath(stateDir, runID)
	var f *os.File
	var r *bufio.Reader
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	drain := func() error {
		if f == nil {
			opened, err := openRunStreamReader(path)
			if err != nil {
				if os.IsNotExist(err) {
					return nil // the node hasn't created the stream file yet
				}
				return err
			}
			f, r = opened, bufio.NewReader(opened)
		}
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				if _, werr := io.WriteString(out, line); werr != nil {
					return werr
				}
			}
			if err != nil {
				return nil // EOF for now; the run may still append more
			}
		}
	}

	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if err := drain(); err != nil {
			return err
		}
		rows, err := ListActiveRuns(stateDir)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(rows, func(r ActiveRun) bool { return r.RunID == runID }) {
			// The run ended between this check and the last one: one final drain
			// catches anything written just before its stream file was closed.
			return drain()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
