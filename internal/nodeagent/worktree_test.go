package nodeagent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func TestRoundSharesObjectsAndSurvivesSourceGC(t *testing.T) {
	t.Parallel()
	repo := testRepository(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses private object files")
	}
	// Starting from an existing pack exercises the large-history case.
	testGit(t, repo, "gc", "--prune=now")
	packs, err := filepath.Glob(filepath.Join(repo, ".git", "objects", "pack", "*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("fixture pack = %v, %v", packs, err)
	}
	wm := NewGitWorktreeManager(t.TempDir())
	wt, err := wm.Prepare(t.Context(), repo, "item", "writer", false, "")
	if err != nil {
		t.Fatal(err)
	}
	assertWorkspaceFileIdentity(t, packs[0], filepath.Join(wt.CommonGitDir, "objects", "pack", filepath.Base(packs[0])), true)
	testGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-m", "move the source")
	testGit(t, repo, "gc", "--prune=now")
	if _, err := os.Stat(packs[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source GC should replace the old pack, stat error = %v", err)
	}
	testGit(t, wt.Path, "fsck", "--full")
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	testGit(t, wt.Path, "fsck", "--full")
}

func TestRoundCopiesAcrossFilesystems(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires a second filesystem at /dev/shm")
	}
	temp := os.TempDir()
	repo := testRepository(t)
	if !strings.HasPrefix(repo, temp+string(filepath.Separator)) {
		t.Fatalf("source repository %q is outside TMPDIR %q", repo, temp)
	}
	t.Run("copy", func(t *testing.T) {
		base, err := os.MkdirTemp("/dev/shm", "teuet-workspace-*")
		if err != nil {
			t.Skipf("cannot create workspace on /dev/shm: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		oid := testGit(t, repo, "rev-parse", "HEAD")
		object := filepath.Join("objects", oid[:2], oid[2:])
		source := filepath.Join(repo, ".git", object)
		if err := os.Link(source, filepath.Join(base, "probe")); !errors.Is(err, syscall.EXDEV) {
			t.Skipf("test requires cross-filesystem hard-link failure, got %v", err)
		}
		wt, err := NewGitWorktreeManager(base).Prepare(t.Context(), repo, "item", "check", true, "")
		if err != nil {
			t.Fatal(err)
		}
		assertWorkspaceFileIdentity(t, source, filepath.Join(wt.CommonGitDir, object), false)
		testGit(t, wt.Path, "fsck", "--full")
	})
}

func TestCustomRuntimeCopiesWorkspaceObjects(t *testing.T) {
	t.Parallel()
	repo := testRepository(t)
	wm := NewGitWorktreeManager(t.TempDir()).(*gitWorktreeManager)
	ctx := workspaceContext(t.Context(), RuntimeSpec{Command: "container-wrapper"})
	wt, err := wm.Prepare(ctx, repo, "item", "private", false, "")
	if err != nil {
		t.Fatal(err)
	}
	oid := testGit(t, repo, "rev-parse", "HEAD")
	object := filepath.Join("objects", oid[:2], oid[2:])
	if runtime.GOOS == "windows" {
		assertWorkspaceFileIdentity(t, filepath.Join(repo, ".git", object), filepath.Join(wt.CommonGitDir, object), false)
	} else {
		packs, err := filepath.Glob(filepath.Join(wm.baseDir, repositoriesDir, "*", "objects", "pack", "*.pack"))
		if err != nil || len(packs) != 1 {
			t.Fatalf("packs of the kept repository = %v, %v", packs, err)
		}
		assertWorkspaceFileIdentity(t, packs[0], filepath.Join(wt.CommonGitDir, "objects", "pack", filepath.Base(packs[0])), false)
	}
	testGit(t, wt.Path, "fsck", "--full")
	if _, ok := wm.resume(ctx, repo, "item", "private", "HEAD"); !ok {
		t.Fatal("custom runtime could not resume its private workspace")
	}
	if runtime.GOOS == "windows" {
		return
	}
	for i, cmd := range []string{
		"teuet-runtime-claude",
		"teuet-runtime-codex",
		"teuet-runtime-agy",
		"teuet-runtime-grok",
		"/usr/local/bin/teuet-runtime-codex",
	} {
		direct := workspaceContext(t.Context(), RuntimeSpec{Command: cmd})
		runID := domain.ID("shared-" + strconv.Itoa(i))
		shared, err := wm.Prepare(direct, repo, "item", runID, false, "")
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		assertWorkspaceFileIdentity(t, filepath.Join(repo, ".git", object), filepath.Join(shared.CommonGitDir, object), true)
		if i == 0 {
			if _, ok := wm.resume(ctx, repo, "item", runID, "HEAD"); !ok {
				t.Fatal("custom runtime could not resume the shared workspace with private objects")
			}
			assertWorkspaceFileIdentity(t, filepath.Join(repo, ".git", object), filepath.Join(shared.CommonGitDir, object), false)
		}
	}
}

func assertWorkspaceFileIdentity(t *testing.T, source, workspace string, wantSame bool) {
	t.Helper()
	first, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if same := os.SameFile(first, second); same != wantSame {
		t.Fatalf("source and workspace object share a file = %t, want %t", same, wantSame)
	}
}

func TestRoundDissociatesSourceAlternates(t *testing.T) {
	t.Parallel()
	donor := testRepository(t)
	repo := filepath.Join(t.TempDir(), "borrowed")
	testGit(t, donor, "clone", "--shared", donor, repo)
	wt, err := NewGitWorktreeManager(t.TempDir()).Prepare(t.Context(), repo, "item", "writer", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt.CommonGitDir, "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace retains alternates, stat error = %v", err)
	}
	if err := os.RemoveAll(donor); err != nil {
		t.Fatal(err)
	}
	testGit(t, wt.Path, "fsck", "--full")
}

func TestRoundRetriesCloneDuringSourceRepack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Git shell wrapper")
	}
	repo := testRepository(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEUET_TEST_GIT", realGit)
	t.Setenv("TEUET_TEST_SOURCE", repo)
	script := `#!/bin/sh
case " $* " in
	*" clone "*" --no-hardlinks "*) ;;
	*" clone "*) "$TEUET_TEST_GIT" "$@" && exec "$TEUET_TEST_GIT" -C "$TEUET_TEST_SOURCE" gc --prune=now
		exit 1 ;;
esac
exec "$TEUET_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	wt, err := NewGitWorktreeManager(t.TempDir()).Prepare(t.Context(), repo, "item", "writer", false, "")
	if err != nil {
		t.Fatal(err)
	}
	packs, err := filepath.Glob(filepath.Join(repo, ".git", "objects", "pack", "*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("expected a source repack during clone, packs = %v, %v", packs, err)
	}
	assertWorkspaceFileIdentity(t, packs[0], filepath.Join(wt.CommonGitDir, "objects", "pack", filepath.Base(packs[0])), false)
	testGit(t, wt.Path, "fsck", "--full")
}

// TestPublishWorkerAfterRebaseOverwritesFleetBranch covers a rework worker that rebases its
// fleet branch (a rebase onto a new main) before retrying: the branch's tip rewrites history,
// so a non-force fetch into the fleet ref would be rejected as non-fast-forward. Fleet branches
// are scratch refs the fleet owns and a delivery is identified by its commit digest, so
// publishWorker must force the update through rather than fail (SPEC §9.6).
func TestPublishWorkerAfterRebaseOverwritesFleetBranch(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
