package nodeagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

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
	verify := func(t *testing.T, run domain.ID, oid, spec string, replay bool) kernel.RunReceipt {
		t.Helper()
		hash := storeCommitEnvelope(t, cas, oid)
		brief, err := json.Marshal(verifyBriefPayload{DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: "refs/heads/main",
			Replay: replay, Checks: []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: spec}}})
		if err != nil {
			t.Fatal(err)
		}
		return ag.executeRun(t.Context(), domain.Run{ID: run, Role: domain.RunVerifier, DossierID: ptr(domain.ID("item-1")), IntentRev: 1, LeaseEpoch: 1}, kernel.PullLeaseResult{Brief: string(brief)})
	}
	pass := func(t *testing.T, receipt kernel.RunReceipt) kernel.ProbeEvidence {
		t.Helper()
		if receipt.Outcome != domain.RunSucceeded || receipt.ReplayConflict != nil || len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass {
			t.Fatalf("receipt = %+v", receipt)
		}
		return receipt.Probes[0]
	}

	t.Run("behind main", func(t *testing.T) {
		got := pass(t, verify(t, "run-1", behind, "test -f alice.txt && test -f landed.txt && test \"$(git rev-parse HEAD^)\" = "+head, true))
		if got.TestedCommit == "" || got.TestedCommit == behind || !domain.ValidOID(got.TestedTree) {
			t.Fatalf("tested %+v, want the delivery replayed on %s", got, head)
		}
	})
	t.Run("on top of main", func(t *testing.T) {
		const spec = "test -f carol.txt"
		pass(t, verify(t, "ordinary", onTop, spec, false))
		if got := pass(t, verify(t, "run-2", onTop, spec, true)); got.TestedCommit != onTop || got.ReusedFrom != "" {
			t.Fatalf("tested %+v, want a fresh pass on %s", got, onTop)
		}
	})
	t.Run("in conflict with main", func(t *testing.T) {
		marker := filepath.ToSlash(filepath.Join(t.TempDir(), "probe-ran"))
		receipt := verify(t, "run-3", conflicting, "touch '"+marker+"'", true)
		conflict := receipt.ReplayConflict
		if receipt.Outcome != domain.RunSucceeded || len(receipt.Probes) != 0 || conflict == nil ||
			conflict.BaseOID != head || !slices.Equal(conflict.Paths, []string{"landed.txt"}) {
			t.Fatalf("receipt = %+v, conflict = %+v, want replay conflict without probe evidence", receipt, conflict)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("probe should not run after replay conflict, marker stat = %v", err)
		}
	})
	t.Run("not held", func(t *testing.T) {
		if got := pass(t, verify(t, "run-4", behind, "test ! -f landed.txt", false)).TestedCommit; got != "" {
			t.Fatalf("tested %q, want no commit", got)
		}
	})
	if refs := gitIn(t, repo, "for-each-ref", "refs/teuet-tmp"); refs != "" {
		t.Fatalf("temporary refs are left: %s", refs)
	}
}
