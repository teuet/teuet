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

func TestPostMergeRetryRunsOnTargetHead(t *testing.T) {
	ctx := context.Background()
	repo, base := initTestRepo(t)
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
	// The merged commit lacks repaired.txt, and the first update does not fix it.
	merged := commit("merged.txt", "merged")
	broken := commit("later.txt", "later")
	repaired := commit("repaired.txt", "repair")
	git("checkout", "-q", "-b", "side", base)
	rewritten := commit("repaired.txt", "unrelated repair")
	git("checkout", "-q", "main")
	const branch = "refs/heads/target"
	cas := t.TempDir()

	checks := []domain.Check{
		{ID: "plain", Kind: domain.CheckProbe, Required: true, Spec: "test -f repaired.txt"},
		{ID: "fob", Kind: domain.CheckProbe, Required: true, Spec: "test -f repaired.txt", FailOnBase: true},
	}
	run := func(t *testing.T, mergedOID string, sharedTargets map[domain.ID]string) kernel.RunReceipt {
		t.Helper()
		brief, err := json.Marshal(verifyBriefPayload{
			DeliverySHA256: domain.Hash(strings.Repeat("d", 64)), RepoID: "repo-1", Checks: checks,
			Published: map[domain.ID]string{"repo-1": mergedOID}, MainHead: true, BaseRef: branch,
		})
		if err != nil {
			t.Fatal(err)
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased:        true,
			Run:           &domain.Run{ID: "run-1", DossierID: ptr(domain.ID("item-1")), Role: domain.RunVerifier, LeaseEpoch: 1},
			Brief:         string(brief),
			SharedTargets: sharedTargets,
		}}}
		ag := New(Config{NodeID: "node-1", CASRoot: cas, RepoRoots: map[domain.ID]string{"repo-1": repo}},
			client, nil, nil, nil, plugin.NewCommandVerifier(cas), fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		return client.receipts[0]
	}

	for _, tc := range []struct {
		name, head, tested string
		merged             string
		result             domain.VerificationResult
		shared             bool
	}{
		{"still broken", broken, broken, merged, domain.VerificationFail, false},
		{"branch repaired", repaired, repaired, merged, domain.VerificationPass, false},
		{"rewritten branch", rewritten, merged, merged, domain.VerificationFail, false},
		{"rewritten shared branch", rewritten, merged, merged, domain.VerificationFail, true},
		{"unknown merge", repaired, "", "", domain.VerificationInconclusive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sharedTargets map[domain.ID]string
			if tc.shared {
				git("update-ref", branch, repaired)
				sharedTargets = map[domain.ID]string{"repo-1": "git=" + repo + "#side"}
			} else {
				git("update-ref", branch, tc.head)
			}
			got := run(t, tc.merged, sharedTargets)
			if len(got.Probes) != len(checks) {
				t.Fatalf("probes = %+v", got.Probes)
			}
			for _, p := range got.Probes {
				if p.Result != tc.result || p.TestedCommit != tc.tested || p.ReusedFrom != "" {
					t.Fatalf("probe %s = %s on %q (reused %q), want %s on %q", p.CheckID, p.Result, p.TestedCommit, p.ReusedFrom, tc.result, tc.tested)
				}
				if tc.tested != "" {
					want := domain.ProbeMerge{Commit: tc.merged, BranchHead: tc.head}
					if p.Merge == nil || *p.Merge != want {
						t.Fatalf("merge evidence = %+v, want %+v", p.Merge, want)
					}
				}
			}
		})
	}
}
