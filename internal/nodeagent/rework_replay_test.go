package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestReworkStartsFromEarlierDelivery(t *testing.T) {
	t.Run("replays onto moved main and measures against main", func(t *testing.T) {
		repo := testRepository(t)
		casRoot := t.TempDir()
		wm := NewGitWorktreeManager(t.TempDir())
		dossierID := domain.ID("d-replay")

		// First worker delivers feature.txt from the original main.
		firstWT, err := wm.Prepare(t.Context(), repo, dossierID, "run-1", false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(firstWT.Path, "feature.txt"), []byte("alice v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, firstWT.Path, "add", "feature.txt")
		testGit(t, firstWT.Path, "commit", "-m", "add feature")
		firstOID := testGit(t, firstWT.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, firstWT); err != nil {
			t.Fatal(err)
		}
		delivered, err := plugin.PutCommit(casRoot, firstOID)
		if err != nil {
			t.Fatal(err)
		}

		// main moves forward on a different file before the rework runs.
		if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("bob on main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, repo, "add", "other.txt")
		testGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "advance main")
		movedMain := testGit(t, repo, "rev-parse", "refs/heads/main")

		var gotPrompt, gotOther, gotFeature, tip string
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gotPrompt = req.Prompt
				b1, err := os.ReadFile(filepath.Join(req.CWD, "other.txt"))
				if err != nil {
					return err
				}
				gotOther = string(b1)
				b2, err := os.ReadFile(filepath.Join(req.CWD, "feature.txt"))
				if err != nil {
					return err
				}
				gotFeature = string(b2)
				if err := os.WriteFile(filepath.Join(req.CWD, "feature.txt"), []byte("alice v2\n"), 0o600); err != nil {
					return err
				}
				testGit(t, req.CWD, "add", "feature.txt")
				testGit(t, req.CWD, "commit", "--amend", "--no-edit")
				tip = testGit(t, req.CWD, "rev-parse", "HEAD")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: uniqueRunID(t), DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true, Run: &run, Brief: "fix feature",
			BaseRefs:       map[domain.ID]string{"repo-1": "refs/heads/main"},
			PathClaims:     []domain.PathClaim{{RepoID: "repo-1"}},
			ReviewArtifact: delivered.SHA256,
		}}}
		ag := New(Config{
			NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})

		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}

		if !strings.HasPrefix(gotPrompt, replayedDeliveryPrompt) {
			t.Fatalf("prompt = %q, want prefix %q", gotPrompt, replayedDeliveryPrompt)
		}
		if gotOther != "bob on main\n" || gotFeature != "alice v1\n" {
			t.Fatalf("replayed worktree had other=%q feature=%q", gotOther, gotFeature)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipt = %+v, want RunSucceeded", client.receipts)
		}
		receipt := client.receipts[0]
		if receipt.DeliverySHA256 == nil {
			t.Fatal("missing delivery commit")
		}
		deliveredOID, err := plugin.ReadCommit(casRoot, *receipt.DeliverySHA256)
		if err != nil || deliveredOID != tip {
			t.Fatalf("delivered OID = %q (%v), want %q", deliveredOID, err, tip)
		}
		count := testGit(t, repo, "rev-list", "--count", movedMain+".."+tip)
		if count != "1" {
			t.Fatalf("commits on top of main = %q, want 1", count)
		}
		var sawFeature, sawOther bool
		for _, stat := range receipt.FileStats {
			if stat.Path == "feature.txt" {
				sawFeature = true
			}
			if stat.Path == "other.txt" {
				sawOther = true
			}
		}
		if !sawFeature || sawOther {
			t.Fatalf("file stats = %+v, want feature.txt measured against main without other.txt", receipt.FileStats)
		}
	})

	t.Run("main moves after prepare and patch measures against prepared base", func(t *testing.T) {
		repo := testRepository(t)
		casRoot := t.TempDir()
		baseWM := NewGitWorktreeManager(t.TempDir())
		dossierID := domain.ID("d-moved-after-prepare")
		initialMain := testGit(t, repo, "rev-parse", "refs/heads/main")

		firstWT, err := baseWM.Prepare(t.Context(), repo, dossierID, "run-1", false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(firstWT.Path, "feature.txt"), []byte("alice v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, firstWT.Path, "add", "feature.txt")
		testGit(t, firstWT.Path, "commit", "-m", "add feature")
		firstOID := testGit(t, firstWT.Path, "rev-parse", "HEAD")
		if err := baseWM.(*gitWorktreeManager).publishWorker(t.Context(), repo, firstWT); err != nil {
			t.Fatal(err)
		}
		delivered, err := plugin.PutCommit(casRoot, firstOID)
		if err != nil {
			t.Fatal(err)
		}

		wm := &prepareHookWorktreeManager{
			WorktreeManager: baseWM,
			afterPrepare: func() {
				if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("bob on main\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				testGit(t, repo, "add", "other.txt")
				testGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "advance main after prepare")
			},
		}

		var count string
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				if err := os.WriteFile(filepath.Join(req.CWD, "feature.txt"), []byte("alice v2\n"), 0o600); err != nil {
					return err
				}
				testGit(t, req.CWD, "add", "feature.txt")
				testGit(t, req.CWD, "commit", "--amend", "--no-edit")
				count = testGit(t, req.CWD, "rev-list", "--count", initialMain+"..HEAD")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: uniqueRunID(t), DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true, Run: &run, Brief: "fix feature",
			BaseRefs:       map[domain.ID]string{"repo-1": "refs/heads/main"},
			PathClaims:     []domain.PathClaim{{RepoID: "repo-1"}},
			ReviewArtifact: delivered.SHA256,
		}}}
		ag := New(Config{
			NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})

		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}

		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipt = %+v, want RunSucceeded", client.receipts)
		}
		receipt := client.receipts[0]
		if count != "1" {
			t.Fatalf("commits on top of prepared base = %q, want 1", count)
		}
		var sawFeature, sawOther bool
		for _, stat := range receipt.FileStats {
			if stat.Path == "feature.txt" {
				sawFeature = true
			}
			if stat.Path == "other.txt" {
				sawOther = true
			}
		}
		if !sawFeature || sawOther {
			t.Fatalf("file stats = %+v, want only feature.txt against prepared base", receipt.FileStats)
		}
	})

	t.Run("run that changes nothing is refused", func(t *testing.T) {
		repo := testRepository(t)
		casRoot := t.TempDir()
		wm := NewGitWorktreeManager(t.TempDir())
		dossierID := domain.ID("d-noop")

		firstWT, err := wm.Prepare(t.Context(), repo, dossierID, "run-1", false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(firstWT.Path, "feature.txt"), []byte("alice v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, firstWT.Path, "add", "feature.txt")
		testGit(t, firstWT.Path, "commit", "-m", "add feature")
		firstOID := testGit(t, firstWT.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, firstWT); err != nil {
			t.Fatal(err)
		}
		delivered, err := plugin.PutCommit(casRoot, firstOID)
		if err != nil {
			t.Fatal(err)
		}

		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: uniqueRunID(t), DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true, Run: &run, Brief: "fix feature",
			BaseRefs:       map[domain.ID]string{"repo-1": "refs/heads/main"},
			PathClaims:     []domain.PathClaim{{RepoID: "repo-1"}},
			ReviewArtifact: delivered.SHA256,
		}}}
		ag := New(Config{
			NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})

		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}

		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunFailed {
			t.Fatalf("receipt = %+v, want RunFailed", client.receipts)
		}
		if client.receipts[0].DeliverySHA256 != nil {
			t.Fatalf("expected no delivery on unchanged HEAD, got %v", *client.receipts[0].DeliverySHA256)
		}
		if !strings.Contains(client.receipts[0].ErrorMessage, domain.NoCommitMessage) {
			t.Fatalf("error = %q, want %q", client.receipts[0].ErrorMessage, domain.NoCommitMessage)
		}
	})
}

func TestReworkWithoutEarlierCommitStartsFromMain(t *testing.T) {
	t.Run("missing commit starts from main without sentence", func(t *testing.T) {
		repo := testRepository(t)
		casRoot := t.TempDir()
		wm := NewGitWorktreeManager(t.TempDir())
		dossierID := domain.ID("d-missing")
		mainOID := testGit(t, repo, "rev-parse", "refs/heads/main")

		// Put a commit OID that does not exist in this repository.
		missing, err := plugin.PutCommit(casRoot, strings.Repeat("a", 40))
		if err != nil {
			t.Fatal(err)
		}

		var gotPrompt, gotHEAD string
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gotPrompt = req.Prompt
				gotHEAD = testGit(t, req.CWD, "rev-parse", "HEAD")
				if err := os.WriteFile(filepath.Join(req.CWD, "fresh.txt"), []byte("bob\n"), 0o600); err != nil {
					return err
				}
				testGit(t, req.CWD, "add", "fresh.txt")
				testGit(t, req.CWD, "commit", "-m", "fresh commit")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: uniqueRunID(t), DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true, Run: &run, Brief: "implement feature",
			BaseRefs:       map[domain.ID]string{"repo-1": "refs/heads/main"},
			PathClaims:     []domain.PathClaim{{RepoID: "repo-1"}},
			ReviewArtifact: missing.SHA256,
		}}}
		ag := New(Config{
			NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})

		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if gotHEAD != mainOID {
			t.Fatalf("starting HEAD = %q, want main %q", gotHEAD, mainOID)
		}
		if strings.Contains(gotPrompt, replayedDeliveryPrompt) {
			t.Fatalf("prompt unexpectedly contains replay sentence: %q", gotPrompt)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipt = %+v, want RunSucceeded", client.receipts)
		}
	})

	t.Run("conflict starts from main without sentence", func(t *testing.T) {
		repo := testRepository(t)
		casRoot := t.TempDir()
		wm := NewGitWorktreeManager(t.TempDir())
		dossierID := domain.ID("d-conflict")

		if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, repo, "add", "shared.txt")
		testGit(t, repo, "commit", "-m", "add shared")

		firstWT, err := wm.Prepare(t.Context(), repo, dossierID, "run-1", false, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(firstWT.Path, "shared.txt"), []byte("alice edit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, firstWT.Path, "add", "shared.txt")
		testGit(t, firstWT.Path, "commit", "-m", "alice shared")
		firstOID := testGit(t, firstWT.Path, "rev-parse", "HEAD")
		if err := wm.(*gitWorktreeManager).publishWorker(t.Context(), repo, firstWT); err != nil {
			t.Fatal(err)
		}
		delivered, err := plugin.PutCommit(casRoot, firstOID)
		if err != nil {
			t.Fatal(err)
		}

		// Conflicting edit on main.
		if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("bob edit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, repo, "add", "shared.txt")
		testGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", "bob shared")
		movedMain := testGit(t, repo, "rev-parse", "refs/heads/main")

		var gotPrompt, gotHEAD, gotShared string
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gotPrompt = req.Prompt
				gotHEAD = testGit(t, req.CWD, "rev-parse", "HEAD")
				b, err := os.ReadFile(filepath.Join(req.CWD, "shared.txt"))
				if err != nil {
					return err
				}
				gotShared = string(b)
				if err := os.WriteFile(filepath.Join(req.CWD, "shared.txt"), []byte("resolved\n"), 0o600); err != nil {
					return err
				}
				testGit(t, req.CWD, "add", "shared.txt")
				testGit(t, req.CWD, "commit", "-m", "fresh on main")
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
		}
		run := domain.Run{ID: uniqueRunID(t), DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
			Leased: true, Run: &run, Brief: "implement feature",
			BaseRefs:       map[domain.ID]string{"repo-1": "refs/heads/main"},
			PathClaims:     []domain.PathClaim{{RepoID: "repo-1"}},
			ReviewArtifact: delivered.SHA256,
		}}}
		ag := New(Config{
			NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo},
			Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		}, client, host, wm, nil, nil, fixedClock{baseTime})

		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if gotHEAD != movedMain || gotShared != "bob edit\n" {
			t.Fatalf("starting HEAD=%q shared=%q, want main=%q bob edit", gotHEAD, gotShared, movedMain)
		}
		if strings.Contains(gotPrompt, replayedDeliveryPrompt) {
			t.Fatalf("prompt unexpectedly contains replay sentence: %q", gotPrompt)
		}
		if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
			t.Fatalf("receipt = %+v, want RunSucceeded", client.receipts)
		}
	})
}

func TestReworkReplaysCommitBundle(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo, casRoot := testRepository(t), t.TempDir()
	base := testGit(t, repo, "rev-parse", "HEAD")
	wm := NewGitWorktreeManager(t.TempDir())
	wt, err := wm.Prepare(t.Context(), repo, "dossier", "earlier", false, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshotFile(t, wt.Path, "first.txt", "first\n")
	testGit(t, wt.Path, "add", "--all")
	testGit(t, wt.Path, "commit", "-m", "first change")
	writeSnapshotFile(t, wt.Path, "second.txt", "second\n")
	testGit(t, wt.Path, "add", "--all")
	testGit(t, wt.Path, "commit", "-m", "second change", "-m", "Keep the explanation.")
	tip := testGit(t, wt.Path, "rev-parse", "HEAD")
	kept, err := plugin.PutCommit(casRoot, tip)
	if err != nil {
		t.Fatal(err)
	}
	bundler := &agent{cfg: Config{CASRoot: casRoot}}
	bundle, err := bundler.putCommitBundle(t.Context(), wt.Path, base, tip)
	if err != nil {
		t.Fatal(err)
	}

	for _, state := range []string{"missing identity", "configured"} {
		t.Run(state, func(t *testing.T) {
			var checkout string
			if state == "configured" {
				testGit(t, repo, "config", "user.name", "alice")
				testGit(t, repo, "config", "user.email", "alice@example.invalid")
			}
			rt := &fakeRuntime{
				probeResp: plugin.ProbeResponse{OK: true},
				startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					checkout = req.CWD
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				},
			}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
			}
			run := domain.Run{ID: uniqueRunID(t), DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: 1}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Title: "Keep both changes", ReviewArtifact: kept.SHA256,
				PathClaims: []domain.PathClaim{{RepoID: "repo"}}, CommitBundles: []domain.Hash{bundle.SHA256},
				BaseRefs: map[domain.ID]string{"repo": "refs/heads/main"},
			}}}
			ag := New(Config{
				NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}},
			}, client, host, wm, nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil || len(client.receipts) != 1 {
				t.Fatalf("RunOnce = (%v, %v), receipts = %d", worked, err, len(client.receipts))
			}
			if state == "missing identity" {
				receipt := client.receipts[0]
				if receipt.Outcome != domain.RunFailed || receipt.DeliverySHA256 != nil ||
					!strings.Contains(receipt.ErrorMessage, "no configured Git identity") {
					t.Errorf("replay receipt = (%s, %q), want missing identity", receipt.Outcome, receipt.ErrorMessage)
				}
				if got := testGit(t, receipt.WorktreePath, "rev-parse", "HEAD"); got != base {
					t.Errorf("HEAD = %s, want %s", got, base)
				}
				if files := testGit(t, receipt.WorktreePath, "diff", "--cached", "--name-only"); files != "first.txt\nsecond.txt" {
					t.Errorf("retained files = %q", files)
				}
				return
			}
			ident := "alice <alice@example.invalid> / alice <alice@example.invalid>"
			if got := testGit(t, checkout, "log", "--format=%an <%ae> / %cn <%ce>", base+"..HEAD"); got != ident+"\n"+ident {
				t.Errorf("replayed identities = %q", got)
			}
			for _, ref := range []string{"HEAD", "HEAD^"} {
				if got, want := testGit(t, checkout, "show", "-s", "--format=%T%n%B", ref),
					testGit(t, wt.Path, "show", "-s", "--format=%T%n%B", strings.Replace(ref, "HEAD", tip, 1)); got != want {
					t.Errorf("replayed tree and message at %s = %q, want %q", ref, got, want)
				}
			}
		})
	}
}

type prepareHookWorktreeManager struct {
	WorktreeManager
	afterPrepare func()
}

func (m *prepareHookWorktreeManager) Prepare(ctx context.Context, repoRoot string, dossierID, runID domain.ID, readOnly bool, baseRef string) (Worktree, error) {
	wt, err := m.WorktreeManager.Prepare(ctx, repoRoot, dossierID, runID, readOnly, baseRef)
	if err == nil && m.afterPrepare != nil {
		m.afterPrepare()
	}
	return wt, err
}

func TestWorktreeMovesToTheLanding(t *testing.T) {
	for name, tc := range map[string]struct {
		script   []string
		repaired bool
		ownWork  bool
		moved    bool
	}{
		"clean":           {moved: true},
		"notes":           {script: []string{"notes.txt=remember\n"}, moved: true},
		"reviewer repair": {repaired: true, moved: true},
		"own commits":     {repaired: true, ownWork: true},
		"edit":            {repaired: true, script: []string{"delivery.txt=half done\n"}},
		"file in the way": {script: []string{"landed.txt=mine\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			root, casRoot := testRepository(t), t.TempDir()
			original := commitFiles(t, root, "main", "delivery.txt=done\n")
			delivered, start := original, original
			if tc.repaired {
				delivered = commitFiles(t, root, original, "delivery.txt=repaired\n")
			}
			if tc.ownWork {
				start = commitFiles(t, root, original, "own.txt=unfinished work\n")
			}
			artifact, err := plugin.PutCommit(casRoot, delivered)
			if err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(t.TempDir(), "worktree")
			testGit(t, root, "worktree", "add", "--detach", worktree, start)
			tip := commitFiles(t, root, delivered, "landed.txt=other work\n")
			testGit(t, root, "update-ref", "refs/heads/target", tip)
			for _, file := range tc.script {
				path, text, _ := strings.Cut(file, "=")
				writeFile(t, worktree, path, text)
			}
			a := &agent{cfg: Config{CASRoot: casRoot}}
			moved, err := a.moveToTip(t.Context(), root, worktree, artifact.SHA256, "refs/heads/target")
			if err != nil || moved != tc.moved {
				t.Fatalf("moved = %t, %v, want %t", moved, err, tc.moved)
			}
			want := start
			if tc.moved {
				want = tip
			}
			if head := testGit(t, worktree, "rev-parse", "HEAD"); head != want {
				t.Fatalf("worktree at %s, want %s", head, want)
			}
			for _, file := range tc.script {
				path, text, _ := strings.Cut(file, "=")
				if got, err := os.ReadFile(filepath.Join(worktree, path)); err != nil || string(got) != text {
					t.Fatalf("%s = %q, %v, want %q", path, got, err, text)
				}
			}
		})
	}
}
