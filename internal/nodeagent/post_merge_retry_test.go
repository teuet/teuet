package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// TestPostMergeRetryRunsOnMainHead covers a repeated post-merge check: it runs on the head of
// main, names that commit on its receipt, and is inconclusive when the merged commit is not in
// main. A fail_on_base check runs its plain command there, without a base.
func TestPostMergeRetryRunsOnMainHead(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := merge.RunGit(ctx, repo, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(out)
	}
	commit := func(file, msg string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(msg+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-m", msg)
		return git("rev-parse", "HEAD")
	}
	// The merged commit lacks repaired.txt; a later commit on main adds it.
	merged := commit("merged.txt", "merged")
	head := commit("repaired.txt", "repair")
	git("checkout", "-q", "-b", "side", "HEAD~2")
	aside := commit("aside.txt", "aside")
	git("checkout", "-q", "main")

	checks := []domain.Check{
		{ID: "plain", Kind: domain.CheckProbe, Required: true, Spec: "test -f repaired.txt"},
		{ID: "fob", Kind: domain.CheckProbe, Required: true, Spec: "test -f repaired.txt", FailOnBase: true},
	}
	run := func(t *testing.T, mergedOID string, mainHead bool) kernel.RunReceipt {
		t.Helper()
		brief, err := json.Marshal(verifyBriefPayload{
			DeliverySHA256: domain.Hash(strings.Repeat("d", 64)), RepoID: "repo-1", Checks: checks,
			Published: map[domain.ID]string{"repo-1": mergedOID}, MainHead: mainHead,
		})
		if err != nil {
			t.Fatal(err)
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true,
			Run:    &domain.Run{ID: "run-1", DossierID: ptr(domain.ID("item-1")), Role: domain.RunVerifier, LeaseEpoch: 1},
			Brief:  string(brief),
		}}}
		cas := t.TempDir()
		ag := New(Config{NodeID: "node-1", CASRoot: cas, RepoRoots: map[domain.ID]string{"repo-1": repo}},
			client, nil, nil, nil, nil, plugin.NewCommandVerifier(cas), fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		return client.receipts[0]
	}

	t.Run("passes on main and names its head", func(t *testing.T) {
		got := run(t, merged, true)
		if len(got.Probes) != len(checks) {
			t.Fatalf("probes = %+v", got.Probes)
		}
		for _, p := range got.Probes {
			if p.Result != domain.VerificationPass || p.TestedCommit != head {
				t.Fatalf("probe %s = %s on %q, want pass on %s", p.CheckID, p.Result, p.TestedCommit, head)
			}
		}
	})
	t.Run("a merged commit outside main is inconclusive", func(t *testing.T) {
		for _, p := range run(t, aside, true).Probes {
			if p.Result != domain.VerificationInconclusive || p.TestedCommit != "" {
				t.Fatalf("probe %s = %s on %q, want inconclusive without a commit", p.CheckID, p.Result, p.TestedCommit)
			}
		}
	})
	t.Run("an unknown merged commit is inconclusive", func(t *testing.T) {
		for _, p := range run(t, "", true).Probes {
			if p.Result != domain.VerificationInconclusive {
				t.Fatalf("probe %s = %s, want inconclusive", p.CheckID, p.Result)
			}
		}
	})
}
