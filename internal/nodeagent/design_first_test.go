package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestWorkerDesignRequestSucceedsWithoutCommit(t *testing.T) {
	repoRoot := testRepository(t)
	casRoot := t.TempDir()
	wtMgr := NewGitWorktreeManager(t.TempDir())
	rt := &fakeRuntime{
		startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			return emit(plugin.Event{Output: "Approach: add one pure helper.\nRisks: none.\n" + dispatch.DesignReviewRequestLine})
		},
	}
	a := &agent{
		cfg:       Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repoRoot}},
		runtimes:  map[string]plugin.Runtime{"fake": rt},
		specs:     map[string]RuntimeSpec{"fake": {Name: "fake"}},
		worktrees: wtMgr,
	}
	dossierID := domain.ID("d-1")
	run := domain.Run{ID: "r-design", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1, IntentRev: 1}
	pull := kernel.PullLeaseResult{
		Leased: true, Run: &run, Brief: "Write a one-page design.", DesignRun: true,
		RepoIDs: []domain.ID{"repo-1"}, BaseRefs: map[domain.ID]string{"repo-1": "HEAD"},
		PathClaims: []domain.PathClaim{{RepoID: "repo-1", DossierID: dossierID, RunID: run.ID}},
	}
	receipt := a.executeWorkerRun(t.Context(), run, pull)
	if receipt.Outcome != domain.RunSucceeded {
		t.Fatalf("outcome = %s (%s), want succeeded", receipt.Outcome, receipt.ErrorMessage)
	}
	if receipt.DeliverySHA256 != nil {
		t.Fatalf("DeliverySHA256 = %v, want nil", receipt.DeliverySHA256)
	}
	foundDesign := false
	for _, art := range receipt.Artifacts {
		if art.Type == domain.ArtifactDesign && art.Size > 0 {
			foundDesign = true
		}
	}
	if !foundDesign {
		t.Fatalf("expected ArtifactDesign in receipt, got %+v", receipt.Artifacts)
	}
}

func TestWorkerDesignRequestRejectsDirtyRepo(t *testing.T) {
	repoRoot := testRepository(t)
	casRoot := t.TempDir()
	wtMgr := NewGitWorktreeManager(t.TempDir())
	rt := &fakeRuntime{
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := os.WriteFile(filepath.Join(req.CWD, "dirty.txt"), []byte("oops"), 0o644); err != nil {
				t.Errorf("write dirty file: %v", err)
			}
			return emit(plugin.Event{Output: "Approach: edit files.\n" + dispatch.DesignReviewRequestLine})
		},
	}
	a := &agent{
		cfg:       Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repoRoot}},
		runtimes:  map[string]plugin.Runtime{"fake": rt},
		specs:     map[string]RuntimeSpec{"fake": {Name: "fake"}},
		worktrees: wtMgr,
	}
	dossierID := domain.ID("d-1")
	run := domain.Run{ID: "r-dirty", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1, IntentRev: 1}
	pull := kernel.PullLeaseResult{
		Leased: true, Run: &run, Brief: "Write a one-page design.", DesignRun: true,
		RepoIDs: []domain.ID{"repo-1"}, BaseRefs: map[domain.ID]string{"repo-1": "HEAD"},
		PathClaims: []domain.PathClaim{{RepoID: "repo-1", DossierID: dossierID, RunID: run.ID}},
	}
	receipt := a.executeWorkerRun(t.Context(), run, pull)
	if receipt.Outcome != domain.RunFailed || !strings.Contains(receipt.ErrorMessage, "touched the repository") {
		t.Fatalf("got outcome=%s msg=%q, want failure for dirty repo", receipt.Outcome, receipt.ErrorMessage)
	}
}

func TestWorkerDesignRunRejectsCommit(t *testing.T) {
	repoRoot := testRepository(t)
	casRoot := t.TempDir()
	wtMgr := NewGitWorktreeManager(t.TempDir())
	rt := &fakeRuntime{
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := os.WriteFile(filepath.Join(req.CWD, "premature.txt"), []byte("code"), 0o644); err != nil {
				t.Errorf("write file: %v", err)
			}
			gitIn(t, req.CWD, "add", "premature.txt")
			gitIn(t, req.CWD, "commit", "-m", "premature code commit")
			return emit(plugin.Event{Output: "Committed code anyway."})
		},
	}
	a := &agent{
		cfg:       Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repoRoot}},
		runtimes:  map[string]plugin.Runtime{"fake": rt},
		specs:     map[string]RuntimeSpec{"fake": {Name: "fake"}},
		worktrees: wtMgr,
	}
	dossierID := domain.ID("d-1")
	run := domain.Run{ID: "r-commit-design", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1, IntentRev: 1}
	pull := kernel.PullLeaseResult{
		Leased: true, Run: &run, Brief: "Write a one-page design.", DesignRun: true,
		RepoIDs: []domain.ID{"repo-1"}, BaseRefs: map[domain.ID]string{"repo-1": "HEAD"},
		PathClaims: []domain.PathClaim{{RepoID: "repo-1", DossierID: dossierID, RunID: run.ID}},
	}
	receipt := a.executeWorkerRun(t.Context(), run, pull)
	if receipt.Outcome != domain.RunFailed || !strings.Contains(receipt.ErrorMessage, "touched the repository") {
		t.Fatalf("got outcome=%s msg=%q, want failure for commit during design run", receipt.Outcome, receipt.ErrorMessage)
	}
	if receipt.DeliverySHA256 != nil {
		t.Fatalf("DeliverySHA256 = %v, want nil on design-only lease", receipt.DeliverySHA256)
	}
}

func TestMultiRepoWorkerOwnDesignAndSessionContinuation(t *testing.T) {
	repo1 := testRepository(t)
	repo2 := testRepository(t)
	casRoot := t.TempDir()
	wtMgr := NewGitWorktreeManager(t.TempDir())
	phase := "design"
	rt := &fakeRuntime{
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if phase == "design" {
				if err := emit(plugin.Event{SessionID: "sess-multi"}); err != nil {
					return err
				}
				return emit(plugin.Event{Output: "Approach: coordinate repo-1 and repo-2.\n" + dispatch.DesignReviewRequestLine})
			}
			if phase == "rework" && req.SessionID != "" {
				return emit(plugin.Event{SessionID: req.SessionID, Output: "Nothing to repair in repo-1."})
			}
			if req.SessionID != "" {
				if err := os.WriteFile(filepath.Join(req.CWD, "repo1.txt"), []byte("change1"), 0o644); err != nil {
					t.Errorf("write repo1: %v", err)
				}
				gitIn(t, req.CWD, "add", "repo1.txt")
				gitIn(t, req.CWD, "commit", "-m", "repo1 change")
				return emit(plugin.Event{SessionID: req.SessionID, Output: "Done repo-1."})
			}
			if err := os.WriteFile(filepath.Join(req.CWD, "repo2.txt"), []byte("change2 "+phase), 0o644); err != nil {
				t.Errorf("write repo2: %v", err)
			}
			gitIn(t, req.CWD, "add", "repo2.txt")
			gitIn(t, req.CWD, "commit", "-m", "repo2 change")
			return emit(plugin.Event{Output: "Done repo-2."})
		},
	}
	a := &agent{
		cfg:       Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repo1, "repo-2": repo2}},
		runtimes:  map[string]plugin.Runtime{"fake": rt},
		specs:     map[string]RuntimeSpec{"fake": {Name: "fake"}},
		worktrees: wtMgr,
	}
	dossierID := domain.ID("d-multi")
	designRun := domain.Run{ID: "r-multi-design", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1, IntentRev: 1}
	designPull := kernel.PullLeaseResult{
		Leased: true, Run: &designRun, Brief: "Implement across repo-1 and repo-2.",
		RepoIDs:  []domain.ID{"repo-1", "repo-2"},
		BaseRefs: map[domain.ID]string{"repo-1": "HEAD", "repo-2": "HEAD"},
		RepoDirs: map[domain.ID]string{"repo-1": "1-repo-1", "repo-2": "2-repo-2"},
		PathClaims: []domain.PathClaim{
			{RepoID: "repo-1", DossierID: dossierID, RunID: designRun.ID},
			{RepoID: "repo-2", DossierID: dossierID, RunID: designRun.ID},
		},
	}
	rcpt1 := a.executeWorkerRun(t.Context(), designRun, designPull)
	if rcpt1.Outcome != domain.RunSucceeded {
		t.Fatalf("multi-repo design outcome = %s (%s), want succeeded", rcpt1.Outcome, rcpt1.ErrorMessage)
	}
	if rcpt1.DeliverySHA256 != nil {
		t.Fatalf("DeliverySHA256 = %v, want nil for design request", rcpt1.DeliverySHA256)
	}
	if !hasDesignArtifact(rcpt1.Artifacts) {
		t.Fatalf("expected ArtifactDesign in receipt, got %+v", rcpt1.Artifacts)
	}
	if rcpt1.SessionID != "sess-multi" {
		t.Fatalf("SessionID = %q, want sess-multi", rcpt1.SessionID)
	}

	// Now continue to code after design review: repo-1 resumes sess-multi, repo-2 starts fresh.
	phase = "code"
	codeRun := domain.Run{
		ID: "r-multi-code", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake",
		LeaseEpoch: 1, IntentRev: 1,
		SessionID: "sess-multi", ResumeNodeID: "node-1", ResumeRunID: designRun.ID,
		ResumeBriefDelta: dispatch.DesignContinueDelta(1, domain.DecisionApprove, ""),
	}
	codePull := designPull
	codePull.Run = &codeRun
	codePull.PathClaims = []domain.PathClaim{
		{RepoID: "repo-1", DossierID: dossierID, RunID: codeRun.ID},
		{RepoID: "repo-2", DossierID: dossierID, RunID: codeRun.ID},
	}
	rcpt2 := a.executeWorkerRun(t.Context(), codeRun, codePull)
	if rcpt2.Outcome != domain.RunSucceeded {
		t.Fatalf("multi-repo code continuation outcome = %s (%s), want succeeded", rcpt2.Outcome, rcpt2.ErrorMessage)
	}
	if rcpt2.DeliverySHA256 == nil || len(rcpt2.RepoDeliveries) != 2 {
		t.Fatalf("expected 2 repo deliveries, got sha=%v deliveries=%+v", rcpt2.DeliverySHA256, rcpt2.RepoDeliveries)
	}
	if rcpt2.SessionID != "sess-multi" {
		t.Fatalf("continuation receipt SessionID = %q, want sess-multi", rcpt2.SessionID)
	}
	if cause, tried := rcpt2.Shortcuts[domain.ShortcutResume]; !tried || cause != "" {
		t.Errorf("continuation tried %v, cause %q, want a resume that worked", tried, cause)
	}
	if len(rt.resumeReqs) != 1 || rt.resumeReqs[0].SessionID != "sess-multi" || !strings.Contains(rt.resumeReqs[0].Prompt, "repository repo-1") {
		t.Fatalf("expected repo-1 to resume sess-multi with repo scope note, got %+v", rt.resumeReqs)
	}
	if len(rt.startReqs) != 2 || rt.startReqs[1].SessionID != "" || !strings.Contains(rt.startReqs[1].Prompt, "repository repo-2") {
		t.Fatalf("expected repo-2 to start fresh with repo scope note, got %+v", rt.startReqs)
	}

	// next is the round after prev, with the commits of its delivery and the given repositories open.
	next := func(id domain.ID, prevID domain.ID, prev kernel.RunReceipt, open ...domain.PathClaim) kernel.RunReceipt {
		t.Helper()
		run := codeRun
		run.ID, run.ResumeRunID, run.SessionID, run.WorktreePath = id, prevID, prev.SessionID, prev.WorktreePath
		pull := codePull
		pull.Run, pull.PathClaims, pull.DeliverySHA256s = &run, open, map[domain.ID]domain.Hash{}
		for _, rd := range prev.RepoDeliveries {
			pull.DeliverySHA256s[rd.RepoID] = rd.CommitSHA256
		}
		pull.Transfer.WorktreeRunIDs = []domain.ID{prevID, codeRun.ID, designRun.ID}
		receipt := a.executeWorkerRun(t.Context(), run, pull)
		if receipt.Outcome != domain.RunSucceeded {
			t.Fatalf("%s: outcome = %s (%s), want succeeded", id, receipt.Outcome, receipt.ErrorMessage)
		}
		return receipt
	}

	// A rejection of repo-2 only: repo-1 goes on, repeats its commit and keeps its session.
	phase = "rework"
	rcpt3 := next("r-multi-rework", codeRun.ID, rcpt2, codePull.PathClaims...)
	if len(rt.resumeReqs) != 2 || rt.resumeReqs[1].SessionID != "sess-multi" || rcpt3.SessionID != "sess-multi" {
		t.Fatalf("rework: resumes %+v, receipt session %q, want sess-multi", rt.resumeReqs, rcpt3.SessionID)
	}

	// repo-1 has landed, so repo-2 is the first part now. The session is of another directory.
	phase = "landed"
	next("r-multi-landed", "r-multi-rework", rcpt3, codePull.PathClaims[1])
	if len(rt.resumeReqs) != 2 || rt.startReqs[len(rt.startReqs)-1].CWD != rt.startReqs[1].CWD {
		t.Fatalf("after the landing: resumes %+v, starts %+v, want a new session in the directory of repo-2", rt.resumeReqs, rt.startReqs)
	}
}

func TestDesignReviewDispositions(t *testing.T) {
	repoRoot := testRepository(t)
	casRoot := t.TempDir()
	wtMgr := NewGitWorktreeManager(t.TempDir())
	for _, tc := range []struct {
		name, output string
		wantDecision domain.Decision
		wantReason   string
	}{
		{"approve", "Simple and complete.\nReview-Disposition: approve", domain.DecisionApprove, ""},
		{"request_changes", "Drop the extra layer.\nReview-Disposition: request_changes", domain.DecisionReject, "Drop the extra layer."},
		{"goal_wrong", "The two checks contradict each other.\nReview-Disposition: goal_wrong", domain.DecisionModify, "The two checks contradict each other."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{
				startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
					return emit(plugin.Event{Output: tc.output})
				},
			}
			a := &agent{
				cfg:       Config{NodeID: "node-1", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo-1": repoRoot}},
				runtimes:  map[string]plugin.Runtime{"fake": rt},
				specs:     map[string]RuntimeSpec{"fake": {Name: "fake"}},
				worktrees: wtMgr,
			}
			dossierID := domain.ID("d-1")
			run := domain.Run{ID: domain.ID("r-rev-" + tc.name), DossierID: &dossierID, Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1, IntentRev: 1}
			pull := kernel.PullLeaseResult{
				Leased: true, Run: &run, Brief: "Review design.", DesignReview: true,
				ReviewArtifact: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				RepoIDs:        []domain.ID{"repo-1"}, BaseRefs: map[domain.ID]string{"repo-1": "HEAD"},
			}
			receipt := a.executeRuntimeRun(t.Context(), run, pull, a.repoRoots())
			if receipt.Outcome != domain.RunSucceeded {
				t.Fatalf("outcome = %s (%s), want succeeded", receipt.Outcome, receipt.ErrorMessage)
			}
			if receipt.Review == nil || receipt.Review.Decision != tc.wantDecision || receipt.Review.Reason != tc.wantReason {
				t.Fatalf("review = %+v, want decision=%s reason=%q", receipt.Review, tc.wantDecision, tc.wantReason)
			}
		})
	}
}
