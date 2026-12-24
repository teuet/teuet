package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
)

func TestMergePublishesWithBuiltBase(t *testing.T) {
	root := testRepository(t)
	testGit(t, root, "checkout", "-b", "fleet/delivery")
	testGit(t, root, "commit", "--allow-empty", "-m", "delivery")
	tip := testGit(t, root, "rev-parse", "HEAD")
	testGit(t, root, "checkout", "main")
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	var moved string
	fence := &advancingFence{Fence: NewFence(client), advance: func() {
		testGit(t, root, "commit", "--allow-empty", "-m", "concurrent delivery")
		moved = testGit(t, root, "rev-parse", "main")
	}}
	const target = "refs/heads/main"
	candidate := merge.Candidate{
		DossierID: "delivery", RunID: "worker", IntentRev: 1, Branch: "fleet/delivery", CommitOID: tip, TargetRef: target,
	}
	runner := merge.NewRunner(NewLocalGit(client), fence)
	if _, err := runner.Execute(t.Context(), root, "merge", 1, "", candidate); err != nil {
		t.Fatal(err)
	}
	// The first publish attempt loses the race to the concurrent advance; the runner
	// rebuilds onto the moved tip and republishes. The final publish check carries that
	// rebuilt base and its replayed head, not the superseded first attempt's.
	published := testGit(t, root, "rev-parse", "main")
	request := client.checkRequests[len(client.checkRequests)-1].Publish
	if request == nil || request.OldOID != moved || request.NewOID != published {
		t.Fatalf("publication = %+v, want rebuilt base %s and published %s", request, moved, published)
	}
}

type advancingFence struct {
	merge.Fence
	checks  int
	advance func()
}

func (f *advancingFence) Check(ctx context.Context, req merge.FenceCheckRequest) (merge.FenceCheckResult, error) {
	f.checks++
	if f.checks == 2 {
		f.advance()
	}
	return f.Fence.Check(ctx, req)
}

func TestApplyCandidateRejectsUnrelatedHistory(t *testing.T) {
	root := testRepository(t)
	base := testGit(t, root, "rev-parse", "HEAD")
	testGit(t, root, "checkout", "--orphan", "fleet/unrelated")
	testGit(t, root, "commit", "--allow-empty", "-m", "unrelated root")
	tip := testGit(t, root, "rev-parse", "HEAD")
	git := NewLocalGit(nil)
	temp, err := git.CreateTempRef(t.Context(), root, base)
	if err != nil {
		t.Fatal(err)
	}
	_, err = git.ApplyCandidate(t.Context(), root, temp, merge.Candidate{CommitOID: tip})
	if !errors.Is(err, merge.ErrApplyFailed) {
		t.Fatalf("unrelated history = %v, want candidate rejection", err)
	}
}

func TestCancelledReplayCleansWorktree(t *testing.T) {
	root := testRepository(t)
	base := testGit(t, root, "rev-parse", "HEAD")
	testGit(t, root, "commit", "--allow-empty", "-m", "candidate")
	tip := testGit(t, root, "rev-parse", "HEAD")
	before := testGit(t, root, "worktree", "list", "--porcelain")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEUET_TEST_GIT", git)
	signal := filepath.Join(t.TempDir(), "replaying")
	t.Setenv("TEUET_TEST_REPLAYING", signal)
	script := `#!/bin/sh
case "$*" in
    *" cherry-pick "*) touch "$TEUET_TEST_REPLAYING"; exec sleep 30 ;;
esac
exec "$TEUET_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := replay(ctx, root, base, tip)
		done <- err
	}()
	for {
		if _, err := os.Stat(signal); err == nil {
			cancel()
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("did not reach cherry-pick invocation: %v", <-done)
		}
		time.Sleep(time.Millisecond)
	}
	if err := <-done; err == nil {
		t.Fatal("cancelled replay succeeded")
	}
	if got := testGit(t, root, "worktree", "list", "--porcelain"); got != before {
		t.Fatalf("cancelled replay left a registered worktree:\n%s", got)
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatalf("cancelled replay left scratch entries %v: %v", entries, err)
	}
}

// Publishing only ever fast-forwards the protected ref (SPEC §4.9): straight to the
// delivery commit when its base is current, otherwise to the delivery commits replayed
// onto the tip with their authorship and messages intact. This runs against the host's
// installed Git (F2, dogfood 2026-12-11).
func TestPublishIsLinearAndKeepsAuthorship(t *testing.T) {
	root := testRepository(t)
	writeFile(t, root, "shared.txt", "one\ntwo\nthree\n")
	testGit(t, root, "add", "shared.txt")
	testGit(t, root, "commit", "-m", "base")
	base := testGit(t, root, "rev-parse", "HEAD")
	a := deliver(t, root, "fleet/a", base, "shared.txt", "one from a\ntwo\nthree\n", "Ada <ada@example.invalid>")
	b1 := deliver(t, root, "fleet/b", base, "shared.txt", "one\ntwo\nthree from b\n", "Bo <bo@example.invalid>")
	b2 := deliver(t, root, "fleet/b", "", "b.txt", "b\n", "Cy <cy@example.invalid>")
	c := deliver(t, root, "fleet/c", base, "shared.txt", "one from c\ntwo\nthree\n", "Cai <cai@example.invalid>")
	testGit(t, root, "checkout", "main")

	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	runner := merge.NewRunner(NewLocalGit(client), NewFence(client))
	publish := func(dossier domain.ID, tip string) (merge.RunResult, kernel.RecordSideEffectRequest) {
		t.Helper()
		res, err := runner.Execute(t.Context(), root, "merge", 1, "", merge.Candidate{
			DossierID: dossier, RunID: "worker", IntentRev: 1, Branch: "fleet/" + string(dossier), CommitOID: tip, TargetRef: "refs/heads/main",
		})
		if err != nil {
			t.Fatal(err)
		}
		return res, client.recordSideEffect[len(client.recordSideEffect)-1]
	}

	t.Run("current base fast-forwards to the delivery commit", func(t *testing.T) {
		res, rec := publish("a", a)
		if got := testGit(t, root, "rev-parse", "main"); got != a || res.State != domain.SideEffectCommitted {
			t.Fatalf("main = %s, want delivery commit %s itself (%+v)", got, a, res)
		}
		if rec.State != domain.SideEffectCommitted || rec.ResultRef != a {
			t.Fatalf("recorded %+v, want committed %s", rec, a)
		}
	})

	t.Run("advanced tip replays each delivery commit", func(t *testing.T) {
		_, rec := publish("b", b2)
		main := testGit(t, root, "rev-parse", "main")
		if testGit(t, root, "rev-list", "--merges", base+"..main") != "" || testGit(t, root, "rev-parse", "main~2") != a {
			t.Fatalf("main is not b replayed onto a:\n%s", testGit(t, root, "log", "--graph", "--format=%h %an %s", "main"))
		}
		for i, delivered := range []string{b2, b1} {
			if got, want := authorship(t, root, fmt.Sprintf("main~%d", i)), authorship(t, root, delivered); got != want {
				t.Fatalf("replayed main~%d = %q, want %q", i, got, want)
			}
		}
		if got := testGit(t, root, "show", "main:shared.txt"); got != "one from a\ntwo\nthree from b" {
			t.Fatalf("replayed shared.txt = %q, want both line edits", got)
		}
		publication := client.checkRequests[len(client.checkRequests)-1].Publish
		if publication == nil || publication.OldOID != a || publication.NewOID != main {
			t.Fatalf("publication = %+v, want %s -> %s", publication, a, main)
		}
		if rec.State != domain.SideEffectCommitted || rec.ResultRef != main {
			t.Fatalf("recorded %+v, want committed %s", rec, main)
		}
	})

	t.Run("conflicting replay leaves the ref", func(t *testing.T) {
		before := testGit(t, root, "rev-parse", "main")
		worktrees := testGit(t, root, "worktree", "list", "--porcelain")
		res, rec := publish("c", c)
		if res.State != domain.SideEffectFenceRejected || testGit(t, root, "rev-parse", "main") != before {
			t.Fatalf("conflict result %+v moved main from %s", res, before)
		}
		if rec.State != domain.SideEffectFenceRejected {
			t.Fatalf("recorded %+v, want a rejected publish", rec)
		}
		if got := testGit(t, root, "worktree", "list", "--porcelain"); got != worktrees {
			t.Fatalf("conflicting replay left a worktree:\n%s", got)
		}
	})
}

// A rejected replay reports exactly the files Git left unmerged, by their real names, and at
// most one more than a correction shows.
func TestConflictingReplayReportsGitPaths(t *testing.T) {
	root := testRepository(t)
	base := testGit(t, root, "rev-parse", "HEAD")
	commit := func(branch, content string, files ...string) string {
		t.Helper()
		testGit(t, root, "checkout", "-B", branch, base)
		for _, file := range files {
			writeFile(t, root, file, content)
		}
		testGit(t, root, "add", ".")
		testGit(t, root, "commit", "-m", "write "+branch)
		return testGit(t, root, "rev-parse", "HEAD")
	}
	var many []string
	for i := range merge.MaxConflictPaths + 5 {
		many = append(many, fmt.Sprintf("many-%03d.txt", i))
	}
	for _, tc := range []struct{ conflicting, want []string }{
		{[]string{"a.txt", "b ä.txt"}, []string{"a.txt", "b ä.txt"}},
		{many, many[:merge.MaxConflictPaths+1]},
	} {
		commit("main", "main\n", tc.conflicting...)
		tip := commit("fleet/work", "work\n", append([]string{"clean.txt"}, tc.conflicting...)...)
		testGit(t, root, "checkout", "main")
		client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
		if _, err := merge.NewRunner(NewLocalGit(client), NewFence(client)).Execute(t.Context(), root, "merge", 1, "", merge.Candidate{
			DossierID: "work", RunID: "worker", IntentRev: 1, Branch: "fleet/work", CommitOID: tip, TargetRef: "refs/heads/main",
		}); err != nil {
			t.Fatal(err)
		}
		rec := client.recordSideEffect[len(client.recordSideEffect)-1]
		if rec.Reason != merge.ReasonRebaseConflict || !slices.Equal(rec.ConflictPaths, tc.want) {
			t.Fatalf("recorded %s with %q, want %q", rec.Reason, rec.ConflictPaths, tc.want)
		}
	}
}

// deliver commits content as author, on a new branch from start or on the current
// branch when start is empty. Its message carries a model trailer like a worker's.
func deliver(t *testing.T, repo, branch, start, path, content, author string) string {
	t.Helper()
	if start != "" {
		testGit(t, repo, "checkout", "-b", branch, start)
	}
	writeFile(t, repo, path, content)
	testGit(t, repo, "add", path)
	testGit(t, repo, "commit", "--author="+author, "-m", "deliver "+path, "-m", "Co-Authored-By: Model <model@example.invalid>")
	return testGit(t, repo, "rev-parse", "HEAD")
}

// authorship is what a replay keeps: the author, the committer identity, and the message.
func authorship(t *testing.T, repo, rev string) string {
	t.Helper()
	return testGit(t, repo, "log", "-1", "--date=raw", "--format=%an <%ae> %ad%n%cn <%ce>%n%B", rev)
}

func TestApplyCandidateEnvironmentFailure(t *testing.T) {
	repo := testRepository(t)
	baseOID := testGit(t, repo, "rev-parse", "HEAD")

	mg := NewLocalGit(nil)
	tempRef, err := mg.CreateTempRef(t.Context(), repo, baseOID)
	if err != nil {
		t.Fatalf("CreateTempRef: %v", err)
	}
	defer mg.DeleteTempRef(t.Context(), repo, tempRef)

	// A syntactically valid but nonexistent commit OID makes the underlying `git
	// merge-base` invocation itself fail (not a content conflict), the broken-invocation
	// case F2 asks to classify as environment rather than a generic failure.
	bogusCommit := strings.Repeat("a", 40)
	_, err = mg.ApplyCandidate(t.Context(), repo, tempRef, merge.Candidate{
		DossierID: "dos-broken", IntentRev: 1, RunID: "run-1", CommitOID: bogusCommit, TargetRef: "refs/heads/main",
	})
	if err == nil {
		t.Fatal("ApplyCandidate succeeded with a nonexistent commit oid")
	}
	if errors.Is(err, merge.ErrApplyFailed) {
		t.Fatalf("broken invocation misclassified as ErrApplyFailed: %v", err)
	}
	if !errors.Is(err, merge.ErrEnvironment) {
		t.Fatalf("ApplyCandidate error = %v, want ErrEnvironment", err)
	}
}

// executeMergeBatch's classification of merge.ErrEnvironment vs. a genuine merge failure
// (F2(b)) is covered by TestRunOnceVerifierAndMerge's merge run subtests in nodeagent_test.go.

// TestMergeRenumbersCollidingNewMigrations covers the production incident the dossier
// describes: two deliveries branch from the same tip and each add a migration at the
// same next version number. The first lands normally; applying the second (replayed
// onto the first's tip, since its own base is now stale) must renumber its own added
// migration to the next free version before the fast-forward, folded into the
// delivery's own commit rather than a separate fixup commit — the first delivery's
// file is never touched.
func TestMergeRenumbersCollidingNewMigrations(t *testing.T) {
	root := testRepository(t)
	writeFile(t, root, "internal/store/migrations/0001_init.sql", "-- init\n")
	testGit(t, root, "add", "internal/store/migrations/0001_init.sql")
	testGit(t, root, "commit", "-m", "shared base")
	common := testGit(t, root, "rev-parse", "HEAD")

	// Delivery A branches from common and adds the next migration, version 2.
	testGit(t, root, "checkout", "-b", "fleet/a", common)
	writeFile(t, root, "internal/store/migrations/0002_feature_a.sql", "-- a\n")
	testGit(t, root, "add", "internal/store/migrations/0002_feature_a.sql")
	testGit(t, root, "commit", "-m", "deliver a")
	tipA := testGit(t, root, "rev-parse", "HEAD")

	// Delivery B branches from the same common ancestor (before A merged) and happens to
	// pick the same next version number for an unrelated migration.
	testGit(t, root, "checkout", "-b", "fleet/b", common)
	writeFile(t, root, "internal/store/migrations/0002_feature_b.sql", "-- b\n")
	testGit(t, root, "add", "internal/store/migrations/0002_feature_b.sql")
	testGit(t, root, "commit", "-m", "deliver b")
	tipB := testGit(t, root, "rev-parse", "HEAD")

	// A lands first; main (the tip B is now combined with) is tipA.
	testGit(t, root, "checkout", "main")
	testGit(t, root, "merge", "--ff-only", "fleet/a")

	git := NewLocalGit(nil)
	temp, err := git.CreateTempRef(t.Context(), root, tipA)
	if err != nil {
		t.Fatal(err)
	}
	newOID, err := git.ApplyCandidate(t.Context(), root, temp, merge.Candidate{DossierID: "b", CommitOID: tipB})
	if err != nil {
		t.Fatalf("ApplyCandidate: %v", err)
	}

	// B's own migration was renamed to the next free version; A's file is untouched.
	tree := testGit(t, root, "ls-tree", "-r", "--name-only", newOID, "--", "internal/store/migrations")
	want := "internal/store/migrations/0001_init.sql\n" +
		"internal/store/migrations/0002_feature_a.sql\n" +
		"internal/store/migrations/0003_feature_b.sql"
	if tree != want {
		t.Fatalf("migrations tree =\n%s\nwant\n%s", tree, want)
	}

	// The rename is folded into B's own (replayed) commit: exactly one commit lands onto
	// tipA, keeping B's subject, not a separate fixup commit on top of it.
	log := testGit(t, root, "log", "--format=%s", tipA+".."+newOID)
	if log != "deliver b" {
		t.Fatalf("commits onto tipA = %q, want exactly one commit keeping B's own message", log)
	}
}

// TestMergeRefusesAlertsRebuildMissingTipKinds covers the case a mechanical rename must
// not paper over: the colliding migration rebuilds the alerts table, and the tip already
// carries an alert kind this delivery's own rebuild does not know about. Renaming it
// would silently drop that kind, so the merge refuses instead.
func TestMergeRefusesAlertsRebuildMissingTipKinds(t *testing.T) {
	root := testRepository(t)
	writeFile(t, root, "internal/store/migrations/0001_init.sql", "-- init\n")
	testGit(t, root, "add", "internal/store/migrations/0001_init.sql")
	testGit(t, root, "commit", "-m", "shared base")
	common := testGit(t, root, "rev-parse", "HEAD")

	alertsRebuild := func(kinds ...string) string {
		return "CREATE TABLE alerts_v2 (\n" +
			"    kind TEXT NOT NULL CHECK (kind IN ('" + strings.Join(kinds, "', '") + "'))\n" +
			");\n"
	}

	testGit(t, root, "checkout", "-b", "fleet/a", common)
	writeFile(t, root, "internal/store/migrations/0002_feature_a.sql", alertsRebuild("credential_invalid", "new_a_kind"))
	testGit(t, root, "add", "internal/store/migrations/0002_feature_a.sql")
	testGit(t, root, "commit", "-m", "deliver a")
	tipA := testGit(t, root, "rev-parse", "HEAD")

	testGit(t, root, "checkout", "-b", "fleet/b", common)
	writeFile(t, root, "internal/store/migrations/0002_feature_b.sql", alertsRebuild("credential_invalid", "new_b_kind"))
	testGit(t, root, "add", "internal/store/migrations/0002_feature_b.sql")
	testGit(t, root, "commit", "-m", "deliver b")
	tipB := testGit(t, root, "rev-parse", "HEAD")

	testGit(t, root, "checkout", "main")
	testGit(t, root, "merge", "--ff-only", "fleet/a")

	git := NewLocalGit(nil)
	temp, err := git.CreateTempRef(t.Context(), root, tipA)
	if err != nil {
		t.Fatal(err)
	}
	before := testGit(t, root, "rev-parse", "main")
	_, err = git.ApplyCandidate(t.Context(), root, temp, merge.Candidate{DossierID: "b", CommitOID: tipB})
	if !errors.Is(err, merge.ErrMigrationKindsRegression) {
		t.Fatalf("ApplyCandidate error = %v, want ErrMigrationKindsRegression", err)
	}
	if !strings.Contains(err.Error(), "new_a_kind") {
		t.Fatalf("error %q does not name the missing kind", err)
	}
	if testGit(t, root, "rev-parse", "main") != before {
		t.Fatalf("refused renumber still moved main")
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
