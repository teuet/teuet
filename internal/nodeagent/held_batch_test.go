package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

type heldTestVerifier struct{ calls int }

func (v *heldTestVerifier) Verify(_ context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	v.calls++
	if _, err := os.Stat(filepath.Join(req.Worktree, "broken")); err == nil {
		return plugin.VerifyResult{Result: domain.VerificationFail}, nil
	} else if !os.IsNotExist(err) {
		return plugin.VerifyResult{}, err
	}
	return plugin.VerifyResult{Result: domain.VerificationPass}, nil
}

type heldTestClient struct {
	fakeKernelClient
	beforePublish func()
}

func (c *heldTestClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	if c.beforePublish != nil && req.Publish != nil {
		c.beforePublish()
	}
	return c.fakeKernelClient.CheckSideEffect(ctx, req)
}

func TestHeldBatchCandidate(t *testing.T) {
	for _, scenario := range []struct {
		name                        string
		bad, conflict, moved, dirty bool
	}{
		{name: "ten deliveries one check"},
		{name: "one broken delivery", bad: true},
		{name: "one conflicting delivery", conflict: true},
		{name: "protected branch advanced", moved: true},
		{name: "protected branch advanced during failure search", bad: true, moved: true},
		{name: "uncommitted change in the checkout", dirty: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			repo := newCombinedModule(t)
			casRoot := t.TempDir()
			const target = "refs/heads/main"
			batch := merge.Batch{RepoID: "repo-1", TargetRef: target}
			var want []domain.ID
			ops := map[domain.ID]domain.Hash{}
			for i := range 10 {
				id := domain.ID(fmt.Sprintf("item-%d", i))
				path, body := fmt.Sprintf("file-%d", i), string(id)
				if scenario.bad && i == 4 {
					path = "broken"
				}
				if scenario.conflict && (i == 0 || i == 4) {
					path = "overlap"
				}
				oid := repo.branch(t, string(id), "add "+string(id), map[string]string{path: body})
				batch.Candidates = append(batch.Candidates, merge.Candidate{DossierID: id, IntentRev: 1, TargetRef: target,
					LeaseRunID: id + "-run", DeliverySHA256: storeCommitEnvelope(t, casRoot, oid), Branch: "fleet/" + string(id), PreserveDirtyCheckout: scenario.dirty,
					Checks: []domain.Check{{ID: id + "-full", Kind: domain.CheckProbe, Required: true, Spec: "full suite"}}})
				ops[id] = domain.SideEffectOpID(id, 1, domain.ActionMerge, target)
				if i != 4 || (!scenario.bad && !scenario.conflict) {
					want = append(want, id)
				}
			}
			var movedOID string
			client := &heldTestClient{fakeKernelClient: fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}}
			if scenario.moved {
				client.beforePublish = func() {
					movedOID = repo.commit(t, "move branch", map[string]string{"advance": "new tip"})
				}
			}
			verifier := &heldTestVerifier{}
			a := New(Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo.repo}},
				client, nil, NewGitWorktreeManager(t.TempDir()), merge.NewRunner(NewLocalGit(client), NewFence(client)), verifier, fixedClock{baseTime}).(*agent)
			lead := batch.Candidates[0]
			run := domain.Run{ID: lead.LeaseRunID, DossierID: &lead.DossierID, IntentRev: lead.IntentRev, Role: domain.RunMerge, LeaseEpoch: 1}
			raw, err := json.Marshal(batch)
			if err != nil {
				t.Fatal(err)
			}
			base := testGit(t, repo.repo, "rev-parse", target)
			edited, uncommitted := filepath.Join(repo.repo, "go.mod"), "module example.invalid/uncommitted\n"
			if scenario.dirty {
				if err := os.WriteFile(edited, []byte(uncommitted), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			receipt := a.executeRun(ctx, run, kernel.PullLeaseResult{Brief: string(raw), LeaseNonce: "nonce"})
			if receipt.Outcome != domain.RunSucceeded || len(client.checkRequests) != 1 {
				t.Fatalf("receipt %+v, grants %d", receipt, len(client.checkRequests))
			}
			if receipt.BatchChecked == scenario.moved {
				t.Fatalf("batch verified on current target = %v, target advanced = %v", receipt.BatchChecked, scenario.moved)
			}
			if scenario.dirty {
				if got, err := os.ReadFile(edited); err != nil || string(got) != uncommitted {
					t.Fatalf("uncommitted change = %q, %v", got, err)
				}
			}
			result := client.checkRequests[0].Publish.Batch
			if !slices.Equal(result.Accepted, want) {
				t.Fatalf("accepted %v, want %v", result.Accepted, want)
			}
			if scenario.bad && (!slices.Equal(result.Failed, []domain.ID{"item-4"}) || verifier.calls < 2 || verifier.calls >= 10) {
				t.Fatalf("failure search = %v in %d attempts", result.Failed, verifier.calls)
			}
			if scenario.conflict && !slices.Equal(result.Conflicts, []domain.ID{"item-4"}) {
				t.Fatalf("conflicts = %v", result.Conflicts)
			}
			if !scenario.bad && verifier.calls != 1 {
				t.Fatalf("checks = %d, want one", verifier.calls)
			}
			if scenario.moved {
				if testGit(t, repo.repo, "rev-parse", target) != movedOID {
					t.Fatal("stale batch moved the branch")
				}
			} else {
				if tree := testGit(t, repo.repo, "rev-parse", target+"^{tree}"); tree != result.Tree {
					t.Fatalf("published tree %q differs from checked tree %q", tree, result.Tree)
				}
				subjects := testGit(t, repo.repo, "log", "--reverse", "--format=%s", base+".."+target)
				var wantSubjects []string
				for _, id := range want {
					wantSubjects = append(wantSubjects, "add "+string(id))
				}
				if subjects != strings.Join(wantSubjects, "\n") {
					t.Fatalf("published order = %q, want %v", subjects, wantSubjects)
				}
			}
			for id, op := range ops {
				oid, err := merge.ReadOperation(ctx, repo.repo, op)
				if err != nil || (oid != "") != (!scenario.moved && slices.Contains(want, id)) {
					t.Fatalf("operation %s = %q, %v", id, oid, err)
				}
			}
		})
	}
}
