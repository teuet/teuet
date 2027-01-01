package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func TestWorkerDeliversWorktree(t *testing.T) {
	for _, state := range []string{"hook blocked", "another branch", "renamed branch", "detached HEAD", "open rebase", "rebase conflict", "earlier message", "unchanged redelivery", "missing identity", "title fallback", "draft line fallback", "answer fallback", "changed area fallback"} {
		t.Run(state, func(t *testing.T) {
			repo, casRoot := testRepository(t), t.TempDir()
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			if state != "missing identity" {
				testGit(t, repo, "config", "user.name", "alice")
				testGit(t, repo, "config", "user.email", "alice@example.invalid")
			}
			wm := NewGitWorktreeManager(t.TempDir())
			run := domain.Run{
				ID: "worker", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker,
				Runtime: "fake", PoolID: "pool", LeaseEpoch: 1,
			}
			writeSnapshotFile(t, repo, "removed.txt", "old work\n")
			testGit(t, repo, "add", "removed.txt")
			testGit(t, repo, "commit", "-m", "add baseline file")
			base := testGit(t, repo, "rev-parse", "HEAD")
			var prior domain.Hash
			title, draft, answer, wantMessage := "Save the work", "", "", "Save the work"
			switch state {
			case "rebase conflict", "earlier message":
				title = "What must be true afterwards:"
				wantMessage = "earlier work\n\nKeep the original explanation."
			case "hook blocked":
				wantMessage = "writer subject\n\nwriter body"
			case "title fallback":
				draft = "Summary:\n\nPreserve staged changes."
				answer = "The delivery is ready."
			case "draft line fallback":
				title = ""
				draft = "Summary:\n\nfixup! an earlier commit\nPreserve staged changes.\nA later detail."
				answer = "The delivery is ready."
				wantMessage = "Preserve staged changes."
			case "answer fallback":
				title = "What must be true afterwards:"
				draft = "Summary:"
				answer = "squash! an earlier commit\n\nChanges:\n  Keep the staged changes.  \nA later detail."
				wantMessage = "Keep the staged changes."
			case "changed area fallback":
				title = "squash! an earlier commit"
				draft = "fixup! an earlier commit\n\nSummary:"
				answer = "fixup! an earlier commit\nChanges:"
				wantMessage = `Update ".gitignore".`
			}
			switch state {
			case "another branch", "renamed branch", "detached HEAD", "open rebase", "rebase conflict", "earlier message", "unchanged redelivery":
				run.ResumeRunID, run.ResumeNodeID = "previous", "node"
				wt, err := wm.Prepare(t.Context(), repo, *run.DossierID, run.ResumeRunID, false, "refs/heads/main")
				if err != nil {
					t.Fatal(err)
				}
				switch state {
				case "another branch":
					testGit(t, wt.Path, "checkout", "-b", "other")
				case "renamed branch":
					testGit(t, wt.Path, "branch", "-m", "renamed")
				case "detached HEAD":
					testGit(t, wt.Path, "checkout", "--detach")
				case "unchanged redelivery", "earlier message", "rebase conflict":
					writeSnapshotFile(t, wt.Path, "earlier.txt", "earlier work\n")
					if state == "rebase conflict" {
						writeSnapshotFile(t, wt.Path, "removed.txt", "earlier work\n")
					}
					testGit(t, wt.Path, "add", "--all")
					testGit(t, wt.Path, "commit", "-m", "earlier work", "-m", "Keep the original explanation.")
					if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, wt); err != nil {
						t.Fatal(err)
					}
					art, err := plugin.PutCommit(casRoot, testGit(t, wt.Path, "rev-parse", "HEAD"))
					if err != nil {
						t.Fatal(err)
					}
					prior = art.SHA256
					if state == "rebase conflict" {
						writeSnapshotFile(t, repo, "removed.txt", "new main\n")
						testGit(t, repo, "add", "removed.txt")
						testGit(t, repo, "commit", "-m", "advance main")
						base = testGit(t, repo, "rev-parse", "HEAD")
					}
				case "open rebase":
					writeSnapshotFile(t, wt.Path, "committed.txt", "initial work\n")
					testGit(t, wt.Path, "add", "committed.txt")
					testGit(t, wt.Path, "commit", "-m", "initial work")
					if _, err := merge.RunGit(t.Context(), wt.Path, "rebase", "--exec", "exit 1", base); err == nil {
						t.Fatal("rebase did not stop")
					}
					if _, err := os.Stat(filepath.Join(wt.CommonGitDir, "rebase-merge")); err != nil {
						t.Fatalf("rebase is not in progress: %v", err)
					}
				}
			}

			rt := &fakeRuntime{
				probeResp: plugin.ProbeResponse{OK: true},
				startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					if state == "unchanged redelivery" {
						return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
					}
					if state == "rebase conflict" {
						if _, err := merge.RunGit(ctx, req.CWD, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "rebase", base); err == nil ||
							testGit(t, req.CWD, "rev-parse", "REBASE_HEAD") == "" {
							t.Fatal("expected a conflict during rebase")
						}
					}
					writeSnapshotFile(t, req.CWD, "staged.txt", "staged work\n")
					writeSnapshotFile(t, req.CWD, "staged-only.txt", "staged work\n")
					testGit(t, req.CWD, "add", "staged.txt", "staged-only.txt")
					if state == "hook blocked" {
						hooks := t.TempDir()
						if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
							t.Fatal(err)
						}
						testGit(t, req.CWD, "config", "core.hooksPath", hooks)
						if _, err := merge.RunGit(ctx, req.CWD, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "writer subject", "-m", "writer body"); err == nil {
							t.Fatal("project hook accepted the commit")
						}
					}
					writeSnapshotFile(t, req.CWD, "staged.txt", "final work\n")
					if state == "rebase conflict" {
						writeSnapshotFile(t, req.CWD, "removed.txt", "resolved\n")
						testGit(t, req.CWD, "add", "removed.txt")
					} else if err := os.Remove(filepath.Join(req.CWD, "removed.txt")); err != nil {
						t.Fatal(err)
					}
					writeSnapshotFile(t, req.CWD, "new.txt", "new work\n")
					writeSnapshotFile(t, req.CWD, ".gitignore", "ignored.txt\n")
					writeSnapshotFile(t, req.CWD, "ignored.txt", "ignored work\n")
					if draft != "" {
						gitDir := testGit(t, req.CWD, "rev-parse", "--path-format=absolute", "--git-common-dir")
						writeSnapshotFile(t, gitDir, "COMMIT_EDITMSG", draft+"\n")
					}
					if answer != "" {
						if err := emit(plugin.Event{Output: answer}); err != nil {
							return err
						}
					}
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				},
			}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
			}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Title: title, PathClaims: []domain.PathClaim{{RepoID: "repo"}},
				BaseRefs:       map[domain.ID]string{"repo": "refs/heads/main"},
				ReviewArtifact: prior,
			}}}
			ag := New(Config{
				NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}},
			}, client, host, wm, nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
				t.Fatalf("RunOnce = (%v, %v), receipts = %+v", worked, err, client.receipts)
			}
			receipt := client.receipts[0]
			ref := "refs/heads/" + domain.FleetBranch(*run.DossierID, run.ID)
			if state == "missing identity" {
				want := "no configured Git identity"
				if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorFailure) ||
					receipt.DeliverySHA256 != nil || !strings.Contains(receipt.ErrorMessage, want) {
					t.Errorf("receipt = %+v, want failure reporting %q without delivery", receipt, want)
				}
				if files, err := os.ReadFile(filepath.Join(receipt.WorktreePath, "staged.txt")); err != nil || string(files) != "final work\n" {
					t.Errorf("retained files = %q, %v", files, err)
				}
				if got := testGit(t, receipt.WorktreePath, "rev-parse", "HEAD"); got != base {
					t.Errorf("worker HEAD = %s, want %s", got, base)
				}
				if _, err := merge.RunGit(t.Context(), repo, "rev-parse", "--verify", ref); err == nil {
					t.Error("published a worker branch after a metadata failure")
				}
				return
			}
			if state == "unchanged redelivery" {
				if receipt.Outcome != domain.RunFailed || receipt.DeliverySHA256 != nil || receipt.UnchangedDelivery != prior {
					t.Fatalf("wanted an unchanged answer about the earlier delivery, got %+v", receipt)
				}
				return
			}
			if receipt.Outcome != domain.RunSucceeded || receipt.DeliverySHA256 == nil {
				t.Fatalf("worktree was not delivered: %s %s", receipt.ErrorClass, receipt.ErrorMessage)
			}
			oid, err := plugin.ReadCommit(casRoot, *receipt.DeliverySHA256)
			if err != nil || oid != testGit(t, repo, "rev-parse", ref) {
				t.Fatalf("delivery = %s, %v, want published ref %s", oid, err, ref)
			}
			if got := testGit(t, repo, "rev-parse", "refs/heads/main"); got != base {
				t.Fatalf("main moved to %s", got)
			}

			for p, want := range map[string]string{"staged.txt": "final work", "staged-only.txt": "staged work", "new.txt": "new work"} {
				if got := testGit(t, repo, "show", ref+":"+p); got != want {
					t.Errorf("%s = %q, want %q", p, got, want)
				}
			}
			if got := testGit(t, repo, "ls-tree", "--name-only", ref); strings.Contains(got, "ignored.txt") ||
				(state != "rebase conflict" && strings.Contains(got, "removed.txt")) {
				t.Errorf("delivery included an ignored or deleted file: %q", got)
			}
			if got := testGit(t, repo, "show", "-s", "--format=%an <%ae>%n%cn <%ce>", ref); got != "alice <alice@example.invalid>\nalice <alice@example.invalid>" {
				t.Errorf("commit identity = %q", got)
			}
			if got := testGit(t, repo, "show", "-s", "--format=%B", ref); got != wantMessage {
				t.Errorf("commit message = %q, want %q", got, wantMessage)
			}
			if state == "open rebase" && testGit(t, repo, "show", ref+":committed.txt") != "initial work" {
				t.Fatal("delivery lost the work already committed in the rebase")
			}
			if state == "rebase conflict" && (testGit(t, repo, "rev-parse", ref+"^") != base ||
				testGit(t, repo, "show", ref+":removed.txt") != "resolved") {
				t.Error("delivery lost the rebase parent or the conflict resolution")
			}
		})
	}
}

func writeSnapshotFile(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
