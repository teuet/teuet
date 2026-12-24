package nodeagent

import (
	"encoding/json"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// TestHeldMergeIsCheckedOnTheMergedTree: the checks of a held merge run on the delivery replayed on
// the head of main and name that commit. A delivery that conflicts is checked as it is and names none.
func TestHeldMergeIsCheckedOnTheMergedTree(t *testing.T) {
	repo, _ := initTestRepo(t)
	commit := func(files map[string]string) string {
		t.Helper()
		writeFiles(t, repo, files)
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-q", "-m", "change")
		return gitIn(t, repo, "rev-parse", "HEAD")
	}
	gitIn(t, repo, "checkout", "-q", "-b", "alice", "main")
	behind := commit(map[string]string{"alice.txt": "alice\n"})
	gitIn(t, repo, "checkout", "-q", "-b", "bob", "main")
	conflicting := commit(map[string]string{"landed.txt": "bob\n"})
	gitIn(t, repo, "checkout", "-q", "main")
	head := commit(map[string]string{"landed.txt": "landed\n"})
	gitIn(t, repo, "checkout", "-q", "-b", "carol", "main")
	onTop := commit(map[string]string{"carol.txt": "carol\n"})
	gitIn(t, repo, "checkout", "-q", "main")

	cas := t.TempDir()
	ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo}, CASRoot: cas},
		&fakeKernelClient{}, nil, NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(cas), fixedClock{baseTime}).(*agent)
	verify := func(t *testing.T, run domain.ID, oid, spec string, replay bool) kernel.ProbeEvidence {
		t.Helper()
		hash := storeCommitEnvelope(t, cas, oid)
		brief, err := json.Marshal(verifyBriefPayload{DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: "refs/heads/main",
			Replay: replay, Checks: []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: spec}}})
		if err != nil {
			t.Fatal(err)
		}
		receipt := ag.executeRun(t.Context(), domain.Run{ID: run, Role: domain.RunVerifier, DossierID: ptr(domain.ID("item-1")), IntentRev: 1, LeaseEpoch: 1}, kernel.PullLeaseResult{Brief: string(brief)})
		if receipt.Outcome != domain.RunSucceeded || len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass {
			t.Fatalf("receipt = %+v", receipt)
		}
		return receipt.Probes[0]
	}

	t.Run("behind main", func(t *testing.T) {
		got := verify(t, "run-1", behind, "test -f alice.txt && test \"$(git rev-parse HEAD^)\" = "+head, true).TestedCommit
		if got == "" || got == behind {
			t.Fatalf("tested %q, want the delivery replayed on %s", got, head)
		}
	})
	t.Run("on top of main", func(t *testing.T) {
		if got := verify(t, "run-2", onTop, "test -f carol.txt", true).TestedCommit; got != onTop {
			t.Fatalf("tested %q, want the delivery %s", got, onTop)
		}
	})
	t.Run("in conflict with main", func(t *testing.T) {
		if got := verify(t, "run-3", conflicting, "grep -q bob landed.txt", true).TestedCommit; got != "" {
			t.Fatalf("tested %q, want no commit", got)
		}
	})
	t.Run("not held", func(t *testing.T) {
		if got := verify(t, "run-4", behind, "test ! -f landed.txt", false).TestedCommit; got != "" {
			t.Fatalf("tested %q, want no commit", got)
		}
	})
	if refs := gitIn(t, repo, "for-each-ref", "refs/teuet-tmp"); refs != "" {
		t.Fatalf("temporary refs are left: %s", refs)
	}
}
