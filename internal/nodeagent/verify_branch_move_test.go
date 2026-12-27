package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func TestVerifierKeepsReceiptWhenMainMoves(t *testing.T) {
	repo, base := initTestRepo(t)
	ctx := t.Context()
	testGit(t, repo, "checkout", "-b", "fleet/delivery")
	testGit(t, repo, "commit", "--allow-empty", "-m", "delivery")
	commit := testGit(t, repo, "rev-parse", "HEAD")
	casRoot := t.TempDir()
	delivery, err := plugin.PutCommit(casRoot, commit)
	if err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "checkout", "main")
	brief, err := json.Marshal(verifyBriefPayload{
		RepoID: "repo", DeliverySHA256: delivery.SHA256, CommitSHA256: delivery.SHA256,
		BaseRef: "refs/heads/main",
		Checks:  []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	node := New(Config{CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo}}, nil, nil, NewGitWorktreeManager(t.TempDir()), nil,
		verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
			calls++
			if req.BaseOID != base || req.Commit != commit || testGit(t, req.Worktree, "rev-parse", "HEAD") != commit {
				t.Fatal("check lost the delivery snapshot")
			}
			_, err := merge.RunGit(ctx, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-m", "advance main")
			return plugin.VerifyResult{Result: domain.VerificationPass}, err
		}), fixedClock{baseTime}).(*agent)
	item := domain.ID("item")
	run := domain.Run{ID: "first", Role: domain.RunVerifier, DossierID: &item}
	got := node.verifyDelivery(merge.WithTempDir(ctx, t.TempDir()), run, string(brief), nil, nil)
	if calls != 1 || got.Outcome != domain.RunSucceeded || len(got.Probes) != 1 ||
		got.Probes[0].Result != domain.VerificationPass || got.Probes[0].TestedCommit != commit {
		t.Fatalf("expected one pass on the delivery, got %d calls and %+v", calls, got)
	}
}
