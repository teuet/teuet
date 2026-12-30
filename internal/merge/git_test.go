package merge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// localGit is a test adapter over a temporary repository. It reads the protected tip with
// rev-parse and publishes with update-ref. It does not run git fetch or git push.
type localGit struct {
	seq int
}

func (g *localGit) FetchRef(ctx context.Context, repoRoot, ref string) (string, error) {
	if IsFleetBranch(ref) {
		return "", ErrFleetTarget
	}
	return gitOut(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", ref)
}

func (g *localGit) CreateTempRef(ctx context.Context, repoRoot, baseOID string) (string, error) {
	g.seq++
	ref := fmt.Sprintf("refs/teuet/tmp/%d", g.seq)
	if _, err := gitOut(ctx, repoRoot, "update-ref", "--end-of-options", ref, baseOID); err != nil {
		return "", err
	}
	return ref, nil
}

func (g *localGit) ApplyCandidate(ctx context.Context, repoRoot, tempRef string, candidate Candidate) (string, error) {
	g.seq++
	wt := filepath.Join(repoRoot, ".merge-wt", fmt.Sprint(g.seq))
	if err := os.MkdirAll(filepath.Dir(wt), 0o700); err != nil {
		return "", err
	}
	if _, err := gitOut(ctx, repoRoot, "worktree", "add", "--detach", "--", wt, tempRef); err != nil {
		return "", err
	}
	defer func() {
		_, _ = gitOut(context.Background(), repoRoot, "worktree", "remove", "--force", "--", wt)
	}()

	if _, err := gitOut(ctx, wt, "merge", "--ff-only", "--end-of-options", candidate.CommitOID); err != nil {
		// Replay the candidate onto the tip: publication never creates a merge commit.
		out, pickErr := gitOut(ctx, wt, "cherry-pick", "--keep-redundant-commits", "HEAD.."+candidate.CommitOID)
		if pickErr != nil {
			_, _ = gitOut(context.Background(), wt, "cherry-pick", "--abort")
			if strings.Contains(out, "CONFLICT") {
				return "", &TextConflict{}
			}
			return "", pickErr
		}
	}
	oid, err := gitOut(ctx, wt, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	if _, err := gitOut(ctx, repoRoot, "update-ref", "--end-of-options", tempRef, oid); err != nil {
		return "", err
	}
	return oid, nil
}

func (g *localGit) CommitMessages(ctx context.Context, repoRoot, base, head string) (string, error) {
	return gitOut(ctx, repoRoot, "log", "--format=%B", base+".."+head, "--")
}

func (g *localGit) PushFastForward(ctx context.Context, repoRoot, tempRef, targetRef string, opID domain.Hash) (string, error) {
	if IsFleetBranch(targetRef) || targetRef == tempRef {
		return "", ErrFleetTarget
	}
	current, err := gitOut(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", targetRef)
	if err != nil {
		return "", err
	}
	tempOID, err := gitOut(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", tempRef)
	if err != nil {
		return "", err
	}
	if current != tempOID {
		if _, err := gitOut(ctx, repoRoot, "merge-base", "--is-ancestor", current, tempOID); err != nil {
			return "", ErrPushRejected
		}
		if _, err := gitOut(ctx, repoRoot, "update-ref", "--end-of-options", targetRef, tempOID, current); err != nil {
			return "", ErrPushRejected
		}
	}
	gitDir, err := gitOut(ctx, repoRoot, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	dir := filepath.Join(gitDir, "teuet-ops")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, string(opID)), []byte(tempOID+"\n"), 0o600); err != nil {
		return "", err
	}
	return tempOID, nil
}

func (g *localGit) QueryOpID(ctx context.Context, repoRoot, targetRef string, opID domain.Hash) (bool, bool, string, error) {
	if _, err := gitOut(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", targetRef); err != nil {
		return false, false, "", nil
	}
	gitDir, err := gitOut(ctx, repoRoot, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false, false, "", nil
	}
	data, err := os.ReadFile(filepath.Join(gitDir, "teuet-ops", string(opID)))
	if err != nil {
		return false, true, "", nil
	}
	oid := strings.TrimSpace(string(data))
	if _, err := gitOut(ctx, repoRoot, "merge-base", "--is-ancestor", oid, targetRef); err != nil {
		return false, true, "", nil
	}
	return true, true, oid, nil
}

func (g *localGit) DeleteTempRef(ctx context.Context, repoRoot, tempRef string) error {
	_, err := gitOut(ctx, repoRoot, "update-ref", "-d", "--end-of-options", tempRef)
	return err
}

func TestLocalGitFastForwardAndFence(t *testing.T) {
	ctx := t.Context()
	root := initRepo(t)
	base := commitFile(t, root, "file.txt", "base\n", "base")
	aOID := branchFrom(t, root, "main", "fleet/d1/r1", "file.txt", "left\n", "left")
	bOID := branchFrom(t, root, "main", "fleet/d2/r2", "file.txt", "right\n", "right")

	t.Run("fence rejection leaves the protected ref", func(t *testing.T) {
		tr := &trace{}
		fence := &fenceFake{tr: tr, decide: func(int, FenceCheckRequest) FenceCheckResult {
			return FenceCheckResult{Allowed: false, State: domain.SideEffectFenceRejected, Reason: "stale lease epoch"}
		}}
		res, err := NewRunner(&localGit{}, fence).Execute(ctx, root, "merge-run", 4, "repo-1", fleetCand("d1", 1, aOID))
		if err != nil {
			t.Fatal(err)
		}
		if res.State != domain.SideEffectFenceRejected {
			t.Fatalf("result %+v", res)
		}
		if got := rev(t, root, "refs/heads/main"); got != base {
			t.Fatalf("protected ref moved from %s to %s", base, got)
		}
		if leftover := refsUnder(t, root, "refs/teuet"); leftover != "" {
			t.Fatalf("temporary refs remain: %s", leftover)
		}
	})

	t.Run("revocation after the temporary ref is built does not publish", func(t *testing.T) {
		var n int
		fence := &fenceFake{tr: &trace{}, decide: func(int, FenceCheckRequest) FenceCheckResult {
			n++
			if n >= 2 {
				return FenceCheckResult{Allowed: false, State: domain.SideEffectFenceRejected, Reason: "dossier parked"}
			}
			return FenceCheckResult{Allowed: true, State: domain.SideEffectRequested}
		}}
		res, err := NewRunner(&localGit{}, fence).Execute(ctx, root, "merge-run", 4, "repo-1", fleetCand("d1", 1, aOID))
		if err != nil {
			t.Fatal(err)
		}
		if res.State != domain.SideEffectFenceRejected || rev(t, root, "refs/heads/main") != base {
			t.Fatalf("result %+v ref %s", res, rev(t, root, "refs/heads/main"))
		}
	})

	t.Run("conflicting second delivery leaves the first published", func(t *testing.T) {
		git := &localGit{}
		runner := NewRunner(git, &fenceFake{tr: &trace{}})
		res, err := runner.Execute(ctx, root, "merge-run", 4, "repo-1", fleetCand("d1", 1, aOID))
		if err != nil || res.State != domain.SideEffectCommitted {
			t.Fatalf("first result %+v err %v", res, err)
		}
		second, err := runner.Execute(ctx, root, "merge-run", 4, "repo-1", fleetCand("d2", 1, bOID))
		if err != nil || second.State != domain.SideEffectFenceRejected {
			t.Fatalf("second result %+v err %v", second, err)
		}
		if got := rev(t, root, "refs/heads/main"); got != aOID || res.PublishedOID != aOID {
			t.Fatalf("main %s published %s want %s", got, res.PublishedOID, aOID)
		}
		op := domain.SideEffectOpID("d1", 1, domain.ActionMerge, "refs/heads/main")
		committed, known, oid, err := git.QueryOpID(ctx, root, "refs/heads/main", op)
		if err != nil || !committed || !known || oid != aOID {
			t.Fatalf("query = %v %v %s err %v", committed, known, oid, err)
		}
		absent, known, _, err := git.QueryOpID(ctx, root, "refs/heads/main", domain.SideEffectOpID("d2", 1, domain.ActionMerge, "refs/heads/main"))
		if err != nil || absent || !known {
			t.Fatalf("rejected op query committed=%v known=%v err=%v", absent, known, err)
		}
	})

	// Return the protected ref and worktree to the base commit, then publish two siblings.
	gitRun(t, root, "checkout", "main")
	gitRun(t, root, "reset", "--hard", base)
	cOID := branchFrom(t, root, "main", "fleet/d3/r2", "a.txt", "aaa\n", "aaa")
	dOID := branchFrom(t, root, "main", "fleet/d4/r2", "b.txt", "bbb\n", "bbb")

	t.Run("sibling deliveries land without a merge commit", func(t *testing.T) {
		runner := NewRunner(&localGit{}, &fenceFake{tr: &trace{}})
		var res RunResult
		for _, c := range []Candidate{fleetCand("d3", 2, cOID), fleetCand("d4", 2, dOID)} {
			var err error
			if res, err = runner.Execute(ctx, root, "merge-run", 4, "repo-1", c); err != nil || res.State != domain.SideEffectCommitted {
				t.Fatalf("%s: result %+v err %v", c.DossierID, res, err)
			}
		}
		main := rev(t, root, "refs/heads/main")
		if main != res.PublishedOID {
			t.Fatalf("main %s published %s", main, res.PublishedOID)
		}
		if got, err := gitOut(ctx, root, "log", "--format=%s", base+".."+main); err != nil || got != "bbb\naaa" {
			t.Fatalf("protected history = %q (%v), want both deliveries and no merge commit", got, err)
		}
		if leftover := refsUnder(t, root, "refs/teuet"); leftover != "" {
			t.Fatalf("temporary refs remain: %s", leftover)
		}
	})

	t.Run("successor observes the op id and does not move the ref again", func(t *testing.T) {
		before := rev(t, root, "refs/heads/main")
		fence := &fenceFake{tr: &trace{}}
		git := &localGit{}
		res, err := NewRunner(git, fence).Execute(ctx, root, "merge-run", 9, "repo-1", fleetCand("d3", 2, cOID))
		if err != nil {
			t.Fatal(err)
		}
		if res.State != domain.SideEffectCommitted || rev(t, root, "refs/heads/main") != before {
			t.Fatalf("successor result %+v ref %s", res, rev(t, root, "refs/heads/main"))
		}
		pushed := 0
		for _, line := range fence.tr.lines {
			if strings.HasPrefix(line, "record committed") {
				pushed++
			}
		}
		if pushed != 1 {
			t.Fatalf("successor records = %d\n%s", pushed, strings.Join(fence.tr.lines, "\n"))
		}
	})
}

func fleetCand(id string, rev int, oid string) Candidate {
	c := cand(id, 1)
	c.IntentRev = domain.Revision(rev)
	c.CommitOID = oid
	c.Branch = "refs/heads/fleet/" + id + "/r" + fmt.Sprint(rev)
	return c
}

func initRepo(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "init", "--initial-branch=main", "--template=")
	return root
}

func commitFile(t *testing.T, root, name, body, message string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "--", name)
	gitRun(t, root, "commit", "-m", message)
	return rev(t, root, "HEAD")
}

func branchFrom(t *testing.T, root, start, branch, name, body, message string) string {
	t.Helper()
	gitRun(t, root, "checkout", start)
	gitRun(t, root, "checkout", "-b", branch)
	return commitFile(t, root, name, body, message)
}

func rev(t *testing.T, root, ref string) string {
	t.Helper()
	out, err := gitOut(t.Context(), root, "rev-parse", "--verify", "--end-of-options", ref)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func refsUnder(t *testing.T, root, prefix string) string {
	t.Helper()
	out, err := gitOut(t.Context(), root, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func gitRun(t *testing.T, root string, args ...string) {
	t.Helper()
	if _, err := gitOut(t.Context(), root, args...); err != nil {
		t.Fatal(err)
	}
}

func gitOut(ctx context.Context, root string, args ...string) (string, error) {
	out, err := RunGitCombined(ctx, func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, "git", append([]string{
			"--no-pager",
			"-c", "advice.detachedHead=false",
			"-c", "user.name=Merge Runner",
			"-c", "user.email=merge@example.invalid",
			"-c", "commit.gpgSign=false",
			"-c", "core.hooksPath=" + os.DevNull,
			"-C", root,
		}, args...)...)
		cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "GIT_") })
		cmd.Env = append(cmd.Env, testcmd.GitConfigEnv()...)
		cmd.Env = append(cmd.Env,
			"GIT_AUTHOR_DATE=2025-01-02T03:04:05Z",
			"GIT_COMMITTER_DATE=2025-01-02T03:04:05Z",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_ALLOW_PROTOCOL=",
			"GIT_NO_LAZY_FETCH=1",
		)
		return cmd
	})
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("git %s: %w (%s)", args[0], err, text)
	}
	return text, nil
}

func TestPatchIdentityDistinguishesGuardLocations(t *testing.T) {
	const file = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n"
	const guard = "+\tif x == nil { return }\n"
	for _, tc := range []struct{ name, first, second string }{
		{"function in header", "@@ -4,0 +5 @@ func first() {\n", "@@ -14,0 +15 @@ func second() {\n"},
		{"function in context", "@@ -4 +4,2 @@\n func first() {\n", "@@ -14 +14,2 @@\n func second() {\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := PatchIdentityFromDiff(file + tc.first + guard)
			second := PatchIdentityFromDiff(file + tc.second + guard)
			if first == "" || second == "" || first == second {
				t.Fatalf("guard identities for different functions = %q and %q", first, second)
			}
		})
	}
}

func TestPatchIdentityFromDiff(t *testing.T) {
	u1 := "diff --git a/a.go b/a.go\nindex 1111111..2222222 100644\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,3 @@\n package a\n+// ok\n var x = 1\n"
	u3Rebased := "diff --git a/a.go b/a.go\nindex 3333333..4444444 100644\n--- a/a.go\n+++ b/a.go\n@@ -10,3 +10,4 @@\n // header\n package a\n+// ok\n var x = 1\n"
	changed := "diff --git a/a.go b/a.go\nindex 3333333..5555555 100644\n--- a/a.go\n+++ b/a.go\n@@ -10,3 +10,4 @@\n package a\n+// changed\n var x = 1\n"

	id1 := PatchIdentityFromDiff(u1)
	if id1 == "" {
		t.Fatal("expected non-empty patch identity for unified=1 diff")
	}
	if got := PatchIdentityFromDiff(u3Rebased); got != id1 {
		t.Fatalf("rebased unified=3 diff identity = %q, want %q", got, id1)
	}
	if got := PatchIdentityFromDiff(changed); got == id1 {
		t.Fatalf("changed diff produced same identity %q", got)
	}
	if got := PatchIdentityFromDiff(u1 + "... [diff truncated]\n"); got != "" {
		t.Fatalf("truncated diff identity = %q, want empty", got)
	}
	binarySummary := "diff --git a/img.png b/img.png\nindex 1111111..2222222 100644\nBinary files a/img.png and b/img.png differ\n"
	if got := PatchIdentityFromDiff(binarySummary); got != "" {
		t.Fatalf("unexpanded binary diff identity = %q, want empty", got)
	}
}
