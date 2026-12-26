package nodeagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func TestVerifierChecksDeliveryOnLiveBranch(t *testing.T) {
	repo, _ := initTestRepo(t)
	commit := func(t *testing.T, files map[string]string) string {
		t.Helper()
		writeFiles(t, repo, files)
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "-m", "change")
		return gitIn(t, repo, "rev-parse", "HEAD")
	}
	commit(t, map[string]string{"common.txt": "broken\n"})
	gitIn(t, repo, "checkout", "-q", "-b", "alice", "main")
	behind := commit(t, map[string]string{"alice.txt": "alice\n"})
	gitIn(t, repo, "checkout", "-q", "-b", "bob", "main")
	conflicting := commit(t, map[string]string{"landed.txt": "bob\n"})
	gitIn(t, repo, "checkout", "-q", "main")
	head := commit(t, map[string]string{"landed.txt": "landed\n", "common.txt": "fixed\n"})
	gitIn(t, repo, "checkout", "-q", "-b", "carol", "main")
	onTop := commit(t, map[string]string{"carol.txt": "carol\n"})
	gitIn(t, repo, "checkout", "-q", "main")

	cas := t.TempDir()
	ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo}, CASRoot: cas},
		&fakeKernelClient{}, nil, NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(cas), fixedClock{baseTime}).(*agent)
	execute := func(t *testing.T, run domain.ID, payload verifyBriefPayload) kernel.RunReceipt {
		t.Helper()
		brief, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return ag.executeRun(t.Context(), domain.Run{ID: run, Role: domain.RunVerifier, DossierID: ptr(domain.ID("item-1")), IntentRev: 1, LeaseEpoch: 1}, kernel.PullLeaseResult{Brief: string(brief)})
	}
	verify := func(t *testing.T, run domain.ID, oid, spec string, replay bool) kernel.RunReceipt {
		t.Helper()
		hash := storeCommitEnvelope(t, cas, oid)
		return execute(t, run, verifyBriefPayload{DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: "refs/heads/main",
			Replay: replay, Checks: []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: spec}}})
	}
	passed := func(t *testing.T, receipt kernel.RunReceipt) kernel.ProbeEvidence {
		t.Helper()
		if receipt.Outcome != domain.RunSucceeded || len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass {
			t.Fatalf("receipt = %+v", receipt)
		}
		return receipt.Probes[0]
	}

	t.Run("behind main", func(t *testing.T) {
		count := filepath.ToSlash(filepath.Join(t.TempDir(), "runs"))
		spec := "echo run >> '" + count + "'; test -f alice.txt && grep -qx fixed common.txt"
		got := passed(t, verify(t, "run-1", behind, spec, true))
		if got.TestedCommit == "" || got.TestedCommit == behind || got.ReplayBasis["repo-1"].Base != head || !domain.ValidOID(got.TestedTree) || got.ReplayBasis["repo-1"].Tree != got.TestedTree {
			t.Fatalf("probe = %+v, want the delivery replayed on %s", got, head)
		}
		ctx := t.Context()
		g := &localMergeGit{}
		ref, err := g.CreateTempRef(ctx, repo, head)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = g.DeleteTempRef(ctx, repo, ref) }()
		candidate := merge.Candidate{CommitOID: behind, VerifiedTree: got.ReplayBasis["repo-1"].Tree,
			Checks: []domain.Check{{ID: "check-1", Spec: spec}}}
		if _, err := g.ApplyCandidate(ctx, repo, ref, candidate); err != nil {
			t.Fatal(err)
		}
		if err := g.VerifyTempRef(ctx, repo, ref, head, candidate); err != nil {
			t.Fatal(err)
		}
		if runs, err := os.ReadFile(count); err != nil || string(runs) != "run\n" {
			t.Fatalf("command runs = %q (%v), want one", runs, err)
		}
	})
	t.Run("on top of main", func(t *testing.T) {
		const spec = "test -f carol.txt"
		passed(t, verify(t, "ordinary", onTop, spec, false))
		if got := passed(t, verify(t, "run-2", onTop, spec, true)); got.TestedCommit != onTop || got.ReusedFrom != "" {
			t.Fatalf("tested %+v, want a fresh pass on %s", got, onTop)
		}
	})
	t.Run("in conflict with main", func(t *testing.T) {
		count := filepath.ToSlash(filepath.Join(t.TempDir(), "runs"))
		got := verify(t, "run-3", conflicting, "touch '"+count+"'", true)
		if got.Outcome != domain.RunSucceeded || len(got.Probes) != 0 || got.ReplayConflict == nil ||
			got.ReplayConflict.BaseOID != head || len(got.ReplayConflict.Paths) != 1 || got.ReplayConflict.Paths[0] != "landed.txt" {
			t.Fatalf("receipt = %+v, conflict = %+v", got, got.ReplayConflict)
		}
		if _, err := os.Stat(count); !os.IsNotExist(err) {
			t.Fatalf("conflicting delivery ran its probe, stat = %v", err)
		}
	})
	t.Run("no replay", func(t *testing.T) {
		if got := passed(t, verify(t, "run-4", behind, "test ! -f landed.txt", false)).TestedCommit; got != "" {
			t.Fatalf("tested %q, want no commit", got)
		}
	})
	t.Run("repeat uses passing evidence only on its tree", func(t *testing.T) {
		first := passed(t, verify(t, "first", behind, "test -f alice.txt", true))
		hash := storeCommitEnvelope(t, cas, behind)
		payload := verifyBriefPayload{DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: "refs/heads/main", Replay: true,
			Checks: []domain.Check{
				{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: "test -f alice.txt"},
				{ID: "retry", Kind: domain.CheckProbe, Required: true, Spec: "true"},
			},
			PreviousPasses: map[domain.ID]map[domain.ID]domain.ReplayBasis{"check-1": first.ReplayBasis},
		}
		if got := passed(t, execute(t, "same-tree", payload)); got.CheckID != "retry" {
			t.Fatalf("repeated check = %s, want retry", got.CheckID)
		}
		base := commit(t, map[string]string{"later.txt": "later\n"})
		got := execute(t, "moved-tree", payload)
		if got.Outcome != domain.RunSucceeded || len(got.Probes) != 2 || got.Probes[0].CheckID != "check-1" ||
			got.Probes[0].ReplayBasis["repo-1"].Base != base {
			t.Fatalf("after the target moved, receipt = %+v, want both checks on %s", got, base)
		}
	})
	if got := gitIn(t, repo, "rev-parse", "alice"); got != behind {
		t.Fatalf("worker branch changed to %s", got)
	}
	if refs := gitIn(t, repo, "for-each-ref", "refs/teuet-tmp"); refs != "" {
		t.Fatalf("temporary refs are left: %s", refs)
	}
}
