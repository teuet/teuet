package nodeagent

import (
	"context"
	"os"
	"testing"

	"github.com/teuet/teuet/internal/domain"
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
	ag := New(Config{NodeID: "node"}, client, nil, nil, wm, nil, nil, fixedClock{baseTime}).(*agent)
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
	ag := New(Config{NodeID: "node", StateDir: stateDir}, client, nil, nil, wm, nil, nil, fixedClock{baseTime}).(*agent)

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
