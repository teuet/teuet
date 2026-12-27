//go:build unix

package nodeagent

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func TestStaleVerifierCheckoutWithLiveWriter(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions must prevent removal")
	}
	repo, _ := initTestRepo(t)
	testGit(t, repo, "checkout", "-b", "fleet/delivery")
	testGit(t, repo, "commit", "--allow-empty", "-m", "delivery")
	casRoot := t.TempDir()
	delivery, err := plugin.PutCommit(casRoot, testGit(t, repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "checkout", "main")
	payload := verifyBriefPayload{
		RepoID: "repo", DeliverySHA256: delivery.SHA256, CommitSHA256: delivery.SHA256,
		BaseRef: "refs/heads/main", Replay: true,
		Checks: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
	}
	brief, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	var oldPath string
	var writer *exec.Cmd
	manager := NewGitWorktreeManager(t.TempDir()).(*gitWorktreeManager)
	node := New(Config{CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo}}, nil, nil, manager, nil,
		verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
			if oldPath != "" {
				if req.Worktree == oldPath {
					t.Error("repeat used the stale checkout")
				}
				return plugin.VerifyResult{Result: domain.VerificationPass}, nil
			}
			oldPath = req.Worktree
			if _, err := merge.RunGit(ctx, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-m", "advance main"); err != nil {
				return plugin.VerifyResult{}, err
			}
			// A separate process keeps writing while removal runs. Deny removal of the
			// checkout entry itself so the test does not depend on winning the unlink race.
			parent := filepath.Dir(oldPath)
			t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
			if err := os.Chmod(parent, 0o500); err != nil {
				return plugin.VerifyResult{}, err
			}
			writer = exec.CommandContext(ctx, "sh", "-c", `echo ready > writer; echo ready; while :; do echo writing > writer; done`)
			writer.Dir = oldPath
			ready, err := writer.StdoutPipe()
			if err != nil {
				return plugin.VerifyResult{}, err
			}
			if err := writer.Start(); err != nil {
				return plugin.VerifyResult{}, err
			}
			t.Cleanup(func() {
				if writer.ProcessState == nil {
					_ = writer.Process.Kill()
					_ = writer.Wait()
				}
			})
			_, err = io.ReadFull(ready, make([]byte, len("ready\n")))
			return plugin.VerifyResult{Result: domain.VerificationPass}, err
		}), fixedClock{baseTime}).(*agent)
	item := domain.ID("item")
	run := domain.Run{ID: "first", Role: domain.RunVerifier, DossierID: &item}
	ctx := merge.WithTempDir(t.Context(), t.TempDir())
	got := node.verifyDelivery(ctx, run, string(brief), nil, nil)
	if got.Outcome != domain.RunFailed || got.ErrorMessage != merge.ReasonStaleBase || got.ErrorClass != "" || got.WorktreePath != "" {
		t.Fatalf("expected a stale receipt without a reusable checkout, got %+v", got)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("expected old checkout to remain for later cleanup: %v", err)
	}

	run.ID = "repeat"
	got = node.verifyDelivery(ctx, run, string(brief), nil, nil)
	if got.Outcome != domain.RunSucceeded || len(got.Probes) != 1 || got.Probes[0].Result != domain.VerificationPass {
		t.Fatalf("repeat did not record its pass: %+v", got)
	}
	_ = writer.Process.Kill()
	_ = writer.Wait()
	if err := os.Chmod(filepath.Dir(oldPath), 0o700); err != nil {
		t.Fatal(err)
	}
	manager.reclaim(item, map[domain.ID]bool{"repeat": true})
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("reclaim did not remove the stale checkout: %v", err)
	}
}
