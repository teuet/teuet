package nodeagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

type terminalClient struct {
	*fakeKernelClient
	terminal map[domain.ID]bool
}

func (c terminalClient) TerminalDossiers(_ context.Context, ids []domain.ID) ([]domain.ID, error) {
	var out []domain.ID
	for _, id := range ids {
		if c.terminal[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func TestReclaimWorktreesRemovesTerminalDossiersAndSparesLeasedRuns(t *testing.T) {
	repo := testRepository(t)
	wm := NewGitWorktreeManager(t.TempDir())
	prepare := func(dossier, run domain.ID) string {
		wt, err := wm.Prepare(t.Context(), repo, dossier, run, false, "")
		if err != nil {
			t.Fatal(err)
		}
		return wt.Path
	}
	done := prepare("d-done", "r1")
	live := prepare("d-live", "r2")
	leased := prepare("d-leased", "r3")

	client := terminalClient{&fakeKernelClient{}, map[domain.ID]bool{"d-done": true, "d-leased": true}}
	ag := New(Config{NodeID: "node"}, client, nil, wm, nil, nil, fixedClock{baseTime}).(*agent)
	ag.trackLease(domain.Run{ID: "r3", LeaseEpoch: 1})

	if err := ag.reclaimWorktrees(t.Context()); err != nil {
		t.Fatal(err)
	}
	for path, wantGone := range map[string]bool{done: true, live: false, leased: false} {
		if _, err := os.Stat(path); (err != nil) != wantGone {
			t.Errorf("worktree %s: gone=%t, want %t", path, err != nil, wantGone)
		}
	}

	ag.untrackLease("r3")
	if err := ag.reclaimWorktrees(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leased); err == nil {
		t.Error("worktree of a terminal dossier must be reclaimed once its lease ends")
	}
}

// TestRunStreamFileRemovedWithWorktreeReclaim covers requirement 3 (SPEC; dossier
// id-SIDWNWIYLIMY7PIE2QH4MKX4NZ): GC of a terminal dossier's worktree also removes its
// run's node-local stream file, while a still-live or still-leased run's survives.
func TestRunStreamFileRemovedWithWorktreeReclaim(t *testing.T) {
	repo := testRepository(t)
	stateDir := t.TempDir()
	wm := NewGitWorktreeManager(t.TempDir())
	prepare := func(dossier, run domain.ID) {
		if _, err := wm.Prepare(t.Context(), repo, dossier, run, false, ""); err != nil {
			t.Fatal(err)
		}
	}
	prepare("d-done", "r1")
	prepare("d-live", "r2")

	for _, runID := range []domain.ID{"r1", "r2"} {
		s, err := openRunStream(stateDir, runID)
		if err != nil {
			t.Fatal(err)
		}
		s.writeLine("hello")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}

	client := terminalClient{&fakeKernelClient{}, map[domain.ID]bool{"d-done": true}}
	ag := New(Config{NodeID: "node", StateDir: stateDir}, client, nil, wm, nil, nil, fixedClock{baseTime}).(*agent)

	if err := ag.reclaimWorktrees(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runStreamPath(stateDir, "r1")); !os.IsNotExist(err) {
		t.Fatalf("stream file for reclaimed run r1 must be removed (stat err = %v)", err)
	}
	if _, err := os.Stat(runStreamPath(stateDir, "r2")); err != nil {
		t.Fatalf("stream file for live run r2 must survive, got stat err = %v", err)
	}
}

// TestAnotherProcessKeepsItsDirectory: run r2 of the old process goes on in the directory of r1. The new
// process neither removes it, although the item is over, nor starts the next round there until r2 ended.
func TestAnotherProcessKeepsItsDirectory(t *testing.T) {
	repo, stateDir := testRepository(t), t.TempDir()
	wm := NewGitWorktreeManager(t.TempDir())
	wt, err := wm.Prepare(t.Context(), repo, "d", "r1", false, "")
	if err != nil {
		t.Fatal(err)
	}
	old := ActiveRun{RunID: "r2", DossierID: "d", Role: string(domain.RunWorker), NodePID: os.Getppid()}
	old.NodeStartTime, _ = processStartTime(old.NodePID)
	client := terminalClient{&fakeKernelClient{}, map[domain.ID]bool{"d": true}}
	started := make(chan string, 1)
	ag := New(Config{NodeID: "node", StateDir: stateDir, RepoRoots: map[domain.ID]string{"repo": repo}}, client, nil, wm, nil, nil, fixedClock{baseTime}).(*agent)
	ag.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
		started <- req.CWD
		return nil
	}}
	if err := ag.activeRuns.record(old); err != nil {
		t.Fatal(err)
	}

	if err := ag.reclaimWorktrees(t.Context()); err != nil || !exists(wt.Path) {
		t.Fatalf("directory of a run in another process kept = %t (%v)", exists(wt.Path), err)
	}
	synctest.Test(t, func(t *testing.T) {
		run := domain.Run{ID: "r3", DossierID: ptr(domain.ID("d")), Role: domain.RunWorker, Runtime: "fake", ResumeRunID: "r2", ResumeNodeID: "node"}
		done := make(chan struct{})
		go func() {
			defer close(done)
			ag.executeRun(t.Context(), run, kernel.PullLeaseResult{RepoIDs: []domain.ID{"repo"}, Transfer: dispatch.Transfer{WorktreeRunIDs: []domain.ID{"r1"}}})
		}()
		time.Sleep(time.Minute)
		if len(started) != 0 {
			t.Errorf("the next round started in %s while another process held it", <-started)
		}
		if err := ag.activeRuns.forget(old.RunID); err != nil {
			t.Error(err)
		}
		<-done
	})
	if len(started) != 1 {
		t.Fatal("the next round did not start after the other process ended its run")
	}
	if got := <-started; got != wt.Path {
		t.Fatalf("the next round started in %s, want %s", got, wt.Path)
	}
	if err := ag.reclaimWorktrees(t.Context()); err != nil || exists(wt.Path) {
		t.Fatalf("directory without a run kept = %t (%v)", exists(wt.Path), err)
	}
}

// TestRunStartsOnlyInACompleteCheckout: no runtime starts where the files of the item are not there.
func TestRunStartsOnlyInACompleteCheckout(t *testing.T) {
	repo := testRepository(t)
	for name, tc := range map[string]struct {
		roots   map[domain.ID]string
		spoil   func(dir string) error
		message string
	}{
		"no repository on the node": {message: "the run has no checkout"},
		"earlier directory emptied": {roots: map[domain.ID]string{"repo": repo}, spoil: func(dir string) error {
			return errors.Join(removeTree(dir), os.Mkdir(dir, 0o700))
		}},
		"earlier checkout cut off": {roots: map[domain.ID]string{"repo": repo}, spoil: func(dir string) error {
			return os.Remove(filepath.Join(dir, ".git", "index"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			wm := NewGitWorktreeManager(t.TempDir())
			run := domain.Run{ID: "r2", DossierID: ptr(domain.ID("d")), Role: domain.RunWorker, Runtime: "fake"}
			if tc.spoil != nil {
				wt, err := wm.Prepare(t.Context(), repo, "d", "r1", false, "")
				if err == nil {
					err = tc.spoil(wt.Path)
				}
				if err != nil {
					t.Fatal(err)
				}
				run.ResumeRunID, run.ResumeNodeID = "r1", "node"
			}
			var starts int
			a := &agent{cfg: Config{NodeID: "node", RepoRoots: tc.roots}, worktrees: wm, runtimes: map[string]plugin.Runtime{
				"fake": &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, _ func(plugin.Event) error) error {
					starts++
					return checkCheckout(ctx, req.CWD)
				}},
			}}
			receipt := a.executeRun(t.Context(), run, kernel.PullLeaseResult{RepoIDs: []domain.ID{"repo"}})
			if tc.message != "" && (starts != 0 || receipt.ErrorClass != string(plugin.ErrorEnvironment) || !strings.Contains(receipt.ErrorMessage, tc.message)) {
				t.Fatalf("started %d times, receipt = %+v, want no start and %q", starts, receipt, tc.message)
			}
			if tc.message == "" && (starts != 1 || strings.Contains(receipt.ErrorMessage, "not a complete checkout")) {
				t.Fatalf("started %d times, receipt = %+v, want one start in a fresh checkout", starts, receipt)
			}
		})
	}
	if err := checkCheckout(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "is not a complete checkout") {
		t.Fatalf("empty directory: %v", err)
	}
	inside := filepath.Join(repo, "inside")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkCheckout(t.Context(), inside); err == nil || !strings.Contains(err.Error(), "inside another checkout") {
		t.Fatalf("directory inside a checkout: %v", err)
	}
}
