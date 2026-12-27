package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

type heldTestVerifier struct {
	calls   []plugin.VerifyRequest
	onCheck func(plugin.VerifyRequest)
}

func (v *heldTestVerifier) Verify(_ context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	v.calls = append(v.calls, req)
	if v.onCheck != nil {
		v.onCheck(req)
	}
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
	if c.beforePublish != nil && req.Publish != nil && req.Publish.Batch.MovedTo == "" {
		c.beforePublish()
	}
	return c.fakeKernelClient.CheckSideEffect(ctx, req)
}

func TestHeldBatchCandidate(t *testing.T) {
	module := newCombinedModule(t)
	for _, scenario := range []struct {
		name                                            string
		bad, conflict, moved, dirty, advanceDuringCheck bool
		missingCommit                                   bool
	}{
		{name: "ten deliveries one check"},
		{name: "one broken delivery", bad: true},
		{name: "one conflicting delivery", conflict: true},
		{name: "commit unavailable in checkout", missingCommit: true},
		{name: "protected branch advanced", moved: true},
		{name: "protected branch advanced during failure search", bad: true, moved: true},
		{name: "uncommitted change in the checkout", dirty: true},
		{name: "target moves during first check", advanceDuringCheck: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			repo := copyHeldTestModule(t, module)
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
				if scenario.missingCommit && i == 4 {
					oid = strings.Repeat("a", len(oid))
				}
				batch.Candidates = append(batch.Candidates, merge.Candidate{DossierID: id, IntentRev: 1, TargetRef: target,
					LeaseRunID: id + "-run", DeliverySHA256: storeCommitEnvelope(t, casRoot, oid), Branch: "fleet/" + string(id), PreserveDirtyCheckout: scenario.dirty,
					Checks: []domain.Check{{ID: id + "-full", Kind: domain.CheckProbe, Required: true, Spec: "full suite"}}})
				ops[id] = domain.SideEffectOpID(id, 1, domain.ActionMerge, target)
				if i != 4 || (!scenario.bad && !scenario.conflict) {
					want = append(want, id)
				}
			}
			if scenario.bad || scenario.advanceDuringCheck {
				batch.Candidates[0].Checks = append(batch.Candidates[0].Checks, domain.Check{
					ID: "second", Kind: domain.CheckProbe, Required: true, Spec: "second suite",
				})
			}
			var movedOID string
			client := &heldTestClient{fakeKernelClient: fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}}
			if scenario.moved {
				client.beforePublish = func() {
					movedOID = repo.commit(t, "move branch", map[string]string{"advance": "new tip"})
				}
			}
			verifier := &heldTestVerifier{}
			if scenario.advanceDuringCheck {
				verifier.onCheck = func(plugin.VerifyRequest) {
					movedOID = repo.commit(t, "move branch", map[string]string{"advance": "new tip"})
					verifier.onCheck = nil
				}
			}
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
			grants := 1
			if scenario.moved {
				grants = 2
			}
			if receipt.Outcome != domain.RunSucceeded || len(client.checkRequests) != grants {
				t.Fatalf("receipt %+v, reports %d", receipt, len(client.checkRequests))
			}
			if scenario.moved || scenario.advanceDuringCheck {
				stopped := client.checkRequests[grants-1].Publish.Batch
				if receipt.BatchChecked || stopped.MovedTo != movedOID || len(stopped.Accepted) != 0 {
					t.Fatalf("advanced target did not stop the batch: %+v, %+v", receipt, stopped)
				}
			}
			if scenario.advanceDuringCheck {
				if len(verifier.calls) != 1 || testGit(t, repo.repo, "rev-parse", target) != movedOID {
					t.Fatalf("stale round ran %d checks or changed the target", len(verifier.calls))
				}
				receipt = a.executeRun(ctx, run, kernel.PullLeaseResult{Brief: string(raw), LeaseNonce: "nonce"})
				if !receipt.BatchChecked || len(verifier.calls) != 3 || verifier.calls[1].BaseOID != movedOID {
					t.Fatalf("next round did not check both commands on %s: %+v, %+v", movedOID, receipt, verifier.calls)
				}
				return
			}
			if scenario.missingCommit {
				result := client.checkRequests[0].Publish.Batch
				if !result.Unavailable || receipt.BatchChecked || len(verifier.calls) != 0 || testGit(t, repo.repo, "rev-parse", target) != base {
					t.Fatalf("unavailable commit did not yield the round: %+v, %+v", receipt, result)
				}
				return
			}
			if !scenario.moved && !receipt.BatchChecked {
				t.Fatalf("batch was not verified: %+v", receipt)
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
			if scenario.bad {
				if !slices.Equal(result.Failed, []domain.ID{"item-4"}) || len(result.Attempts) < 2 {
					t.Fatalf("failure search = %v in %d attempts", result.Failed, len(result.Attempts))
				}
				initial, half := result.Attempts[0], result.Attempts[1]
				if slices.ContainsFunc(verifier.calls, func(req plugin.VerifyRequest) bool {
					return req.Commit == initial.Commit && req.Check.ID == "second"
				}) || !slices.Equal(half.Members, initial.Members[:len(initial.Members)/2]) {
					t.Fatalf("first failure did not stop and halve the round: %+v, %+v", initial, half)
				}
			}
			if scenario.conflict && !slices.Equal(result.Conflicts, []domain.ID{"item-4"}) {
				t.Fatalf("conflicts = %v", result.Conflicts)
			}
			if !scenario.bad && len(verifier.calls) != 1 {
				t.Fatalf("checks = %d, want one", len(verifier.calls))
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

func TestHeldBatchReusesScopedChecksAfterTargetMoves(t *testing.T) {
	module := newCombinedModule(t)
	for _, scenario := range []struct {
		name   string
		during string
		after  string
		opaque bool
		stops  bool
	}{
		{name: "documentation during checks", during: "README.md"},
		{name: "same package", during: "b/b.go", stops: true},
		{name: "two unrelated moves", during: "c/c.go", after: "README.md"},
		{name: "reverse dependency", during: "a/a.go", stops: true},
		{name: "related move after an unrelated one", during: "README.md", after: "a/a.go", stops: true},
		{name: "replay conflict", during: "notes.md", stops: true},
		{name: "unknown command", during: "README.md", opaque: true, stops: true},
		{name: "unscoped Go input", during: "go.sum", stops: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			repo := copyHeldTestModule(t, module)
			casRoot := t.TempDir()
			const target = "refs/heads/main"
			base := testGit(t, repo.repo, "rev-parse", target)
			batch := merge.Batch{RepoID: "repo-1", TargetRef: target}
			var members []domain.ID
			for i, files := range []map[string]string{
				{"b/extra.go": "package b\n"}, {"notes.md": "member notes\n"},
				{"first.md": "first\n"}, {"second.md": "second\n"},
			} {
				id := domain.ID(fmt.Sprintf("item-%d", i))
				oid := repo.branch(t, string(id), "add "+string(id), files)
				check := domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: domain.ScopedCheckSpec, Required: true}
				if scenario.opaque {
					check = domain.Check{ID: "reads-docs", Kind: domain.CheckProbe, Spec: "test -f README.md", Required: true}
				}
				batch.Candidates = append(batch.Candidates, merge.Candidate{DossierID: id, IntentRev: 1, TargetRef: target,
					LeaseRunID: id + "-run", DeliverySHA256: storeCommitEnvelope(t, casRoot, oid), Branch: "fleet/" + string(id),
					Checks: []domain.Check{check}})
				members = append(members, id)
			}
			var intervening []string
			move := func(path string) {
				body, err := os.ReadFile(filepath.Join(repo.repo, path))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				intervening = append(intervening, repo.commit(t, "advance "+path, map[string]string{path: string(body) + "\n"}))
			}
			verifier := &heldTestVerifier{onCheck: func(req plugin.VerifyRequest) {
				if len(intervening) == 0 {
					move(scenario.during)
				}
			}}
			client := &heldTestClient{fakeKernelClient: fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}}
			if scenario.after != "" {
				client.beforePublish = func() {
					move(scenario.after)
					client.beforePublish = nil
				}
			}
			a := New(Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo.repo}},
				client, nil, NewGitWorktreeManager(t.TempDir()), merge.NewRunner(NewLocalGit(client), NewFence(client)), verifier, fixedClock{baseTime}).(*agent)
			lead := batch.Candidates[0]
			run := domain.Run{ID: lead.LeaseRunID, DossierID: &lead.DossierID, IntentRev: lead.IntentRev, Role: domain.RunMerge, LeaseEpoch: 1}
			raw, err := json.Marshal(batch)
			if err != nil {
				t.Fatal(err)
			}
			receipt := a.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(raw), LeaseNonce: "nonce"})
			if receipt.Outcome != domain.RunSucceeded || len(client.checkRequests) == 0 {
				t.Fatalf("receipt %+v, reports %d", receipt, len(client.checkRequests))
			}
			result := client.checkRequests[len(client.checkRequests)-1].Publish.Batch
			tip := testGit(t, repo.repo, "rev-parse", target)
			moved := intervening[len(intervening)-1]
			if !scenario.opaque && len(verifier.calls) != 1 {
				t.Fatalf("checks ran %d times, want one", len(verifier.calls))
			}
			if scenario.after != "" && len(intervening) != 2 {
				t.Fatalf("the first move stopped the batch: %+v", result)
			}
			if scenario.stops {
				if receipt.BatchChecked || result.MovedTo != moved || len(result.Accepted) != 0 || tip != moved {
					t.Fatalf("move did not stop the batch: %+v, %+v, tip %s", receipt, result, tip)
				}
				return
			}
			landedTree := testGit(t, repo.repo, "rev-parse", target+"^{tree}")
			if !receipt.BatchChecked || result.BaseOID != base || !slices.Equal(result.Accepted, members) ||
				result.Replay == nil || result.Replay.Tree != landedTree || result.Tree == landedTree ||
				result.Replay.Commit != tip || result.Replay.BaseOID != moved || result.Replay.Reason == "" ||
				!slices.Equal(result.Replay.Commits, intervening) {
				t.Fatalf("batch did not land with the checked evidence: %+v, %+v, replay %+v", receipt, result, result.Replay)
			}
			if got := testGit(t, repo.repo, "rev-list", "--count", moved+".."+target); got != "4" {
				t.Fatalf("published %s members, want 4", got)
			}
		})
	}
}

func copyHeldTestModule(t *testing.T, module combinedModule) combinedModule {
	t.Helper()
	// Each scenario mutates its own Git state. The stub verifier never runs
	// the fixture tests that write to the module's marker.
	source := filepath.ToSlash(module.repo)
	if !strings.HasPrefix(source, "/") {
		source = "/" + source
	}
	module.repo = t.TempDir()
	testGit(t, filepath.Dir(module.repo), "clone", "--quiet", "file://"+source, module.repo)
	testGit(t, module.repo, "remote", "remove", "origin")
	return module
}

func TestCopyHeldTestModuleIgnoresConcurrentLockFile(t *testing.T) {
	module := newCombinedModule(t)
	lockPath := filepath.Join(module.repo, ".git", "objects", "maintenance.lock")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		signaled := false
		for ctx.Err() == nil {
			if err := os.WriteFile(lockPath, nil, 0o600); err == nil {
				_ = os.Remove(lockPath)
			}
			if !signaled {
				close(ready)
				signaled = true
			}
		}
	}()
	<-ready
	defer func() {
		cancel()
		wg.Wait()
	}()

	for range 10 {
		copied := copyHeldTestModule(t, module)
		if got := testGit(t, copied.repo, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
			t.Fatalf("copied branch = %q, want main", got)
		}
	}
}

func TestHeldBatchUsesVerifierCapacity(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			run := domain.Run{ID: "lead", Role: domain.RunMerge}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Brief: `{"Candidates":[{"LeaseRunID":"lead"}]}`,
			}}}
			a := New(Config{VerifierConcurrency: limit, Machine: func() Machine { return Machine{Cores: 8} }},
				client, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
			_, _, done, err := a.claimRun(ctx, ctx, "", nil)
			if err != nil || done == nil {
				t.Fatalf("claim batch: %v", err)
			}
			firstDone, secondStarted := make(chan struct{}), make(chan struct{})
			groups := [][]domain.Check{{{ID: "first"}}, {{ID: "second"}}}
			rows, passed, err := a.runHeldChecks(ctx, groups, func(ctx context.Context, check domain.Check, _ map[string]string) (plugin.VerifyResult, error) {
				if check.ID == "first" {
					defer close(firstDone)
					if limit == 2 {
						select {
						case <-secondStarted:
							return plugin.VerifyResult{Result: domain.VerificationPass}, nil
						case <-ctx.Done():
							return plugin.VerifyResult{}, ctx.Err()
						}
					}
				} else if limit == 1 {
					select {
					case <-firstDone:
					default:
						return plugin.VerifyResult{}, fmt.Errorf("second check started before the first finished")
					}
				} else {
					defer close(secondStarted)
				}
				_, room := a.capacity()
				if room.Verifiers != 0 {
					return plugin.VerifyResult{}, fmt.Errorf("advertised %d free places while capacity was in use", room.Verifiers)
				}
				return plugin.VerifyResult{Result: domain.VerificationPass}, nil
			}, func() error { return nil }, nil, nil)
			done()
			if err != nil || !passed || len(rows) != 2 {
				t.Fatalf("limit %d: rows %+v, passed %t, error %v", limit, rows, passed, err)
			}
			if _, room := a.capacity(); room.Verifiers != limit {
				t.Fatalf("places after batch = %d, want %d", room.Verifiers, limit)
			}
		})
	}
}

func TestHeldBatchScopedBrokenMain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change string
		want   []domain.ID
	}{
		{"unchanged failure", "package c\nfunc One() int { return 1 }\nfunc Two() int { return 2 }\n", []domain.ID{"good", "other"}},
		{"new regression", "package c\nfunc One() int { return 2 }\n", []domain.ID{"good"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newCombinedModule(t)
			repo.commit(t, "break main", map[string]string{"b/b.go": "package b\nfunc Double() int { return missing }\n"})
			root := t.TempDir()
			const target = "refs/heads/main"
			batch := merge.Batch{RepoID: "repo-1", TargetRef: target}
			for _, item := range []struct {
				id         domain.ID
				file, body string
			}{
				{"good", "b/extra.go", "package b\n"},
				{"other", "c/c.go", tc.change},
			} {
				files := map[string]string{item.file: item.body}
				oid := repo.branch(t, string(item.id), "add "+string(item.id), files)
				batch.Candidates = append(batch.Candidates, merge.Candidate{DossierID: item.id, IntentRev: 1, TargetRef: target,
					LeaseRunID: item.id + "-run", DeliverySHA256: storeCommitEnvelope(t, root, oid), Branch: "fleet/" + string(item.id)})
			}
			client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
			a := New(Config{NodeID: "node-1", CASRoot: root, RepoRoots: map[domain.ID]string{"repo-1": repo.repo}},
				client, nil, NewGitWorktreeManager(t.TempDir()), merge.NewRunner(NewLocalGit(client), NewFence(client)),
				plugin.NewCommandVerifier(root), fixedClock{baseTime}).(*agent)
			lead := batch.Candidates[0]
			run := domain.Run{ID: lead.LeaseRunID, DossierID: &lead.DossierID, IntentRev: 1, Role: domain.RunMerge, LeaseEpoch: 1}
			brief, err := json.Marshal(batch)
			if err != nil {
				t.Fatal(err)
			}
			receipt := a.executeRun(t.Context(), run, kernel.PullLeaseResult{Brief: string(brief), LeaseNonce: "nonce"})
			if !receipt.BatchChecked || len(client.checkRequests) != 1 {
				t.Fatalf("batch receipt = %+v, publication checks = %d", receipt, len(client.checkRequests))
			}
			result := client.checkRequests[0].Publish.Batch
			if !slices.Equal(result.Accepted, tc.want) {
				t.Fatalf("accepted = %v, failed = %v, want accepted = %v", result.Accepted, result.Failed, tc.want)
			}
			row := result.Attempts[0].Checks[0]
			if !slices.Equal(row.BrokenOnBase, []string{"example.invalid/m/b"}) {
				t.Fatalf("broken base packages = %v, want [example.invalid/m/b]", row.BrokenOnBase)
			}
			if len(tc.want) == 1 && !slices.Equal(result.Failed, []domain.ID{"other"}) {
				t.Fatalf("isolated failures = %v, want [other]", result.Failed)
			}
			if tip := testGit(t, repo.repo, "rev-parse", target); tip != result.Commit {
				t.Fatalf("landed %s, want %s", tip, result.Commit)
			}
		})
	}
}
