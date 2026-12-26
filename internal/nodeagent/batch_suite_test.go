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

// headRecordingVerifier answers every check with result and records the commit the
// check's worktree was checked out at when it ran.
type headRecordingVerifier struct {
	result domain.VerificationResult
	heads  []string
}

func (v *headRecordingVerifier) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	head, err := merge.RunGit(ctx, req.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return plugin.VerifyResult{}, err
	}
	v.heads = append(v.heads, strings.TrimSpace(head))
	return plugin.VerifyResult{Result: v.result}, nil
}

// TestBatchSuiteVerifierRunChecksOutMainHead is the regression for the batch suite
// never running (SPEC §4.11): sweepBatchSuite enqueues a dossierless
// verifier run whose brief carries only the team's verifier scripts, and the node
// used to end every one as an environment failure "verifier run lacks dossier id".
// The node must run the checks on a scratch checkout of main's head (not the repo's
// current HEAD) and report the probe result, green or red, as a completed verifier.
func TestBatchSuiteVerifierRunChecksOutMainHead(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t)
	other, _ := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "merged.txt"), []byte("merged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "merged"}} {
		if _, err := merge.RunGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	mainOID, err := merge.RunGit(ctx, repo, "rev-parse", "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	// The repository's own checkout sits elsewhere: the suite must still see main.
	if _, err := merge.RunGit(ctx, repo, "checkout", "-q", "-b", "elsewhere", "HEAD~1"); err != nil {
		t.Fatal(err)
	}
	// The exact brief renderLeaseBrief sends for a batch-suite run.
	brief, err := json.Marshal(map[string]any{
		"repo_id": "repo-1", "base_ref": "refs/heads/main",
		"checks": []domain.Check{{ID: "full-suite", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []domain.VerificationResult{domain.VerificationPass, domain.VerificationFail} {
		t.Run(string(want), func(t *testing.T) {
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true,
				Run:    &domain.Run{ID: "run-batch", Role: domain.RunVerifier, LeaseEpoch: 1},
				Brief:  string(brief),
			}}}
			ver := &headRecordingVerifier{result: want}
			ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-0": other, "repo-1": repo}},
				client, nil, nil, nil, ver, fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			if len(client.receipts) != 1 {
				t.Fatalf("receipts = %+v", client.receipts)
			}
			got := client.receipts[0]
			if got.Outcome != domain.RunSucceeded || got.ErrorClass != "" {
				t.Fatalf("batch-suite receipt = %s/%s %q, want a completed verifier", got.Outcome, got.ErrorClass, got.ErrorMessage)
			}
			if len(got.Probes) != 1 || got.Probes[0].CheckID != "full-suite" || got.Probes[0].Result != want || got.Probes[0].TestedCommit != strings.TrimSpace(mainOID) {
				t.Fatalf("probes = %+v, want full-suite=%s", got.Probes, want)
			}
			calls := 1
			if want == domain.VerificationFail {
				calls = 2 // retry the failed head before reporting the missing baseline
			}
			if len(ver.heads) != calls || strings.Join(ver.heads, "") != strings.Repeat(strings.TrimSpace(mainOID), calls) {
				t.Fatalf("suite ran at %v, want main's head %s", ver.heads, strings.TrimSpace(mainOID))
			}
		})
	}

	t.Run("shadow verifier still needs a dossier", func(t *testing.T) {
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true,
			Run:    &domain.Run{ID: "run-shadow", Role: domain.RunVerifier, LeaseEpoch: 1, ShadowProposalID: ptr(domain.ID("sp-1"))},
			Brief:  string(brief),
		}}}
		ver := &headRecordingVerifier{result: domain.VerificationPass}
		ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo}},
			client, nil, nil, nil, ver, fixedClock{time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)})
		if _, err := ag.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 || client.receipts[0].ErrorMessage != "verifier run lacks dossier id" || len(ver.heads) != 0 {
			t.Fatalf("receipts = %+v, verify calls = %d", client.receipts, len(ver.heads))
		}
	})
}
