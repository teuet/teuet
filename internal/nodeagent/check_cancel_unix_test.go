//go:build unix

package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func TestCancelledVerifierReleasesSlot(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	terminated := filepath.Join(dir, "term")
	alice, bob := verifierRunPull(t, "alice"), verifierRunPull(t, "bob")
	// The child ignores TERM and keeps the command's output pipes open even after
	// the parent exits. Returning from Verify requires that the child stop too.
	spec := fmt.Sprintf(`term=%q; trap 'echo term > "$term"; exit' TERM; sh -c 'trap "" TERM; echo ready > "$1"; while :; do sleep 1; done' sh %q & wait`, terminated, ready)
	brief, err := json.Marshal(verifyBriefPayload{
		RepoID: "repo", Checks: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: spec, Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	alice.Brief = string(brief)
	client := &checkReceiptClient{
		fakeKernelClient: &fakeKernelClient{pulls: []kernel.PullLeaseResult{alice, bob}},
		done:             make(chan domain.ID, 2),
	}
	root := testRepository(t)
	worktrees := t.TempDir()
	ag := New(Config{NodeID: "node", NodeConfig: NodeConfig{Concurrency: 1, VerifierConcurrency: 1, RepoRoots: map[domain.ID]string{"repo": root}}},
		client, nil, NewGitWorktreeManager(worktrees), nil, plugin.NewCommandVerifier(t.TempDir()), fixedClock{baseTime}).(*agent)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		var runs sync.WaitGroup
		ag.pollLeases(ctx, ctx, &runs)
		runs.Wait()
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	waitUntil(t, "verifier child to install its signal handler", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	client.mu.Lock()
	client.liveResult.EndedRunIDs = []domain.ID{"alice"}
	client.mu.Unlock()
	if err := ag.deliverLiveMessages(ctx); err != nil {
		t.Fatal(err)
	}
	if got := waitChan(t, client.done, "second verifier receipt"); got != "bob" {
		t.Fatalf("receipt for %s, want bob", got)
	}
	if _, err := os.Stat(terminated); err != nil {
		t.Fatalf("command did not handle TERM: %v", err)
	}
	path := worktreeDir(worktrees, root, *alice.Run.DossierID, alice.Run.ID)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cancelled workspace still present: %v", err)
	}
}

type checkReceiptClient struct {
	*fakeKernelClient
	done chan domain.ID
}

func (c *checkReceiptClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	run, err := c.fakeKernelClient.RecordReceipt(ctx, req)
	if req.Outcome == domain.RunCancelled {
		return run, err // what a run ended by L0 used
	}
	c.done <- req.RunID
	return run, err
}

func TestCancelledMergePublication(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "before"
		if during {
			name = "during"
		}
		t.Run(name, func(t *testing.T) {
			root := testRepository(t)
			base := testGit(t, root, "rev-parse", "HEAD")
			tip := deliver(t, root, "fleet/delivery", "main", "delivery.txt", "alice", "Alice <alice@example.invalid>")
			testGit(t, root, "checkout", "main")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &cancelPublishClient{
				fakeKernelClient: &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}},
				beforeApply:      cancel,
			}
			if during {
				client.beforeApply = nil
				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				bin := t.TempDir()
				ready, resume := filepath.Join(bin, "ready"), filepath.Join(bin, "resume")
				for _, path := range []string{ready, resume} {
					if err := syscall.Mkfifo(path, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("TEUET_TEST_GIT", git)
				t.Setenv("TEUET_TEST_READY", ready)
				t.Setenv("TEUET_TEST_RESUME", resume)
				script := `#!/bin/sh
case "$*" in
    *"update-ref --no-deref --stdin"*)
        echo ready > "$TEUET_TEST_READY"
        read -r resume < "$TEUET_TEST_RESUME"
        ;;
esac
exec "$TEUET_TEST_GIT" "$@"
`
				if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				go func() {
					if _, err := os.ReadFile(ready); err != nil {
						t.Error(err)
					}
					cancel()
					if err := os.WriteFile(resume, []byte("resume\n"), 0o600); err != nil {
						t.Error(err)
					}
				}()
			}
			runner := merge.NewRunner(NewLocalGit(client), NewFence(client))
			res, err := runner.Execute(ctx, root, "merge", 1, "", raceCandidate(tip))
			want := base
			if during {
				want = tip
				if err != nil || res.State != domain.SideEffectCommitted {
					t.Fatalf("publication result = %+v, %v", res, err)
				}
			} else if err == nil {
				t.Fatal("cancelled merge succeeded before publication")
			}
			if got := testGit(t, root, "rev-parse", "main"); got != want {
				t.Fatalf("main = %s, want %s", got, want)
			}
			if got := testGit(t, root, "for-each-ref", "refs/teuet-tmp"); got != "" {
				t.Fatalf("temporary refs remain: %s", got)
			}
		})
	}
}

type cancelPublishClient struct {
	*fakeKernelClient
	beforeApply func()
}

func (c *cancelPublishClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	if req.Publish != nil && c.beforeApply != nil {
		c.beforeApply()
	}
	return c.fakeKernelClient.CheckSideEffect(ctx, req)
}

func (c *cancelPublishClient) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	if err := ctx.Err(); err != nil {
		return domain.SideEffect{}, err
	}
	return c.fakeKernelClient.RecordSideEffect(ctx, req)
}
