package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestNodeStartFinishesInterruptedCheckout(t *testing.T) {
	const target = "refs/heads/main"
	for _, state := range []string{"old", "dirty", "already updated", "shared tracking"} {
		t.Run(state, func(t *testing.T) {
			root := testRepository(t)
			base := testGit(t, root, "rev-parse", "HEAD")
			tip := deliver(t, root, "fleet/delivery", "main", "landed", "new", "A <a@example.invalid>")
			testGit(t, root, "checkout", "main")
			var op domain.Hash
			if state != "shared tracking" {
				op = domain.SideEffectOpID("interrupted", 1, domain.ActionMerge, target)
				testGit(t, root, "update-ref", merge.OperationRef(op), tip)
			}
			record, err := json.Marshal(map[string]string{
				"op_id": string(op), "target": target, "old_oid": base, "new_oid": tip, "worktree": root,
			})
			if err != nil {
				t.Fatal(err)
			}
			const name = ".git/teuet-checkout-recovery"
			writeFile(t, root, name, string(record))
			testGit(t, root, "update-ref", target, tip, base)
			if status := testGit(t, root, "status", "--porcelain"); status != "D  landed" {
				t.Fatalf("interrupted status = %q", status)
			}
			switch state {
			case "dirty":
				writeFile(t, root, "local", "edits")
			case "already updated":
				testGit(t, root, "read-tree", "-m", "-u", base, tip)
			}
			var stderr bytes.Buffer
			ag := New(Config{NodeID: "node", RepoRoots: map[domain.ID]string{"repo": root, "external": ""}, Stderr: &stderr},
				&fakeKernelClient{}, nil, nil, nil, nil, fixedClock{baseTime})
			if worked, err := ag.RunOnce(t.Context()); err != nil || worked {
				t.Fatalf("idle node = %v, %v", worked, err)
			}
			status := testGit(t, root, "status", "--porcelain")
			if state == "dirty" {
				if status != "D  landed\n?? local" || !strings.Contains(stderr.String(), root) ||
					!strings.Contains(stderr.String(), "git read-tree -m -u "+base+" HEAD") {
					t.Fatalf("dirty checkout status = %q, notice = %q", status, stderr.String())
				}
			} else if status != "" || stderr.Len() != 0 {
				t.Fatalf("status after startup = %q, notice = %q", status, stderr.String())
			}
			if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery record still present: %v", err)
			}
		})
	}
}

func TestMergePublishesWithBuiltBase(t *testing.T) {
	root := testRepository(t)
	tip := deliver(t, root, "fleet/delivery", "main", "delivery.txt", "delivery\n", "Ada <ada@example.invalid>")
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
	// rebuilds onto the moved tip and submits the replayed head for publication.
	published := testGit(t, root, "rev-parse", "main")
	request := client.checkRequests[len(client.checkRequests)-1].Publish
	if request == nil || testGit(t, root, "rev-parse", "main^") != moved || request.NewOID != published {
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
	if runtime.GOOS == "windows" {
		t.Skip("The Git shim is a Unix executable shell script.")
	}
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
    *" rebase "*) touch "$TEUET_TEST_REPLAYING"; exec sleep 30 ;;
esac
exec "$TEUET_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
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
			t.Fatalf("did not reach rebase invocation: %v", <-done)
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
	if runtime.GOOS == "windows" {
		// Git for Windows commonly applies CRLF conversion outside the repository.
		config := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(config, []byte("[core]\n\tautocrlf = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", config)
	}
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
		if runtime.GOOS == "windows" {
			content := readFile(t, root, "shared.txt")
			if content != "one from a\r\ntwo\r\nthree\r\n" {
				t.Fatalf("published checkout content = %q, want CRLF line endings", content)
			}
		}
		if status := testGit(t, root, "status", "--porcelain"); status != "" {
			t.Fatalf("published checkout is dirty: %q", status)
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
		if publication == nil || publication.NewOID != main {
			t.Fatalf("publication = %+v, want %s", publication, main)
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

func TestPublishReplaysOnlyUnlandedChanges(t *testing.T) {
	for _, landing := range []string{"unchanged", "repaired", "already contained"} {
		t.Run(landing, func(t *testing.T) {
			root := testRepository(t)
			base := testGit(t, root, "rev-parse", "main")
			const author = "Ada <ada@example.invalid>"
			first := deliver(t, root, "fleet/first", base, "first.txt", "first\n", author)
			inherited := deliver(t, root, "fleet/first", "", "second.txt", "second\n", author)
			tip := inherited
			wantCount := "0"
			if landing != "already contained" {
				tip = deliver(t, root, "fleet/next", inherited, "next.txt", "next\n", author)
				wantCount = "1"
			}

			testGit(t, root, "checkout", "main")
			deliver(t, root, "main", "", "other.txt", "other\n", author)
			testGit(t, root, "cherry-pick", first)
			if landing == "unchanged" {
				testGit(t, root, "cherry-pick", inherited)
			} else {
				// The first patch landed with a new commit ID. The repair then changed
				// that file and included the second patch in a larger commit.
				writeFile(t, root, "first.txt", "repaired\n")
				deliver(t, root, "main", "", "second.txt", "second\n", author)
				testGit(t, root, "add", "first.txt")
				testGit(t, root, "commit", "--amend", "--no-edit")
			}
			main := testGit(t, root, "rev-parse", "main")
			client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
			res, err := merge.NewRunner(NewLocalGit(client), NewFence(client)).Execute(t.Context(), root, "merge", 1, "", merge.Candidate{
				DossierID: "next", RunID: "worker", IntentRev: 1, Branch: "fleet/next", CommitOID: tip, TargetRef: "refs/heads/main",
			})
			if err != nil || res.State != domain.SideEffectCommitted {
				t.Fatalf("publish = %+v, %v", res, err)
			}
			if got := testGit(t, root, "rev-list", "--count", main+"..main"); got != wantCount {
				t.Fatalf("published %s commits, want %s", got, wantCount)
			}
			if wantCount == "1" {
				if got := testGit(t, root, "diff", "--name-only", main, "main"); got != "next.txt" {
					t.Fatalf("changed files = %q, want next.txt", got)
				}
				if got := testGit(t, root, "show", "main:next.txt"); got != "next" {
					t.Fatalf("published next.txt = %q, want next", got)
				}
			}
		})
	}
}

func TestPublishDropsEmptyCommitOnCurrentBase(t *testing.T) {
	root := testRepository(t)
	base := testGit(t, root, "rev-parse", "main")
	testGit(t, root, "checkout", "-b", "fleet/delivery")
	testGit(t, root, "commit", "--allow-empty", "-m", "empty")
	tip := deliver(t, root, "fleet/delivery", "", "delivery.txt", "delivery\n", "Ada <ada@example.invalid>")
	testGit(t, root, "checkout", "main")
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	res, err := merge.NewRunner(NewLocalGit(client), NewFence(client)).Execute(t.Context(), root, "merge", 1, "", merge.Candidate{
		DossierID: "delivery", RunID: "worker", IntentRev: 1, Branch: "fleet/delivery", CommitOID: tip, TargetRef: "refs/heads/main",
	})
	if err != nil || res.State != domain.SideEffectCommitted {
		t.Fatalf("publish = %+v, %v", res, err)
	}
	if got := testGit(t, root, "rev-parse", "main^"); got != base {
		t.Fatalf("published parent = %s, want %s", got, base)
	}
	if got, want := authorship(t, root, "main"), authorship(t, root, tip); got != want {
		t.Fatalf("published commit = %q, want %q", got, want)
	}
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

func TestLandingReportOutlastsServerRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease, stop := context.WithCancel(t.Context())
		defer stop()
		work, cancel := context.WithTimeout(context.WithValue(lease, reportContextKey{}, lease), time.Second)
		defer cancel()
		client := &restartingServer{ready: time.Now().Add(77 * time.Second)}
		fence := NewFence(client)
		err := fence.RecordOutcome(WithLeaseNonce(work, "nonce"), "op", "run", 1, domain.SideEffectCommitted, "tip", "")
		if err != nil || client.report.ResultRef != "tip" || client.report.LeaseNonce != "nonce" {
			t.Fatalf("report after restart = %+v, %v", client.report, err)
		}
		client.ready = time.Now().Add(time.Hour)
		client.stop = stop
		err = fence.RecordOutcome(work, "op", "run", 1, domain.SideEffectCommitted, "tip", "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("report after lease ended = %v", err)
		}
	})
}

type restartingServer struct {
	KernelClient
	ready  time.Time
	report kernel.RecordSideEffectRequest
	stop   context.CancelFunc
}

func (s *restartingServer) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	if s.stop != nil {
		s.stop()
	}
	if time.Now().Before(s.ready) {
		return domain.SideEffect{}, io.EOF
	}
	s.report = req
	return domain.SideEffect{}, ctx.Err()
}

func TestPublishRetriesTransientFenceError(t *testing.T) {
	root := testRepository(t)
	tip := deliver(t, root, "fleet/delivery", "main", "delivery.txt", "delivery\n", "Ada <ada@example.invalid>")
	testGit(t, root, "checkout", "main")
	client := &transientPublishClient{
		fakeKernelClient: &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}},
		dropFirst:        true,
	}
	candidate := merge.Candidate{
		DossierID: "delivery", RunID: "worker", IntentRev: 1, Branch: "fleet/delivery", CommitOID: tip, TargetRef: "refs/heads/main",
	}
	res, err := merge.NewRunner(NewLocalGit(client), NewFence(client)).Execute(t.Context(), root, "merge", 1, "", candidate)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if res.State != domain.SideEffectCommitted || res.PublishedOID != tip {
		t.Fatalf("Execute() = %+v, want committed %s", res, tip)
	}
	if client.publishAttempts != 2 {
		t.Fatalf("publish CheckSideEffect attempts = %d, want 2", client.publishAttempts)
	}
	if got := testGit(t, root, "rev-parse", "main"); got != tip {
		t.Fatalf("main = %s, want %s", got, tip)
	}
}

type transientPublishClient struct {
	*fakeKernelClient
	dropFirst       bool
	publishAttempts int
}

func (c *transientPublishClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	if req.Publish != nil {
		c.publishAttempts++
		if c.dropFirst {
			c.dropFirst = false
			return kernel.CheckSideEffectResult{}, io.EOF
		}
	}
	return c.fakeKernelClient.CheckSideEffect(ctx, req)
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
