package nodeagent

import (
	"errors"
	"os/exec"
	"testing"

	"github.com/teuet/teuet/internal/merge"
)

// TestPublishWorkerAfterRebaseOverwritesFleetBranch covers a rework worker that rebases its
// fleet branch (a rebase onto a new main) before retrying: the branch's tip rewrites history,
// so a non-force fetch into the fleet ref would be rejected as non-fast-forward. Fleet branches
// are scratch refs the fleet owns and a delivery is identified by its commit digest, so
// publishWorker must force the update through rather than fail (SPEC §9.6).
func TestPublishWorkerAfterRebaseOverwritesFleetBranch(t *testing.T) {
	repo := testRepository(t)
	wm := NewGitWorktreeManager(t.TempDir())

	wt, err := wm.Prepare(t.Context(), repo, "dos-1", "run-1", false, "")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	testGit(t, wt.Path, "commit", "--allow-empty", "-m", "first attempt")
	if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, wt); err != nil {
		t.Fatalf("initial publishWorker: %v", err)
	}
	publishedOID := testGit(t, repo, "rev-parse", "refs/heads/"+wt.Branch)

	// Simulate a rework worker rebasing its worktree onto a new main: amend the tip commit so
	// the rewritten history shares the same parent as the already-published commit instead of
	// descending from it, the same shape a rebase produces.
	testGit(t, wt.Path, "commit", "--allow-empty", "--amend", "-m", "rebased onto new main")
	divergentOID := testGit(t, wt.Path, "rev-parse", "HEAD")
	if divergentOID == publishedOID {
		t.Fatal("setup: rebased tip must diverge from the already-published tip")
	}
	if out, err := exec.CommandContext(t.Context(), "git", "-C", repo, "merge-base", "--is-ancestor", publishedOID, divergentOID).CombinedOutput(); err == nil {
		t.Fatalf("setup: rebased tip must not be a fast-forward descendant of the published tip: %s", out)
	}

	if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, wt); err != nil {
		t.Fatalf("publishWorker after rebase: %v", err)
	}
	if got := testGit(t, repo, "rev-parse", "refs/heads/"+wt.Branch); got != divergentOID {
		t.Fatalf("fleet branch = %q, want force-updated to rebased tip %q", got, divergentOID)
	}
}

// TestPublishWorkerRejectsNonFleetBranch guards that the force-update in publishWorker stays
// scoped to worker-writable fleet/* branches: it must still refuse to publish over any other
// ref, protected or not (SPEC §9.6).
func TestPublishWorkerRejectsNonFleetBranch(t *testing.T) {
	repo := testRepository(t)
	wm := NewGitWorktreeManager(t.TempDir())

	wt, err := wm.Prepare(t.Context(), repo, "dos-1", "run-1", false, "")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	wt.Branch = "main"

	err = wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, wt)
	if !errors.Is(err, merge.ErrInvalidRef) {
		t.Fatalf("publishWorker on non-fleet branch = %v, want %v", err, merge.ErrInvalidRef)
	}
}
