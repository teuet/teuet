package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

// TestMergedCheckFailureGivesNextWriterTargetCommit runs the real sequence:
// work starts at M0, main moves on to M1 with a new test, the merged check fails,
// and the next writer gets M1 in its directory and in its task text across a kept
// directory, a new directory, and a writer on another node, while keeping worker
// commits/uncommitted files and user repo refs untouched.
func TestMergedCheckFailureGivesNextWriterTargetCommit(t *testing.T) {
	setup := func(t *testing.T, sharedBare string, beforeMainMove func()) (
		l0 kernel.Service,
		repo domain.Repository,
		repoDir, casRoot string,
		node1 domain.Principal,
		wm WorktreeManager,
		d domain.Dossier,
		firstWT Worktree,
		w1OID, m0OID, m1OID string,
	) {
		t.Helper()
		ctx := t.Context()
		owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
		db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		casRoot = t.TempDir()
		casStore, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
		if err != nil {
			t.Fatal(err)
		}
		ids := &testIDs{}
		l0 = kernel.New(db, fixedClock{baseTime}, ids, kernel.Config{
			Audit: testutil.QuietAudit{Engine: audit.New(ids)},
			CAS:   casStore,
		}, steer.New(ids), work.New(ids))

		m := newCombinedModule(t)
		repoDir = m.repo
		m0OID = testGit(t, repoDir, "rev-parse", "refs/heads/main")
		if sharedBare != "" {
			testGit(t, repoDir, "push", sharedBare, "refs/heads/main:refs/heads/main")
		}

		obj, err := l0.CreateObjective(ctx, owner, "Deliver feature", 1)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := l0.CreateKeyResult(ctx, owner, obj.ID, "Keep merged code passing")
		if err != nil {
			t.Fatal(err)
		}
		repoRoot, err := observer.NewGit(t.TempDir()).Discover(ctx, repoDir)
		if err != nil {
			t.Fatal(err)
		}
		regReq := work.RegisterRequest{Root: repoRoot, All: true}
		if sharedBare != "" {
			regReq.Targets = []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + sharedBare + "#main"}}
		}
		repo, err = l0.RegisterRepositoryWithOptions(ctx, owner, regReq)
		if err != nil {
			t.Fatal(err)
		}
		node1 = domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
		if _, err := l0.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
			ID: node1.ID, Owner: owner.ID, TokenHash: domain.Hash(strings.Repeat("a", 64)),
			AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"fake"},
			QuotaSharing: domain.QuotaOwnOnly,
		}); err != nil {
			t.Fatal(err)
		}
		remaining, capacity := 8, 8
		caps := []domain.ModelCapability{{Name: "low", Tier: domain.TierLow}, {Name: "mid", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}
		if _, err := l0.ReportProbe(ctx, node1, kernel.ReportProbeRequest{
			PoolID: "pool-1", NodeID: node1.ID, Runtime: "fake", ModelCapabilities: caps,
			AllowedRepos: []domain.ID{repo.ID}, OK: true, RemainingUnits: &remaining, CapacityUnits: &capacity,
		}); err != nil {
			t.Fatal(err)
		}

		d, err = l0.CreateDossier(ctx, owner, domain.DossierDraft{
			KRID: kr.ID, Owner: owner.ID,
			Intent:      domain.IntentDraft{Goal: "Raise limit in a"},
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"a/", "b/"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}

		// 1. Worker starts at M0 and delivers W1.
		wm = NewGitWorktreeManager(t.TempDir())
		wPull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !wPull.Leased || wPull.Run.Role != domain.RunWorker {
			t.Fatalf("pull worker 1 = (%+v, %v)", wPull, err)
		}
		firstWT, err = wm.Prepare(ctx, repoDir, d.ID, wPull.Run.ID, false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, firstWT.Path, map[string]string{
			"a/a.go":      "package a\n\nfunc Limit() int { return 15 }\n",
			"b/b_test.go": strings.Replace(readFile(t, firstWT.Path, "b/b_test.go"), "!= 20", "!= 30", 1),
		})
		testGit(t, firstWT.Path, "add", "a/a.go", "b/b_test.go")
		testGit(t, firstWT.Path, "commit", "-m", "raise limit to 15")
		w1OID = testGit(t, firstWT.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(ctx, repoDir, firstWT); err != nil {
			t.Fatal(err)
		}
		delivered, err := plugin.PutCommit(casRoot, w1OID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: wPull.Run.ID, LeaseEpoch: wPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-1", WorktreePath: firstWT.Path,
			DeliverySHA256: &delivered.SHA256,
			Artifacts:      []domain.Artifact{delivered},
			ChangedPaths:   []string{"a/a.go", "b/b_test.go"},
		}); err != nil {
			t.Fatal(err)
		}

		// Approve review so the merge runs.
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		revPull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !revPull.Leased || revPull.Run.Role != domain.RunReviewer {
			t.Fatalf("pull reviewer = (%+v, %v)", revPull, err)
		}
		revNote, err := casStore.Put(ctx, domain.ArtifactReview, 1, "reviewer", []byte("checked a/a.go and b/b_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: revPull.Run.ID, LeaseEpoch: revPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{revNote},
			Review: &kernel.ReviewDisposition{
				ArtifactSHA256: delivered.SHA256,
				Decision:       domain.DecisionApprove,
				Reason:         "checked a/a.go and b/b_test.go",
			},
		}); err != nil {
			t.Fatal(err)
		}

		if beforeMainMove != nil {
			beforeMainMove()
		}

		// 2. main moves on to M1 by introducing a new test that fails when joined with W1.
		m1OID = m.commit(t, "add new contract test on main", map[string]string{
			"b/new_main_test.go": "package b\n\nimport \"testing\"\n\nfunc TestNewMainContract(t *testing.T) {\n\tif Double() != 20 {\n\t\tt.Fatal(Double())\n\t}\n}\n",
		})
		if sharedBare != "" {
			testGit(t, repoDir, "push", sharedBare, "refs/heads/main:refs/heads/main")
		}

		// 3. Real merge check runs on W1 joined with M1 and fails with CombinedFailure.
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		var mPull kernel.PullLeaseResult
		for range 3 {
			p, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
			if err != nil || !p.Leased {
				t.Fatalf("pull before merge = (%+v, %v)", p, err)
			}
			if p.Run.Role == domain.RunMerge {
				mPull = p
				break
			}
			if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
				RunID: p.Run.ID, LeaseEpoch: p.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			}); err != nil {
				t.Fatal(err)
			}
			if err := l0.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if mPull.Run == nil || mPull.Run.Role != domain.RunMerge {
			t.Fatalf("pull merge = %+v, want RunMerge", mPull)
		}
		kc := &kernelForwardingClient{l0: l0, actor: node1}
		candidate := merge.Candidate{
			DossierID: d.ID, RunID: wPull.Run.ID, IntentRev: 1,
			Branch: firstWT.Branch, CommitOID: w1OID, TargetRef: "refs/heads/main",
		}
		res, err := merge.NewRunner(NewLocalGit(kc), NewFence(kc)).Execute(WithLeaseNonce(ctx, mPull.LeaseNonce), repoDir, mPull.Run.ID, mPull.Run.LeaseEpoch, repo.ID, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if res.State != domain.SideEffectFenceRejected {
			t.Fatalf("merge result = %+v, want SideEffectFenceRejected", res)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: mPull.Run.ID, LeaseEpoch: mPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}); err != nil {
			t.Fatal(err)
		}
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		return l0, repo, repoDir, casRoot, node1, wm, d, firstWT, w1OID, m0OID, m1OID
	}

	t.Run("kept directory", func(t *testing.T) {
		l0, repo, repoDir, casRoot, node1, wm, _, firstWT, w1OID, _, m1OID := setup(t, "", nil)
		// Leave uncommitted work in the kept directory to prove the node preserves it.
		writeFiles(t, firstWT.Path, map[string]string{"draft.txt": "wip\n", "staged.txt": "staged\n"})
		testGit(t, firstWT.Path, "add", "staged.txt")
		userRefsBefore := testGit(t, repoDir, "for-each-ref")

		pull, err := l0.PullLease(t.Context(), node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !pull.Leased || pull.Run.Role != domain.RunWorker {
			t.Fatalf("pull rework worker = (%+v, %v)", pull, err)
		}
		if got := pull.FailedTargetCommits[repo.ID]; got != m1OID {
			t.Fatalf("FailedTargetCommits[%s] = %q, want %s", repo.ID, got, m1OID)
		}

		var gotPrompt, gotCWD string
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gotPrompt, gotCWD = req.Prompt, req.CWD
				// Worker's own commit and uncommitted files are untouched.
				if head := testGit(t, req.CWD, "rev-parse", "HEAD"); head != w1OID {
					t.Errorf("HEAD = %s, want worker commit %s", head, w1OID)
				}
				if got := readFile(t, req.CWD, "draft.txt"); got != "wip\n" {
					t.Errorf("draft.txt = %q, want wip", got)
				}
				if status := testGit(t, req.CWD, "status", "--porcelain"); !strings.Contains(status, "A  staged.txt") {
					t.Errorf("staged.txt lost: %q", status)
				}
				// Target commit is present, refs/heads/main in the worktree moved to M1,
				// and the newly introduced target-side test is readable without network.
				if mainRef := testGit(t, req.CWD, "rev-parse", "refs/heads/main"); mainRef != m1OID {
					t.Errorf("worktree refs/heads/main = %s, want %s", mainRef, m1OID)
				}
				if shown := testGit(t, req.CWD, "show", m1OID+":b/new_main_test.go"); !strings.Contains(shown, "TestNewMainContract") {
					t.Errorf("show %s:b/new_main_test.go missing TestNewMainContract:\n%s", m1OID, shown)
				}
				testGit(t, req.CWD, "log", "-1", "--oneline", m1OID)
				// Rebase onto M1 works without network and brings in the new test file.
				testGit(t, req.CWD, "commit", "-m", "save staged")
				testGit(t, req.CWD, "rebase", m1OID)
				testGit(t, req.CWD, "merge-base", "--is-ancestor", m1OID, "HEAD")
				if got := readFile(t, req.CWD, "b/new_main_test.go"); !strings.Contains(got, "TestNewMainContract") {
					t.Errorf("rebased b/new_main_test.go missing TestNewMainContract:\n%s", got)
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
		ag := New(Config{
			NodeID: node1.ID, CASRoot: casRoot, RepoRoots: map[domain.ID]string{repo.ID: repoDir},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if gotCWD != firstWT.Path {
			t.Fatalf("CWD = %s, want kept directory %s", gotCWD, firstWT.Path)
		}
		for _, want := range []string{m1OID, "Rebase onto " + m1OID + " first, then repair."} {
			if !strings.Contains(gotPrompt, want) {
				t.Fatalf("prompt missing %q:\n%s", want, gotPrompt)
			}
		}
		// User repository refs must not change except the fleet branch published on exit;
		// check main specifically and that no non-fleet ref changed.
		if got := testGit(t, repoDir, "rev-parse", "refs/heads/main"); got != m1OID {
			t.Fatalf("user repo main = %s, want %s", got, m1OID)
		}
		for _, line := range strings.Split(userRefsBefore, "\n") {
			if line == "" || strings.Contains(line, "refs/heads/fleet/") {
				continue
			}
			fields := strings.Fields(line)
			if got := testGit(t, repoDir, "rev-parse", fields[2]); got != fields[0] {
				t.Fatalf("user repo ref %s changed from %s to %s", fields[2], fields[0], got)
			}
		}
	})

	t.Run("new directory", func(t *testing.T) {
		l0, repo, repoDir, casRoot, node1, wm, _, firstWT, _, _, m1OID := setup(t, "", nil)
		if err := os.RemoveAll(firstWT.Path); err != nil {
			t.Fatal(err)
		}
		pull, err := l0.PullLease(t.Context(), node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !pull.Leased || pull.Run.Role != domain.RunWorker {
			t.Fatalf("pull rework worker = (%+v, %v)", pull, err)
		}

		var gotPrompt, gotCWD string
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gotPrompt, gotCWD = req.Prompt, req.CWD
				if shown := testGit(t, req.CWD, "show", m1OID+":b/new_main_test.go"); !strings.Contains(shown, "TestNewMainContract") {
					t.Errorf("show %s:b/new_main_test.go missing TestNewMainContract:\n%s", m1OID, shown)
				}
				testGit(t, req.CWD, "log", "-1", "--oneline", m1OID)
				testGit(t, req.CWD, "rebase", m1OID)
				if got := readFile(t, req.CWD, "b/new_main_test.go"); !strings.Contains(got, "TestNewMainContract") {
					t.Errorf("rebased b/new_main_test.go missing TestNewMainContract:\n%s", got)
				}
				testGit(t, req.CWD, "commit", "--allow-empty", "-m", "repair")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
		ag := New(Config{
			NodeID: node1.ID, CASRoot: casRoot, RepoRoots: map[domain.ID]string{repo.ID: repoDir},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if gotCWD == firstWT.Path {
			t.Fatalf("expected a new directory, got %s", gotCWD)
		}
		for _, want := range []string{m1OID, "Rebase onto " + m1OID + " first, then repair."} {
			if !strings.Contains(gotPrompt, want) {
				t.Fatalf("prompt missing %q:\n%s", want, gotPrompt)
			}
		}
	})

	t.Run("writer on another node", func(t *testing.T) {
		bare := filepath.Join(t.TempDir(), "shared.git")
		testGit(t, filepath.Dir(bare), "init", "--bare", "--initial-branch=main", bare)

		// Clone node-2's checkout BEFORE M1 is committed and pushed to bare so M1 is not
		// present in node-2's object database when the rework starts.
		repo2 := filepath.Join(t.TempDir(), "node2-repo")
		l0, repo, _, casRoot, _, _, _, _, _, m0OID, m1OID := setup(t, bare, func() {
			testGit(t, filepath.Dir(repo2), "clone", bare, repo2)
			testGit(t, repo2, "config", "user.name", "Bob")
			testGit(t, repo2, "config", "user.email", "bob@example.invalid")
		})
		if _, err := merge.RunGit(t.Context(), repo2, "cat-file", "-e", m1OID+"^{commit}"); err == nil {
			t.Fatalf("node-2 already has %s before rework starts", m1OID)
		}
		userRefsBefore := testGit(t, repo2, "for-each-ref")
		assertUserRefsUnchanged := func(when string) {
			t.Helper()
			if got := testGit(t, repo2, "rev-parse", "refs/heads/main"); got != m0OID {
				t.Errorf("%s: node-2 refs/heads/main = %s, want unchanged %s", when, got, m0OID)
			}
			var gotLines []string
			for _, line := range strings.Split(testGit(t, repo2, "for-each-ref"), "\n") {
				if line == "" || strings.Contains(line, "refs/heads/fleet/") {
					continue
				}
				gotLines = append(gotLines, line)
			}
			if got := strings.Join(gotLines, "\n"); got != userRefsBefore {
				t.Errorf("%s: node-2 refs changed:\ngot:\n%s\nwant:\n%s", when, got, userRefsBefore)
			}
		}

		owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
		node2 := domain.Principal{ID: "node-2", Kind: domain.PrincipalNode}
		if _, err := l0.RegisterNode(t.Context(), owner, kernel.RegisterNodeRequest{
			ID: node2.ID, Owner: owner.ID, TokenHash: domain.Hash(strings.Repeat("b", 64)),
			AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"fake"},
			QuotaSharing: domain.QuotaOwnOnly,
		}); err != nil {
			t.Fatal(err)
		}
		remaining, capacity := 8, 8
		caps := []domain.ModelCapability{{Name: "low", Tier: domain.TierLow}, {Name: "mid", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}
		if _, err := l0.ReportProbe(t.Context(), node2, kernel.ReportProbeRequest{
			PoolID: "pool-2", NodeID: node2.ID, Runtime: "fake", ModelCapabilities: caps,
			AllowedRepos: []domain.ID{repo.ID}, OK: true, RemainingUnits: &remaining, CapacityUnits: &capacity,
		}); err != nil {
			t.Fatal(err)
		}
		// Retire node-1 so node-2 pulls the rework immediately.
		if err := l0.RetireNode(t.Context(), owner, kernel.RetireNodeRequest{NodeID: "node-1"}); err != nil {
			t.Fatal(err)
		}

		pull, err := l0.PullLease(t.Context(), node2, kernel.PullLeaseRequest{NodeID: node2.ID})
		if err != nil || !pull.Leased || pull.Run.Role != domain.RunWorker {
			t.Fatalf("pull node-2 rework worker = (%+v, %v)", pull, err)
		}
		if got := pull.FailedTargetCommits[repo.ID]; got != m1OID {
			t.Fatalf("FailedTargetCommits[%s] = %q, want %s", repo.ID, got, m1OID)
		}

		var gotPrompt string
		var wantPatch domain.Hash
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gotPrompt = req.Prompt
				assertUserRefsUnchanged("before writer exits")
				if shown := testGit(t, req.CWD, "show", m1OID+":b/new_main_test.go"); !strings.Contains(shown, "TestNewMainContract") {
					t.Errorf("show %s:b/new_main_test.go missing TestNewMainContract:\n%s", m1OID, shown)
				}
				testGit(t, req.CWD, "log", "-1", "--oneline", m1OID)
				testGit(t, req.CWD, "rebase", m1OID)
				if got := readFile(t, req.CWD, "b/new_main_test.go"); !strings.Contains(got, "TestNewMainContract") {
					t.Errorf("rebased b/new_main_test.go missing TestNewMainContract:\n%s", got)
				}
				writeFiles(t, req.CWD, map[string]string{"repair.txt": "repair\n"})
				testGit(t, req.CWD, "add", "repair.txt")
				testGit(t, req.CWD, "commit", "-m", "repair on node-2")
				wantPatch = merge.PatchIdentity(t.Context(), req.CWD, m1OID, testGit(t, req.CWD, "rev-parse", "HEAD"))
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
		ag := New(Config{
			NodeID: node2.ID, CASRoot: casRoot, RepoRoots: map[domain.ID]string{repo.ID: repo2},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-2"}},
		}, client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		assertUserRefsUnchanged("after RunOnce")
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipts = %+v, want one successful repair", client.receipts)
		}
		receipt := client.receipts[0]
		if wantPatch == "" || receipt.PatchIdentity != wantPatch || !slices.Equal(receipt.ChangedPaths, []string{"repair.txt"}) {
			t.Errorf("repair patch = %q, paths = %v, want %q and only repair.txt", receipt.PatchIdentity, receipt.ChangedPaths, wantPatch)
		}
		for _, want := range []string{m1OID, "Rebase onto " + m1OID + " first, then repair."} {
			if !strings.Contains(gotPrompt, want) {
				t.Fatalf("prompt missing %q:\n%s", want, gotPrompt)
			}
		}
	})

	t.Run("multi-repository scopes target commit to failed repo", func(t *testing.T) {
		ctx := t.Context()
		owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
		db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		casRoot := t.TempDir()
		casStore, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
		if err != nil {
			t.Fatal(err)
		}
		ids := &testIDs{}
		l0 := kernel.New(db, fixedClock{baseTime}, ids, kernel.Config{
			Audit: testutil.QuietAudit{Engine: audit.New(ids)},
			CAS:   casStore,
		}, steer.New(ids), work.New(ids))

		m := newCombinedModule(t)
		repo2Dir := testRepository(t)
		writeFiles(t, repo2Dir, map[string]string{"doc.txt": "base\n"})
		testGit(t, repo2Dir, "add", "doc.txt")
		testGit(t, repo2Dir, "commit", "-m", "init repo2")

		obj, err := l0.CreateObjective(ctx, owner, "Multi-repo rework", 1)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := l0.CreateKeyResult(ctx, owner, obj.ID, "Scope failed target commit per repository")
		if err != nil {
			t.Fatal(err)
		}
		obs := observer.NewGit(t.TempDir())
		root1, err := obs.Discover(ctx, m.repo)
		if err != nil {
			t.Fatal(err)
		}
		root2, err := obs.Discover(ctx, repo2Dir)
		if err != nil {
			t.Fatal(err)
		}
		repo1, err := l0.RegisterRepositoryWithOptions(ctx, owner, work.RegisterRequest{Root: root1, All: true})
		if err != nil {
			t.Fatal(err)
		}
		repo2, err := l0.RegisterRepositoryWithOptions(ctx, owner, work.RegisterRequest{Root: root2, All: true})
		if err != nil {
			t.Fatal(err)
		}
		node1 := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
		if _, err := l0.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
			ID: node1.ID, Owner: owner.ID, TokenHash: domain.Hash(strings.Repeat("e", 64)),
			AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{repo1.ID, repo2.ID}, Runtimes: []string{"fake"},
			QuotaSharing: domain.QuotaOwnOnly,
		}); err != nil {
			t.Fatal(err)
		}
		remaining, capacity := 8, 8
		caps := []domain.ModelCapability{{Name: "low", Tier: domain.TierLow}, {Name: "mid", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}
		if _, err := l0.ReportProbe(ctx, node1, kernel.ReportProbeRequest{
			PoolID: "pool-1", NodeID: node1.ID, Runtime: "fake", ModelCapabilities: caps,
			AllowedRepos: []domain.ID{repo1.ID, repo2.ID}, OK: true, RemainingUnits: &remaining, CapacityUnits: &capacity,
		}); err != nil {
			t.Fatal(err)
		}
		d, err := l0.CreateDossier(ctx, owner, domain.DossierDraft{
			KRID: kr.ID, Owner: owner.ID,
			Intent: domain.IntentDraft{Goal: "Update both repos"},
			RepoTargets: []domain.RepoTarget{
				{RepoID: repo1.ID, PathsHint: []string{"a/", "b/"}},
				{RepoID: repo2.ID, PathsHint: []string{"doc.txt"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}

		// Worker 1 delivers changes in both repositories.
		wm := NewGitWorktreeManager(t.TempDir())
		wPull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !wPull.Leased || wPull.Run.Role != domain.RunWorker {
			t.Fatalf("pull worker 1 = (%+v, %v)", wPull, err)
		}
		wt1, err := wm.Prepare(ctx, m.repo, d.ID, wPull.Run.ID, false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, wt1.Path, map[string]string{
			"a/a.go":      "package a\n\nfunc Limit() int { return 15 }\n",
			"b/b_test.go": strings.Replace(readFile(t, wt1.Path, "b/b_test.go"), "!= 20", "!= 30", 1),
		})
		testGit(t, wt1.Path, "add", "a/a.go", "b/b_test.go")
		testGit(t, wt1.Path, "commit", "-m", "raise limit to 15")
		w1OID := testGit(t, wt1.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(ctx, m.repo, wt1); err != nil {
			t.Fatal(err)
		}
		wt2, err := wm.Prepare(ctx, repo2Dir, d.ID, wPull.Run.ID, false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, wt2.Path, map[string]string{"doc.txt": "updated\n"})
		testGit(t, wt2.Path, "add", "doc.txt")
		testGit(t, wt2.Path, "commit", "-m", "update doc")
		w2OID := testGit(t, wt2.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(ctx, repo2Dir, wt2); err != nil {
			t.Fatal(err)
		}
		art1, err := plugin.PutCommit(casRoot, w1OID)
		if err != nil {
			t.Fatal(err)
		}
		art2, err := plugin.PutCommit(casRoot, w2OID)
		if err != nil {
			t.Fatal(err)
		}
		deliveries := []domain.RepositoryDelivery{
			{RepoID: repo1.ID, CommitSHA256: art1.SHA256},
			{RepoID: repo2.ID, CommitSHA256: art2.SHA256},
		}
		manifest, err := (&agent{cfg: Config{CASRoot: casRoot}}).putDelivery(deliveries)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: wPull.Run.ID, LeaseEpoch: wPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-1", WorktreePath: wt1.Path,
			DeliverySHA256: &manifest.SHA256,
			Artifacts:      []domain.Artifact{manifest, art1, art2},
			RepoDeliveries: deliveries,
		}); err != nil {
			t.Fatal(err)
		}

		// Approve review so the merge of repo1 runs.
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		revPull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !revPull.Leased || revPull.Run.Role != domain.RunReviewer {
			t.Fatalf("pull reviewer = (%+v, %v)", revPull, err)
		}
		revNote, err := casStore.Put(ctx, domain.ArtifactReview, 1, "reviewer", []byte("checked both repos"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: revPull.Run.ID, LeaseEpoch: revPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{revNote},
			Review: &kernel.ReviewDisposition{
				ArtifactSHA256: manifest.SHA256,
				Decision:       domain.DecisionApprove,
				Reason:         "checked both repos",
			},
		}); err != nil {
			t.Fatal(err)
		}

		// repo1's main moves on with a new test; repo1's combined check fails.
		m1OID := m.commit(t, "add new contract test on main", map[string]string{
			"b/new_main_test.go": "package b\n\nimport \"testing\"\n\nfunc TestNewMainContract(t *testing.T) {\n\tif Double() != 20 {\n\t\tt.Fatal(Double())\n\t}\n}\n",
		})
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		var mPull kernel.PullLeaseResult
		for range 3 {
			p, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
			if err != nil || !p.Leased {
				t.Fatalf("pull before merge = (%+v, %v)", p, err)
			}
			if p.Run.Role == domain.RunMerge {
				mPull = p
				break
			}
			if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
				RunID: p.Run.ID, LeaseEpoch: p.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			}); err != nil {
				t.Fatal(err)
			}
			if err := l0.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if mPull.Run == nil || mPull.Run.Role != domain.RunMerge {
			t.Fatalf("pull merge = %+v, want RunMerge", mPull)
		}
		kc := &kernelForwardingClient{l0: l0, actor: node1}
		candidate := merge.Candidate{
			DossierID: d.ID, RunID: wPull.Run.ID, IntentRev: 1,
			Branch: wt1.Branch, CommitOID: w1OID, TargetRef: "refs/heads/main",
			OperationTarget: merge.RepositoryTarget(repo1.ID, "refs/heads/main"),
		}
		res, err := merge.NewRunner(NewLocalGit(kc), NewFence(kc)).Execute(WithLeaseNonce(ctx, mPull.LeaseNonce), m.repo, mPull.Run.ID, mPull.Run.LeaseEpoch, repo1.ID, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if res.State != domain.SideEffectFenceRejected {
			t.Fatalf("merge result = %+v, want SideEffectFenceRejected", res)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: mPull.Run.ID, LeaseEpoch: mPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}); err != nil {
			t.Fatal(err)
		}
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}

		// Rework worker lease must scope FailedTargetCommits strictly to repo1.
		pull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !pull.Leased || pull.Run.Role != domain.RunWorker {
			t.Fatalf("pull rework worker = (%+v, %v)", pull, err)
		}
		if got := pull.FailedTargetCommits[repo1.ID]; got != m1OID {
			t.Fatalf("FailedTargetCommits[%s] = %q, want %s", repo1.ID, got, m1OID)
		}
		if got := pull.FailedTargetCommits[repo2.ID]; got != "" {
			t.Fatalf("FailedTargetCommits[%s] = %q, want empty", repo2.ID, got)
		}

		calls := 0
		rebaseInstruction := "Rebase onto " + m1OID + " first, then repair."
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				calls++
				if calls == 1 {
					if !strings.Contains(req.Prompt, rebaseInstruction) {
						t.Error("the affected repository did not get the rebase instruction")
					}
					if shown := testGit(t, req.CWD, "show", m1OID+":b/new_main_test.go"); !strings.Contains(shown, "TestNewMainContract") {
						t.Errorf("repo1 worktree missing %s:b/new_main_test.go", m1OID)
					}
					testGit(t, req.CWD, "rebase", m1OID)
					testGit(t, req.CWD, "commit", "--allow-empty", "-m", "repair repo1")
				} else if strings.Contains(req.Prompt, m1OID) {
					t.Errorf("the other repository received the failed target %s in its task", m1OID)
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
		ag := New(Config{
			NodeID: node1.ID, CASRoot: casRoot,
			RepoRoots: map[domain.ID]string{repo1.ID: m.repo, repo2.ID: repo2Dir},
			Runtimes:  []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(ctx); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(ctx); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if calls != 2 {
			t.Fatalf("runtime calls = %d, want 2 (both repositories)", calls)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipt = %+v, want RunSucceeded", client.receipts)
		}
	})

	t.Run("held merge verifier failure names target commit", func(t *testing.T) {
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
		gitIn(t, repo, "checkout", "-q", "main")
		head := commit(map[string]string{"landed.txt": "landed\n"})

		casRoot := t.TempDir()
		ag := New(Config{NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo}, CASRoot: casRoot},
			&fakeKernelClient{}, nil, NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime}).(*agent)
		hash := storeCommitEnvelope(t, casRoot, behind)
		brief, err := json.Marshal(verifyBriefPayload{
			DeliverySHA256: hash, CommitSHA256: hash, RepoID: "repo-1", BaseRef: "refs/heads/main",
			Replay: true, Checks: []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: "test ! -f landed.txt"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		receipt := ag.executeRun(t.Context(), domain.Run{
			ID: "v-1", Role: domain.RunVerifier, DossierID: ptr(domain.ID("item-1")), IntentRev: 1, LeaseEpoch: 1,
		}, kernel.PullLeaseResult{Brief: string(brief)})
		if receipt.Outcome != domain.RunSucceeded || len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationFail {
			t.Fatalf("receipt = %+v, want one failed probe", receipt)
		}
		if receipt.Probes[0].TargetCommit != head {
			t.Fatalf("TargetCommit = %q, want %s", receipt.Probes[0].TargetCommit, head)
		}

		// Record the failed probe in a real ledger via kernel.RecordReceipt and verify coord.FailedChecks names head.
		ctx := t.Context()
		owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
		db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		casStore, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
		if err != nil {
			t.Fatal(err)
		}
		ids := &testIDs{}
		l0 := kernel.New(db, fixedClock{baseTime}, ids, kernel.Config{
			Audit: testutil.QuietAudit{Engine: audit.New(ids)},
			CAS:   casStore,
		}, steer.New(ids), work.New(ids))
		obj, err := l0.CreateObjective(ctx, owner, "Held merge check", 1)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := l0.CreateKeyResult(ctx, owner, obj.ID, "Name target commit on failed replay")
		if err != nil {
			t.Fatal(err)
		}
		repoRoot, err := observer.NewGit(t.TempDir()).Discover(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		regRepo, err := l0.RegisterRepositoryWithOptions(ctx, owner, work.RegisterRequest{Root: repoRoot, All: true})
		if err != nil {
			t.Fatal(err)
		}
		node1 := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
		if _, err := l0.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
			ID: node1.ID, Owner: owner.ID, TokenHash: domain.Hash(strings.Repeat("d", 64)),
			AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{regRepo.ID}, Runtimes: []string{"fake"},
			QuotaSharing: domain.QuotaOwnOnly,
		}); err != nil {
			t.Fatal(err)
		}
		remaining, capacity := 8, 8
		caps := []domain.ModelCapability{{Name: "low", Tier: domain.TierLow}, {Name: "mid", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}
		if _, err := l0.ReportProbe(ctx, node1, kernel.ReportProbeRequest{
			PoolID: "pool-1", NodeID: node1.ID, Runtime: "fake", ModelCapabilities: caps,
			AllowedRepos: []domain.ID{regRepo.ID}, OK: true, RemainingUnits: &remaining, CapacityUnits: &capacity,
		}); err != nil {
			t.Fatal(err)
		}
		d, err := l0.CreateDossier(ctx, owner, domain.DossierDraft{
			KRID: kr.ID, Owner: owner.ID,
			Intent: domain.IntentDraft{
				Goal:       "Check on merged tree",
				Acceptance: []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: "test ! -f landed.txt"}},
			},
			RepoTargets: []domain.RepoTarget{{RepoID: regRepo.ID, PathsHint: []string{"alice.txt"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		wPull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !wPull.Leased {
			t.Fatalf("pull worker = (%+v, %v)", wPull, err)
		}
		deliveredArt, err := plugin.PutCommit(casRoot, behind)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: wPull.Run.ID, LeaseEpoch: wPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			DeliverySHA256: &deliveredArt.SHA256, Artifacts: []domain.Artifact{deliveredArt},
		}); err != nil {
			t.Fatal(err)
		}
		vRun, _ := pullKernelRole(t, ctx, l0, node1, node1.ID, domain.RunVerifier)
		vReceipt := receipt
		vReceipt.RunID, vReceipt.LeaseEpoch = vRun.ID, vRun.LeaseEpoch
		probe := receipt.Probes[0]
		probe.DeliverySHA256 = deliveredArt.SHA256
		if basis, ok := probe.ReplayBasis["repo-1"]; ok {
			probe.ReplayBasis = map[domain.ID]domain.ReplayBasis{regRepo.ID: basis}
		}
		vReceipt.Probes = []kernel.ProbeEvidence{probe}
		if _, err := l0.RecordReceipt(ctx, node1, vReceipt); err != nil {
			t.Fatal(err)
		}
		d, err = l0.Dossier(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		var failedText string
		if err := db.View(ctx, func(r store.Reader) error {
			failedText, err = coord.FailedChecks(ctx, r, d)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{head, "rebase onto " + head + " first, then repair"} {
			if !strings.Contains(failedText, want) {
				t.Fatalf("FailedChecks = %q, want %q", failedText, want)
			}
		}
	})
	t.Run("send-back for another reason stays as it is", func(t *testing.T) {
		ctx := t.Context()
		owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
		db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		casRoot := t.TempDir()
		casStore, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
		if err != nil {
			t.Fatal(err)
		}
		ids := &testIDs{}
		l0 := kernel.New(db, fixedClock{baseTime}, ids, kernel.Config{
			Audit: testutil.QuietAudit{Engine: audit.New(ids)},
			CAS:   casStore,
		}, steer.New(ids), work.New(ids))
		m := newCombinedModule(t)
		m0OID := testGit(t, m.repo, "rev-parse", "refs/heads/main")

		obj, err := l0.CreateObjective(ctx, owner, "Review rejection", 1)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := l0.CreateKeyResult(ctx, owner, obj.ID, "Keep normal send-back unchanged")
		if err != nil {
			t.Fatal(err)
		}
		repoRoot, err := observer.NewGit(t.TempDir()).Discover(ctx, m.repo)
		if err != nil {
			t.Fatal(err)
		}
		repo, err := l0.RegisterRepositoryWithOptions(ctx, owner, work.RegisterRequest{Root: repoRoot, All: true})
		if err != nil {
			t.Fatal(err)
		}
		node1 := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
		if _, err := l0.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
			ID: node1.ID, Owner: owner.ID, TokenHash: domain.Hash(strings.Repeat("c", 64)),
			AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"fake"},
			QuotaSharing: domain.QuotaOwnOnly,
		}); err != nil {
			t.Fatal(err)
		}
		remaining, capacity := 8, 8
		caps := []domain.ModelCapability{{Name: "low", Tier: domain.TierLow}, {Name: "mid", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}
		if _, err := l0.ReportProbe(ctx, node1, kernel.ReportProbeRequest{
			PoolID: "pool-1", NodeID: node1.ID, Runtime: "fake", ModelCapabilities: caps,
			AllowedRepos: []domain.ID{repo.ID}, OK: true, RemainingUnits: &remaining, CapacityUnits: &capacity,
		}); err != nil {
			t.Fatal(err)
		}
		d, err := l0.CreateDossier(ctx, owner, domain.DossierDraft{
			KRID: kr.ID, Owner: owner.ID,
			Intent:      domain.IntentDraft{Goal: "Change b"},
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"b/"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		wm := NewGitWorktreeManager(t.TempDir())
		wPull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !wPull.Leased {
			t.Fatalf("pull worker 1 = (%+v, %v)", wPull, err)
		}
		firstWT, err := wm.Prepare(ctx, m.repo, d.ID, wPull.Run.ID, false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, firstWT.Path, map[string]string{"b/note.txt": "v1\n"})
		testGit(t, firstWT.Path, "add", "b/note.txt")
		testGit(t, firstWT.Path, "commit", "-m", "v1")
		w1OID := testGit(t, firstWT.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(ctx, m.repo, firstWT); err != nil {
			t.Fatal(err)
		}
		delivered, err := plugin.PutCommit(casRoot, w1OID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l0.RecordReceipt(ctx, node1, kernel.RunReceipt{
			RunID: wPull.Run.ID, LeaseEpoch: wPull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-1", WorktreePath: firstWT.Path,
			DeliverySHA256: &delivered.SHA256, Artifacts: []domain.Artifact{delivered}, ChangedPaths: []string{"b/note.txt"},
		}); err != nil {
			t.Fatal(err)
		}
		// Owner rejects delivery (a non-merged send-back), then advance main.
		if _, err := l0.RecordVerdict(ctx, owner, kernel.VerdictRequest{
			DossierID: d.ID, IntentRev: 1, ArtifactSHA256: delivered.SHA256, Decision: domain.DecisionReject,
			Reason: "rename b/note.txt", Provenance: domain.VerdictHuman, IdempotencyKey: "reject-1",
		}); err != nil {
			t.Fatal(err)
		}
		m.commit(t, "unrelated main move", map[string]string{"README.md": "hello\n"})
		if err := l0.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		pull, err := l0.PullLease(ctx, node1, kernel.PullLeaseRequest{NodeID: node1.ID})
		if err != nil || !pull.Leased || pull.Run.Role != domain.RunWorker {
			t.Fatalf("pull rework = (%+v, %v)", pull, err)
		}
		if len(pull.FailedTargetCommits) != 0 {
			t.Fatalf("FailedTargetCommits = %v, want empty for review rejection", pull.FailedTargetCommits)
		}
		var gotPrompt string
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gotPrompt = req.Prompt
				// refs/heads/main inside the kept worktree stays at M0.
				if mainRef := testGit(t, req.CWD, "rev-parse", "refs/heads/main"); mainRef != m0OID {
					t.Errorf("worktree refs/heads/main = %s, want unchanged %s", mainRef, m0OID)
				}
				testGit(t, req.CWD, "commit", "--allow-empty", "-m", "v2")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{pull}}
		ag := New(Config{
			NodeID: node1.ID, CASRoot: casRoot, RepoRoots: map[domain.ID]string{repo.ID: m.repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})
		if err := ag.Qualify(ctx); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(ctx); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if strings.Contains(gotPrompt, "first, then repair") {
			t.Fatalf("unexpected rebase-first instruction in non-merged send-back:\n%s", gotPrompt)
		}
	})
}
