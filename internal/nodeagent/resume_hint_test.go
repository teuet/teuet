package nodeagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// TestSteerRevisedRunResumesPriorSessionOnSameNode covers the resume hint L0 copies onto the
// next worker run it creates on a steer, rework, or wall/lease-loss provenance (SPEC §8.7): a predecessor run's session id and node, and a resume delta brief instead of the
// full one. When the hinted node is the one that actually pulls the lease and the
// predecessor's worktree is still there, the node resumes the session in that same worktree
// with the delta as its prompt rather than starting fresh.
func TestSteerRevisedRunResumesPriorSessionOnSameNode(t *testing.T) {
	for _, tc := range []struct {
		name, baseRef         string
		priorLines, wantLines int
	}{
		{name: "full large change", baseRef: "refs/heads/main", priorLines: 250, wantLines: 251},
		{name: "full small change", baseRef: "refs/heads/main", priorLines: 1, wantLines: 2},
		{name: "absent base", priorLines: 250},
		{name: "unresolvable base", baseRef: "refs/heads/missing", priorLines: 250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkResumedDelivery(t, tc.baseRef, tc.priorLines, tc.wantLines)
		})
	}
}

func checkResumedDelivery(t *testing.T, baseRef string, priorLines, wantLines int) {
	t.Helper()
	repo := testRepository(t)
	wm := NewGitWorktreeManager(t.TempDir())
	dossierID := domain.ID("d-1")

	// The predecessor run (session S, node node-1) already prepared this worktree before an
	// approach steer revoked it; L0 copies its session and node onto the replacement run.
	predecessor, err := wm.Prepare(t.Context(), repo, dossierID, "run-A", false, "")
	if err != nil {
		t.Fatal(err)
	}

	base := testGit(t, repo, "rev-parse", "refs/heads/main")
	if err := os.WriteFile(filepath.Join(predecessor.Path, "prior.txt"), []byte(strings.Repeat("previous work\n", priorLines)), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, predecessor.Path, "add", "prior.txt")
	testGit(t, predecessor.Path, "commit", "-m", "predecessor")
	var tip string
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := os.WriteFile(filepath.Join(req.CWD, "new.txt"), []byte("new work\n"), 0600); err != nil {
				return err
			}
			testGit(t, req.CWD, "add", "new.txt")
			testGit(t, req.CWD, "commit", "-m", "resumed")
			tip = testGit(t, req.CWD, "rev-parse", "HEAD")
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	run := domain.Run{
		ID: "run-B", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
		SessionID: "S", ResumeNodeID: "node-1", ResumeRunID: "run-A", ResumeBriefDelta: "Intent rev 2\nTry a narrower fix.",
	}
	var refs map[domain.ID]string
	if baseRef != "" {
		refs = map[domain.ID]string{"repo-1": baseRef}
	}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
		Leased: true, BaseRefs: refs, Run: &run, Brief: "the full original brief", PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
	}}}
	ag := New(Config{
		NodeID: "node-1", CASRoot: t.TempDir(), RepoRoots: map[domain.ID]string{"repo-1": repo},
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
	}, client, host, &fakeKeystore{}, wm, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}

	if len(rt.startReqs) != 0 || len(rt.resumeReqs) != 1 {
		t.Fatalf("expected one Resume and no Start, got start=%d resume=%d", len(rt.startReqs), len(rt.resumeReqs))
	}
	got := rt.resumeReqs[0]
	if got.SessionID != "S" {
		t.Fatalf("Resume SessionID = %q, want %q", got.SessionID, "S")
	}
	if got.Prompt != run.ResumeBriefDelta {
		t.Fatalf("Resume prompt = %q, want the steer delta %q", got.Prompt, run.ResumeBriefDelta)
	}
	if filepath.Clean(got.CWD) != filepath.Clean(predecessor.Path) {
		t.Fatalf("Resume CWD = %q, want the predecessor worktree %q", got.CWD, predecessor.Path)
	}

	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipt = %+v, want a successful completion", client.receipts)
	}
	receipt := client.receipts[0]
	if receipt.DeliverySHA256 == nil {
		t.Fatal("missing delivery commit")
	}
	lines := 0
	patch := false
	for _, stat := range receipt.FileStats {
		lines += stat.Added + stat.Deleted
	}
	for _, art := range receipt.Artifacts {
		patch = patch || art.Type == domain.ArtifactPatch
	}
	var proof domain.Hash
	if wantLines > 0 {
		proof = merge.PatchIdentity(t.Context(), repo, base, tip)
		if proof == "" {
			t.Fatal("fixture has no patch identity")
		}
	}
	if lines != wantLines || patch != (wantLines > 0) || receipt.PatchIdentity != proof {
		t.Fatalf("delivery has %d changed lines, patch=%t, proof=%q; want %d lines, proof=%q", lines, patch, receipt.PatchIdentity, wantLines, proof)
	}
}

// TestResumeHintFallsBackToFreshSessionOffNode covers the resume hint's fallback: when the
// node that pulls the lease is not the hint's node, or the predecessor's worktree is no
// longer there, the node starts fresh with the full brief and the delta, and ignores the prefilled session
// id (SPEC §8.7).
func TestResumeHintFallsBackToFreshSessionOffNode(t *testing.T) {
	tests := []struct {
		name         string
		resumeNodeID domain.ID
		prepare      bool // whether the predecessor's worktree is actually prepared on disk
	}{
		{name: "a different node pulls the lease", resumeNodeID: "node-M", prepare: true},
		{name: "the hinted node's worktree was reclaimed", resumeNodeID: "node-1", prepare: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := testRepository(t)
			wm := NewGitWorktreeManager(t.TempDir())
			dossierID := domain.ID("d-1")
			if tc.prepare {
				if _, err := wm.Prepare(t.Context(), repo, dossierID, "run-A", false, ""); err != nil {
					t.Fatal(err)
				}
			}

			rt := &fakeRuntime{
				probeResp: plugin.ProbeResponse{OK: true},
				startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					testGit(t, req.CWD, "commit", "--allow-empty", "-m", "fresh")
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				},
			}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
			}
			run := domain.Run{
				ID: "run-B", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
				SessionID: "S", ResumeNodeID: tc.resumeNodeID, ResumeRunID: "run-A", ResumeBriefDelta: "a delta that must not be used",
			}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Brief: "the full original brief", PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
			}}}
			ag := New(Config{
				NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
			}, client, host, &fakeKeystore{}, wm, nil, nil, fixedClock{baseTime})

			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			worked, err := ag.RunOnce(t.Context())
			if !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}

			if len(rt.resumeReqs) != 0 || len(rt.startReqs) != 1 {
				t.Fatalf("expected one Start and no Resume, got start=%d resume=%d", len(rt.startReqs), len(rt.resumeReqs))
			}
			got := rt.startReqs[0]
			if got.SessionID != "" {
				t.Fatalf("Start SessionID = %q, want empty (fresh session)", got.SessionID)
			}
			if got.Prompt != "the full original brief\n\na delta that must not be used" {
				t.Fatalf("Start prompt = %q, want the full brief and the delta", got.Prompt)
			}

			if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
				t.Fatalf("receipt = %+v, want a successful completion", client.receipts)
			}
		})
	}
}

// A resume that ends with an error before any Output, Progress or Usage event means the
// vendor no longer knows the session: one new start in the same run and worktree with the
// full brief and the delta. A second failure is an environment failure, and a resume that
// failed after progress is not restarted (SPEC §8.7).
func TestFailedResumeStartsFresh(t *testing.T) {
	const brief, delta = "the full original brief", "Intent rev 2\nbob found a gap"
	for _, tc := range []struct {
		name          string
		resume, start func(emit func(plugin.Event) error) error
		wantStarts    int
		wantOutcome   domain.RunOutcome
		wantClass     string
	}{
		{"new start succeeds", failSilently, finish, 1, domain.RunSucceeded, ""},
		{"new start fails too", failSilently, failSilently, 1, domain.RunFailed, string(plugin.ErrorEnvironment)},
		{"resume failed after progress", func(emit func(plugin.Event) error) error {
			_ = emit(plugin.Event{Progress: "working"})
			return errors.New("lost")
		}, finish, 0, domain.RunFailed, string(plugin.ErrorEnvironment)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testRepository(t)
			wm := NewGitWorktreeManager(t.TempDir())
			dossierID := domain.ID("d-1")
			predecessor, err := wm.Prepare(t.Context(), repo, dossierID, "run-A", false, "")
			if err != nil {
				t.Fatal(err)
			}
			rt := &fakeRuntime{
				probeResp: plugin.ProbeResponse{OK: true},
				startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					if req.SessionID != "" {
						return tc.resume(emit)
					}
					return tc.start(emit)
				},
			}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
			}
			run := domain.Run{
				ID: "run-B", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
				SessionID: "S", ResumeNodeID: "node-1", ResumeRunID: "run-A", ResumeBriefDelta: delta,
			}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Brief: brief, PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
			}}}
			ag := New(Config{
				NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
			}, client, host, &fakeKeystore{}, wm, nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}

			if len(rt.resumeReqs) != 1 || len(rt.startReqs) != tc.wantStarts {
				t.Fatalf("resumes=%d starts=%d, want 1 and %d", len(rt.resumeReqs), len(rt.startReqs), tc.wantStarts)
			}
			if rt.resumeReqs[0].Prompt != delta {
				t.Fatalf("resume prompt = %q, want delta %q", rt.resumeReqs[0].Prompt, delta)
			}
			if tc.wantStarts == 1 {
				got := rt.startReqs[0]
				if got.SessionID != "" || got.Prompt != brief+"\n\n"+delta || filepath.Clean(got.CWD) != filepath.Clean(predecessor.Path) {
					t.Fatalf("new start = %+v, want no session, brief and delta, in the predecessor worktree", got)
				}
			}
			if len(client.receipts) != 1 {
				t.Fatalf("receipts = %+v", client.receipts)
			}
			if r := client.receipts[0]; r.Outcome != tc.wantOutcome || r.ErrorClass != tc.wantClass {
				t.Fatalf("receipt = %+v, want outcome %v class %q", r, tc.wantOutcome, tc.wantClass)
			}
		})
	}
}

// Reusing the predecessor worktree without a session (for example after L0 dropped a foreign
// session at lease) must start with the full brief and the delta; only a real resume with a
// session gets the delta alone (SPEC §8.7).
func TestResumeHintPromptWithReusedWorktree(t *testing.T) {
	const brief, delta = "the full original brief", "Intent rev 2\nbob found a gap"
	for _, tc := range []struct {
		name       string
		sessionID  string
		wantPrompt string
	}{
		{"empty session starts with full brief and delta", "", brief + "\n\n" + delta},
		{"kept session resumes with delta only", "S", delta},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testRepository(t)
			wm := NewGitWorktreeManager(t.TempDir())
			dossierID := domain.ID("d-1")
			predecessor, err := wm.Prepare(t.Context(), repo, dossierID, "run-A", false, "")
			if err != nil {
				t.Fatal(err)
			}
			rt := &fakeRuntime{
				probeResp: plugin.ProbeResponse{OK: true},
				startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					testGit(t, req.CWD, "commit", "--allow-empty", "-m", "work")
					return finish(emit)
				},
			}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd": rt},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
			}
			run := domain.Run{
				ID: "run-B", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1", LeaseEpoch: 1,
				SessionID: tc.sessionID, ResumeNodeID: "node-1", ResumeRunID: "run-A", ResumeBriefDelta: delta,
			}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Brief: brief, PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
			}}}
			ag := New(Config{
				NodeID: "node-1", RepoRoots: map[domain.ID]string{"repo-1": repo},
				Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
			}, client, host, &fakeKeystore{}, wm, nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}

			var got plugin.StartRequest
			if tc.sessionID == "" {
				if len(rt.startReqs) != 1 || len(rt.resumeReqs) != 0 {
					t.Fatalf("starts=%d resumes=%d, want 1 and 0", len(rt.startReqs), len(rt.resumeReqs))
				}
				got = rt.startReqs[0]
			} else {
				if len(rt.resumeReqs) != 1 || len(rt.startReqs) != 0 {
					t.Fatalf("resumes=%d starts=%d, want 1 and 0", len(rt.resumeReqs), len(rt.startReqs))
				}
				got = rt.resumeReqs[0]
			}
			if got.SessionID != tc.sessionID || got.Prompt != tc.wantPrompt || filepath.Clean(got.CWD) != filepath.Clean(predecessor.Path) {
				t.Fatalf("req = %+v, want session %q prompt %q in %q", got, tc.sessionID, tc.wantPrompt, predecessor.Path)
			}
		})
	}
}

func failSilently(func(plugin.Event) error) error { return errors.New("unknown session") }

func finish(emit func(plugin.Event) error) error {
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
}
