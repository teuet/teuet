package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// A pass of the declared scoped check serves a later verifier of the same tree as long as that
// run tested every package that is due; one more package, or a failure, runs the tests.
func TestDeclaredScopedCheckReusesPassThatCoversItsPackages(t *testing.T) {
	m := newCombinedModule(t)
	root := testGit(t, m.repo, "rev-parse", "HEAD")
	afterC := m.commit(t, "touch c", map[string]string{"c/c.go": "package c\n\nfunc One() int { return 2 - 1 }\n"})
	head := m.commit(t, "touch b", map[string]string{"b/b.go": "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n"})
	broken := m.commit(t, "break b", map[string]string{"b/b.go": "package b\n\nfunc Double() int { return 0 }\n"})

	casRoot := t.TempDir()
	ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": m.repo}, CASRoot: casRoot},
		&fakeKernelClient{}, nil, NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime}).(*agent)
	runs := 0
	verify := func(commit, base string) kernel.ProbeEvidence {
		t.Helper()
		runs++
		hash := storeCommitEnvelope(t, casRoot, commit)
		// As after the merge, the recorded base selects the packages.
		brief, err := json.Marshal(verifyBriefPayload{
			DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: base, ScopedBase: base,
			Published: map[domain.ID]string{"repo-1": commit},
			Checks:    []domain.Check{{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec}},
		})
		if err != nil {
			t.Fatal(err)
		}
		run := domain.Run{ID: domain.ID(fmt.Sprintf("run-%d", runs)), Role: domain.RunVerifier, DossierID: ptr(domain.ID("d-alice")), IntentRev: 1, LeaseEpoch: 1}
		receipt := ag.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(brief)})
		if len(receipt.Probes) != 1 {
			t.Fatalf("receipt = %+v, want one probe", receipt)
		}
		return receipt.Probes[0]
	}

	onlyB := verify(head, afterC)
	if onlyB.Result != domain.VerificationPass || onlyB.ReusedFrom != "" {
		t.Fatalf("first run = %+v, want a fresh pass", onlyB)
	}
	if again := verify(head, afterC); again.Result != domain.VerificationPass || again.ReusedFrom != onlyB.EvidenceSHA256 {
		t.Fatalf("same packages = %+v, want a reuse of %s", again, onlyB.EvidenceSHA256)
	}
	both := verify(head, root)
	if both.Result != domain.VerificationPass || both.ReusedFrom != "" {
		t.Fatalf("one more package = %+v, want a fresh pass", both)
	}
	if again := verify(head, root); again.ReusedFrom != both.EvidenceSHA256 {
		t.Fatalf("both packages again = %+v, want a reuse of %s", again, both.EvidenceSHA256)
	}
	if fewer := verify(head, afterC); fewer.ReusedFrom == "" {
		t.Fatalf("fewer packages = %+v, want a reuse", fewer)
	}
	for range 2 {
		if failed := verify(broken, head); failed.Result != domain.VerificationFail || failed.ReusedFrom != "" {
			t.Fatalf("broken tree = %+v, want a fresh failure", failed)
		}
	}
}

func TestDeclaredScopedCheckReusesReplayPass(t *testing.T) {
	m := newCombinedModule(t)
	delivery := m.branch(t, "bob", "change b", map[string]string{
		"b/b.go": "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return a.Limit() * 2 }\n",
	})
	m.commit(t, "add a test on main", map[string]string{
		"b/additional_test.go": "package b\nimport \"testing\"\nfunc TestAlsoDouble(t *testing.T) { if Double() != 20 { t.Fatal(Double()) } }\n",
	})
	plainMarker := filepath.Join(t.TempDir(), "plain-runs")
	plainRuns := func() int {
		t.Helper()
		raw, err := os.ReadFile(plainMarker)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(raw), "run\n")
	}
	checks := []domain.Check{
		{ID: "vet", Kind: domain.CheckProbe, Required: true, Spec: fmt.Sprintf("echo run >> %q && go vet ./...", plainMarker)},
		{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec},
	}
	casRoot := t.TempDir()
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": m.repo}, CASRoot: casRoot},
		client, nil, NewGitWorktreeManager(t.TempDir()), merge.NewRunner(NewLocalGit(client), NewFence(client)),
		plugin.NewCommandVerifier(casRoot), fixedClock{baseTime}).(*agent)
	hash := storeCommitEnvelope(t, casRoot, delivery)
	execute := func(id domain.ID, role domain.RunRole, brief any) kernel.RunReceipt {
		t.Helper()
		raw, err := json.Marshal(brief)
		if err != nil {
			t.Fatal(err)
		}
		run := domain.Run{ID: id, Role: role, DossierID: ptr(domain.ID("bob")), IntentRev: 1, LeaseEpoch: 1}
		receipt := ag.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(raw)})
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("%s receipt = %+v", id, receipt)
		}
		return receipt
	}
	verify := verifyBriefPayload{DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: "refs/heads/main", Checks: checks}
	before := execute("before-merge", domain.RunVerifier, verify)
	if len(before.Probes) != 2 || before.Probes[0].Result != domain.VerificationPass || before.Probes[1].Result != domain.VerificationPass || before.Probes[1].ScopedBase == "" {
		t.Fatalf("pre-merge probes = %+v, want plain and scoped passes with a base", before.Probes)
	}
	if plainRuns() != 1 || before.Probes[0].ReusedFrom != "" {
		t.Fatalf("pre-merge plain runs = %d, reused_from = %q, want 1 fresh run", plainRuns(), before.Probes[0].ReusedFrom)
	}
	execute("merge", domain.RunMerge, mergeBatchInput{DeliverySHA256: hash, Batch: merge.Batch{
		RepoID: "repo-1", TargetRef: "refs/heads/main", Candidates: []merge.Candidate{
			{DossierID: "bob", RunID: "worker", IntentRev: 1, Branch: "fleet/bob", Checks: checks},
		},
	}})
	landed := client.recordSideEffect[len(client.recordSideEffect)-1]
	if landed.State != domain.SideEffectCommitted || m.runs(t) != 2 || plainRuns() != 2 {
		t.Fatalf("merge state = %s, scoped runs = %d, plain runs = %d, want committed with 2 each", landed.State, m.runs(t), plainRuns())
	}
	verify.BaseRef = ""
	verify.ScopedBase = before.Probes[1].ScopedBase
	verify.Published = map[domain.ID]string{"repo-1": landed.ResultRef}
	after := execute("after-merge", domain.RunVerifier, verify)
	if len(after.Probes) != 2 || after.Probes[0].Result != domain.VerificationPass || after.Probes[1].Result != domain.VerificationPass {
		t.Fatalf("post-merge probes = %+v, want two passes", after.Probes)
	}
	// The post-merge verifier reuses the plain check's combined-test pass on the same tree.
	if plainRuns() != 2 || after.Probes[0].ReusedFrom == "" || after.Probes[0].ReusedFrom == before.Probes[0].EvidenceSHA256 {
		t.Fatalf("plain runs = %d, reused_from = %q, want 2 total and reuse of the replay pass", plainRuns(), after.Probes[0].ReusedFrom)
	}
	probe := after.Probes[1]
	if m.runs(t) != 2 || probe.ReusedFrom == "" || probe.ReusedFrom == before.Probes[1].EvidenceSHA256 {
		t.Fatalf("executions = %d, reused_from = %q, want two executions total and reuse of the replay pass", m.runs(t), probe.ReusedFrom)
	}

	// Another tree runs the plain check again.
	other := m.commit(t, "change c", map[string]string{"c/c.go": "package c\n\nfunc One() int { return 3 - 2 }\n"})
	verify.Published = map[domain.ID]string{"repo-1": other}
	again := execute("other-tree", domain.RunVerifier, verify)
	if plainRuns() != 3 || again.Probes[0].Result != domain.VerificationPass || again.Probes[0].ReusedFrom != "" {
		t.Fatalf("other tree: plain runs = %d, probe = %+v, want a fresh pass", plainRuns(), again.Probes[0])
	}

	// A later combined test reuses the recorded pass on the same tree.
	combined := context.WithValue(t.Context(), combinedCacheKey{}, combinedCache{
		has: func(ctx context.Context, repoRoot, ref string, check domain.Check) bool {
			return plugin.HasPlainPass(ctx, casRoot, repoRoot, ref, check)
		},
		record: func(ctx context.Context, dir string, check domain.Check, result plugin.RunCommandResult) {
			plugin.RecordPass(ctx, casRoot, plugin.VerifyRequest{
				RunID: "merge-2", LeaseEpoch: 1, DossierID: "bob", IntentRev: 1,
				DeliverySHA256: hash, Worktree: dir, Check: check,
			}, result)
		},
	})
	if err := testChecks(combined, m.repo, landed.ResultRef, landed.ResultRef, checks[:1]); err != nil {
		t.Fatalf("repeated combined test: %v", err)
	}
	if plainRuns() != 3 {
		t.Fatalf("repeated combined test: plain runs = %d, want 3 (reused earlier pass)", plainRuns())
	}

	verify.BaseRef = "refs/heads/main"
	verify.Published = nil
	verify.Replay = true
	held := execute("held-merge", domain.RunVerifier, verify)
	if len(held.Probes) == 0 {
		t.Fatal("replayed verifier reported no probes")
	}
	tree := testGit(t, m.repo, "rev-parse", other+"^{tree}")
	for _, probe := range held.Probes {
		if probe.TestedCommit == "" || probe.TestedTree != tree {
			t.Fatalf("probe %s checked commit %q tree %q, want a commit on tree %s", probe.CheckID, probe.TestedCommit, probe.TestedTree, tree)
		}
	}
}

func TestHeldProofDoesNotReuseCombinedPass(t *testing.T) {
	m := newCombinedModule(t)
	head := testGit(t, m.repo, "rev-parse", "HEAD")
	cas := t.TempDir()
	check := domain.Check{ID: "release-validation", Kind: domain.CheckProbe, Required: true,
		Spec: `case "$TEUET_DOSSIER_ID" in item-1) test -f release.manifest;; *) true;; esac`}
	request := plugin.VerifyRequest{RunID: "verify-1", LeaseEpoch: 1, DossierID: "item-1",
		IntentRev: 1, Worktree: m.repo, Check: check, Fresh: true}
	fresh, err := plugin.NewCommandVerifier(cas).Verify(t.Context(), request)
	if err != nil || fresh.Result != domain.VerificationFail {
		t.Fatalf("fresh verifier = %s, %v; want fail", fresh.Result, err)
	}
	combined := context.WithValue(t.Context(), combinedCacheKey{}, combinedCache{
		record: func(ctx context.Context, dir string, check domain.Check, result plugin.RunCommandResult) {
			combinedReq := request
			combinedReq.Worktree = dir
			combinedReq.Fresh = false
			plugin.RecordPass(ctx, cas, combinedReq, result)
		},
	})
	if err := testChecks(combined, m.repo, head, head, []domain.Check{check}); err != nil {
		t.Fatal(err)
	}
	after, err := plugin.NewCommandVerifier(cas).Verify(t.Context(), request)
	if err != nil || after.Result != domain.VerificationFail {
		t.Fatalf("fresh verifier = %s, verifier after combined = %s (reused=%t), err=%v; want fail", fresh.Result, after.Result, after.ReusedFrom != "", err)
	}
}

func TestCombinedTestTipLegReusesRecordedPass(t *testing.T) {
	m := newCombinedModule(t)
	tip := testGit(t, m.repo, "rev-parse", "HEAD")
	tipTree := testGit(t, m.repo, "rev-parse", tip+"^{tree}")
	broken := m.branch(t, "broken", "add failing marker", map[string]string{"fail": "1\n"})
	brokenTree := testGit(t, m.repo, "rev-parse", broken+"^{tree}")

	marker := filepath.Join(t.TempDir(), "tip-runs")
	runsFor := func(tree string) int {
		t.Helper()
		raw, err := os.ReadFile(marker)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(raw), tree+"\n")
	}
	check := domain.Check{
		ID: "check-ok", Kind: domain.CheckProbe, Required: true,
		Spec: fmt.Sprintf(`git rev-parse HEAD^{tree} >> %q && test ! -f fail`, marker),
	}
	casRoot := t.TempDir()
	combined := context.WithValue(t.Context(), combinedCacheKey{}, combinedCache{
		has: func(ctx context.Context, repoRoot, ref string, check domain.Check) bool {
			return plugin.HasPlainPass(ctx, casRoot, repoRoot, ref, check)
		},
		record: func(ctx context.Context, dir string, check domain.Check, result plugin.RunCommandResult) {
			plugin.RecordPass(ctx, casRoot, plugin.VerifyRequest{
				RunID: "merge-1", LeaseEpoch: 1, DossierID: "bob", IntentRev: 1,
				Worktree: dir, Check: check,
			}, result)
		},
	})

	// First failure comparison runs tip once and records its pass.
	err := testChecks(combined, m.repo, broken, tip, []domain.Check{check})
	if cf, ok := err.(*merge.CombinedFailure); !ok || cf.Tip != tip {
		t.Fatalf("first testChecks = %v, want *merge.CombinedFailure for tip %s", err, tip)
	}
	if runsFor(brokenTree) != 2 || runsFor(tipTree) != 1 {
		t.Fatalf("after first comparison: broken runs = %d, tip runs = %d; want 2 and 1", runsFor(brokenTree), runsFor(tipTree))
	}

	// Second failure comparison against the same tip reuses the recorded tip pass.
	err = testChecks(combined, m.repo, broken, tip, []domain.Check{check})
	if cf, ok := err.(*merge.CombinedFailure); !ok || cf.Tip != tip {
		t.Fatalf("second testChecks = %v, want *merge.CombinedFailure for tip %s", err, tip)
	}
	if runsFor(brokenTree) != 4 || runsFor(tipTree) != 1 {
		t.Fatalf("after second comparison: broken runs = %d, tip runs = %d; want 4 and 1", runsFor(brokenTree), runsFor(tipTree))
	}

	// A pass recorded on a new tip by an earlier combined test is reused by the tip leg.
	tip2 := m.commit(t, "advance tip", map[string]string{"note.txt": "ok\n"})
	tip2Tree := testGit(t, m.repo, "rev-parse", tip2+"^{tree}")
	if err := testChecks(combined, m.repo, tip2, tip2, []domain.Check{check}); err != nil {
		t.Fatalf("seed tip2 combined test: %v", err)
	}
	err = testChecks(combined, m.repo, broken, tip2, []domain.Check{check})
	if cf, ok := err.(*merge.CombinedFailure); !ok || cf.Tip != tip2 {
		t.Fatalf("tip2 comparison = %v, want *merge.CombinedFailure for tip %s", err, tip2)
	}
	if runsFor(tip2Tree) != 1 {
		t.Fatalf("tip2 runs = %d, want 1 (reused earlier combined pass)", runsFor(tip2Tree))
	}
}
