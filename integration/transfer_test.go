package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
)

type recordedInvocation struct {
	role      string
	cwd       string
	sessionID string
	prompt    string
	resumed   bool
}

type scriptRuntime struct {
	mu      sync.Mutex
	calls   []recordedInvocation
	handler func(ctx context.Context, req plugin.StartRequest, resumed bool, emit func(plugin.Event) error) error
}

func (r *scriptRuntime) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return r, nil
}
func (r *scriptRuntime) QualifyRuntime(context.Context, plugin.Runtime, plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	return plugin.ProbeSuiteResult{
		Passed: true, WorkspaceWrite: true, CompoundCommand: true,
		GitCommit: true, ReceiptDelivery: true, SessionCaptured: true,
	}, nil
}
func (r *scriptRuntime) Handshake() plugin.Handshake {
	return plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion}
}
func (r *scriptRuntime) Probe(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	units := 99
	return plugin.ProbeResponse{OK: true, RemainingUnits: &units, CapacityUnits: &units}, nil
}
func (r *scriptRuntime) Close() error      { return nil }
func (r *scriptRuntime) Pgid() (int, bool) { return 0, false }

func (r *scriptRuntime) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	return r.invoke(ctx, req, false, emit)
}

func (r *scriptRuntime) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	return r.invoke(ctx, req, true, emit)
}

func (r *scriptRuntime) invoke(ctx context.Context, req plugin.StartRequest, resumed bool, emit func(plugin.Event) error) error {
	r.mu.Lock()
	r.calls = append(r.calls, recordedInvocation{
		role:      req.Env["TEUET_RUN_ROLE"],
		cwd:       filepath.Clean(req.CWD),
		sessionID: req.SessionID,
		prompt:    req.Prompt,
		resumed:   resumed,
	})
	r.mu.Unlock()
	return r.handler(ctx, req, resumed, emit)
}

func (r *scriptRuntime) workerCalls() []recordedInvocation { return r.callsOf(domain.RunWorker) }

func (r *scriptRuntime) callsOf(role domain.RunRole) []recordedInvocation {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []recordedInvocation
	for _, c := range r.calls {
		if c.role == string(role) {
			out = append(out, c)
		}
	}
	return out
}

func runSh(ctx context.Context, dir, script string) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func newTransferAgent(t *testing.T, f *fleet, nodeID domain.ID, roots map[domain.ID]string, rt *scriptRuntime) nodeagent.Agent {
	t.Helper()
	cas := filepath.Join(filepath.Dir(f.path), "cas")
	client := kernelClient{f: f, node: nodePrincipal(nodeID)}
	ag := nodeagent.New(nodeagent.Config{
		NodeID:    nodeID,
		StateDir:  t.TempDir(),
		CASRoot:   cas,
		RepoRoots: roots,
		Runtimes: []nodeagent.RuntimeSpec{{
			Name:              m1Runtime,
			PoolID:            "pool-1",
			Command:           "in-process",
			ModelCapabilities: fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh),
		}},
	}, client, rt, nodeagent.NewGitWorktreeManager(t.TempDir()), f.runner(nodeID), plugin.NewCommandVerifier(cas), f.clock)
	check(t, ag.Qualify(f.ctx()))
	return ag
}

func authorizeTarget(t *testing.T, f *fleet, dossierID domain.ID, intentRev domain.Revision, target string) {
	t.Helper()
	opID := domain.SideEffectOpID(dossierID, intentRev, domain.ActionMerge, target)
	ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{dossierID},
		RootCauseKey: "side_effect_authorization:" + string(opID),
		Question:     "Authorize merge to " + target + "?", Options: []string{"approve", "deny"},
	})
	check(t, err)
	_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
	check(t, err)
}

func coordPatchOutput(t *testing.T, prompt string) string {
	t.Helper()
	var pack struct {
		Triggered []struct{ Dossier domain.Dossier }
	}
	idx := strings.Index(prompt, "{\"")
	if idx < 0 {
		t.Fatalf("coordinator prompt missing JSON pack:\n%s", prompt)
	}
	check(t, json.NewDecoder(strings.NewReader(prompt[idx:])).Decode(&pack))
	d := pack.Triggered[0].Dossier
	return fmt.Sprintf(`[{"dossier_id":%q,"base_rev":%d,"decision":"patch","brief":"Address the finding"}]`, d.ID, d.Rev)
}

func TestWorkerContinuationEndToEnd(t *testing.T) {
	t.Parallel()

	t.Run("two rejections go on in the session of the author and of the reviewer", func(t *testing.T) {
		t.Parallel()
		f := newFleet(t)
		f.setCap(1000)
		g := newGitRepo(t)
		g.commit("base")
		repo := f.registerRepo(g)
		node := f.registerNode("node-alice", []domain.ID{repo.ID})
		f.reportProbe(node.ID, "pool-1", 99, true, "", nil)

		tier := domain.ComplexityM
		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"work.txt"}}},
			Intent: domain.IntentDraft{
				Goal:       "Deliver alice's change after review",
				Acceptance: []domain.Check{{ID: "chk-1", Kind: domain.CheckProbe, Spec: "true", Required: true}},
			},
		})
		check(t, err)

		var workerRound, reviewRound int
		var heads []string // the commit each review saw
		rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
			switch req.Env["TEUET_RUN_ROLE"] {
			case string(domain.RunWorker):
				workerRound++
				_ = emit(plugin.Event{SessionID: "sess-alice"})
				_ = emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}})
				if err := runSh(ctx, req.CWD, fmt.Sprintf(`echo "round %d" >> work.txt && git add work.txt && git commit --quiet -m "round %d"`, workerRound, workerRound)); err != nil {
					return err
				}
				_ = emit(plugin.Event{Output: fmt.Sprintf("alice completed round %d", workerRound)})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			case string(domain.RunReviewer):
				reviewRound++
				_ = emit(plugin.Event{SessionID: "sess-bob"})
				_ = emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}})
				reviewer := gitRepo{t: t, root: req.CWD}
				heads = append(heads, reviewer.run("rev-parse", "HEAD"))
				equal(t, "clean directory", reviewer.run("status", "--porcelain", "--ignored"), "")
				check(t, os.WriteFile(filepath.Join(req.CWD, "left-behind.txt"), nil, 0o600))
				if reviewRound <= 2 {
					_ = emit(plugin.Event{Output: fmt.Sprintf("Finding: ordinary | goal_unmet | 99 | work.txt:1 | bob asks for round %d\nReview-Disposition: request_changes", reviewRound+1)})
				} else {
					_ = emit(plugin.Event{Output: "Checked work.txt:1.\nReview-Disposition: approve"})
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			case string(domain.RunCoordinator):
				_ = emit(plugin.Event{Output: coordPatchOutput(t, req.Prompt)})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			default:
				return fmt.Errorf("unexpected role %q", req.Env["TEUET_RUN_ROLE"])
			}
		}}
		ag := newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root}, rt)

		for range 20 {
			f.advance(coord.CoalesceWindow)
			f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
			f.sweep()
			worked, err := ag.RunOnce(f.ctx())
			check(t, err)
			if reviewRound == 3 && !worked {
				break
			}
		}

		workers := rt.workerCalls()
		if len(workers) != 3 {
			for _, r := range f.runs(d.ID) {
				t.Logf("run %s role=%s outcome=%v errClass=%q errMsg=%q", r.ID, r.Role, r.Outcome, r.ErrorClass, r.ErrorMessage)
			}
			t.Logf("dossier state=%s waiting=%s", f.dossier(d.ID).State, f.dossier(d.ID).WaitingOn)
			for _, se := range f.viewDossier(d.ID).SideEffects {
				t.Logf("se %s target=%s state=%s reason=%q", se.OpID, se.Target, se.State, se.Reason)
			}
			for _, ev := range f.audit() {
				if ev.DossierID != nil && *ev.DossierID == d.ID && (ev.Kind == domain.EventRunCompleted || ev.Kind == domain.EventSideEffectFenceRejected) {
					t.Logf("ev %s entity=%s reason=%q changes=%+v", ev.Kind, ev.EntityID, ev.Detail.ReasonCode, ev.Detail.Changes)
				}
			}
		}
		equal(t, "worker starts", len(workers), 3)
		reviews := rt.callsOf(domain.RunReviewer)
		equal(t, "review rounds", len(reviews), 3)
		for i := range 3 {
			for session, call := range map[string]recordedInvocation{"sess-alice": workers[i], "sess-bob": reviews[i]} {
				first := map[string]recordedInvocation{"sess-alice": workers[0], "sess-bob": reviews[0]}[session]
				if call.resumed != (i > 0) || i > 0 && call.sessionID != session || call.cwd != first.cwd {
					t.Fatalf("round %d = %+v, want it in session %s and directory %s", i+1, call, session, first.cwd)
				}
			}
			if i == 0 {
				continue
			}
			if want := fmt.Sprintf("bob asks for round %d", i+1); !strings.Contains(workers[i].prompt, want) || !strings.Contains(reviews[i].prompt, want) {
				t.Fatalf("round %d leaves out the finding %q:\n%s\n%s", i+1, want, workers[i].prompt, reviews[i].prompt)
			}
			for _, want := range []string{"This is the session of your last review", "git diff " + heads[i-1] + " " + heads[i]} {
				if !strings.Contains(reviews[i].prompt, want) {
					t.Fatalf("review %d lacks %q:\n%s", i+1, want, reviews[i].prompt)
				}
			}
		}
		equal(t, "dossier state", f.dossier(d.ID).State, domain.DossierConfirmed)
	})

	t.Run("failed check and merge conflict continue the session", func(t *testing.T) {
		t.Parallel()
		f := newFleet(t)
		f.setCap(1000)
		g := newGitRepo(t)
		g.commit("base")
		repo := f.registerRepo(g)
		node := f.registerNode("node-alice", []domain.ID{repo.ID})
		f.reportProbe(node.ID, "pool-1", 99, true, "", nil)

		tier := domain.ComplexityS
		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"work.txt", "ready.txt"}}},
			Intent: domain.IntentDraft{
				Goal:       "Write work.txt and ready.txt",
				Acceptance: []domain.Check{{ID: "chk-ready", Kind: domain.CheckProbe, Spec: "test -f ready.txt", Required: true}},
			},
		})
		check(t, err)
		authorizeTarget(t, f, d.ID, d.Intent.Rev, "refs/heads/main")

		var workerRound int
		rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
			if req.Env["TEUET_RUN_ROLE"] == string(domain.RunCoordinator) {
				_ = emit(plugin.Event{Output: coordPatchOutput(t, req.Prompt)})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			if req.Env["TEUET_RUN_ROLE"] == string(domain.RunReviewer) {
				_ = emit(plugin.Event{Output: "Checked work.txt:1.\nReview-Disposition: approve"})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			workerRound++
			_ = emit(plugin.Event{SessionID: "sess-alice-cont"})
			_ = emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}})
			switch workerRound {
			case 1:
				// Omit ready.txt so the required probe check fails.
				if err := runSh(ctx, req.CWD, `echo "alice v1" > work.txt && git add work.txt && git commit --quiet -m "v1"`); err != nil {
					return err
				}
			case 2:
				// Satisfy the probe check.
				if err := runSh(ctx, req.CWD, `echo ok > ready.txt && git add ready.txt && git commit --quiet -m "add ready"`); err != nil {
					return err
				}
			case 3:
				// Rebase conflict rework: incorporate main's conflicting change and keep ready.txt.
				if err := runSh(ctx, req.CWD, `git reset --hard refs/heads/main && echo "alice+bob" > work.txt && echo ok > ready.txt && git add work.txt ready.txt && git commit --quiet -m "resolved"`); err != nil {
					return err
				}
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
		}}
		ag := newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root}, rt)

		// Round 1: worker delivers without ready.txt -> verifier fails (including flake retry) -> L2 patches -> queues worker rework.
		for range 12 {
			f.advance(coord.CoalesceWindow)
			f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
			f.sweep()
			worked, err := ag.RunOnce(f.ctx())
			check(t, err)
			if len(rt.workerCalls()) == 2 {
				break
			}
			if !worked && f.dossier(d.ID).WaitingOn == domain.WaitNone {
				break
			}
		}
		if len(rt.workerCalls()) != 2 {
			for _, r := range f.runs(d.ID) {
				t.Logf("run %s role=%s outcome=%v errClass=%q errMsg=%q", r.ID, r.Role, r.Outcome, r.ErrorClass, r.ErrorMessage)
			}
			t.Logf("dossier state=%s waiting=%s", f.dossier(d.ID).State, f.dossier(d.ID).WaitingOn)
			for _, se := range f.viewDossier(d.ID).SideEffects {
				t.Logf("se %s target=%s state=%s reason=%q", se.OpID, se.Target, se.State, se.Reason)
			}
			for _, ev := range f.audit() {
				if ev.DossierID != nil && *ev.DossierID == d.ID && (ev.Kind == domain.EventRunCompleted || ev.Kind == domain.EventSideEffectFenceRejected) {
					t.Logf("ev %s entity=%s reason=%q changes=%+v", ev.Kind, ev.EntityID, ev.Detail.ReasonCode, ev.Detail.Changes)
				}
			}
		}
		equal(t, "round 2 worker ran after failed check", len(rt.workerCalls()), 2)

		// Verifier passes on round 2 delivery -> queues merge.
		f.sweep()
		worked, err := ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "round 2 verifier", worked, true)

		// Move main with a conflicting edit to work.txt before merge runs.
		check(t, os.WriteFile(filepath.Join(g.root, "work.txt"), []byte("bob conflict\n"), 0o644))
		g.run("add", "work.txt")
		g.run("-c", "core.hooksPath=/dev/null", "commit", "-m", "bob conflict")

		// Merge hits rebase conflict -> sendBack queues worker rework -> round 3 worker resumes.
		for range 6 {
			f.sweep()
			worked, err = ag.RunOnce(f.ctx())
			check(t, err)
			if !worked || len(rt.workerCalls()) == 3 {
				break
			}
		}

		workers := rt.workerCalls()
		equal(t, "worker rounds", len(workers), 3)
		if workers[0].resumed || workers[0].sessionID != "" {
			t.Fatalf("round 1 = %+v, want initial Start", workers[0])
		}
		if !workers[1].resumed || workers[1].sessionID != "sess-alice-cont" || workers[1].cwd != workers[0].cwd {
			t.Fatalf("round 2 after failed check = %+v, want Resume of sess-alice-cont in %q", workers[1], workers[0].cwd)
		}
		if !strings.Contains(workers[1].prompt, "chk-ready") {
			t.Fatalf("round 2 delta missing failed check:\n%s", workers[1].prompt)
		}
		if !workers[2].resumed || workers[2].sessionID != "sess-alice-cont" || workers[2].cwd != workers[0].cwd {
			t.Fatalf("round 3 after merge conflict = %+v, want Resume of sess-alice-cont in %q", workers[2], workers[0].cwd)
		}
		if !strings.Contains(workers[2].prompt, "Rebase-only rework") {
			t.Fatalf("round 3 delta missing conflict brief:\n%s", workers[2].prompt)
		}
	})

	t.Run("partial multi-repo landing keeps B checkout with uncommitted edit and full landing starts fresh", func(t *testing.T) {
		t.Parallel()
		f := newFleet(t)
		f.setCap(1000)
		gA, gB := newGitRepo(t), newGitRepo(t)
		gA.commit("base A")
		gB.commit("base B")
		repoA, repoB := f.registerRepo(gA), f.registerRepo(gB)
		node := f.registerNode("node-alice", []domain.ID{repoA.ID, repoB.ID})
		f.reportProbe(node.ID, "pool-1", 99, true, "", nil)

		tier := domain.ComplexityS
		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
			RepoTargets: []domain.RepoTarget{
				{RepoID: repoA.ID, PathsHint: []string{"a.txt"}},
				{RepoID: repoB.ID, PathsHint: []string{"b.txt"}},
			},
			Intent: domain.IntentDraft{
				Goal:       "Update repo A and repo B",
				Acceptance: []domain.Check{{ID: "chk-1", Kind: domain.CheckProbe, Spec: "true", Required: true}},
			},
		})
		check(t, err)
		authorizeTarget(t, f, d.ID, d.Intent.Rev, merge.RepositoryTarget(repoA.ID, "refs/heads/main"))
		authorizeTarget(t, f, d.ID, d.Intent.Rev, merge.RepositoryTarget(repoB.ID, "refs/heads/main"))

		var cwdA1, cwdB1, cwdB2, sawWIPB, cwdA3, cwdB3 string
		var bCalls int
		rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
			if req.Env["TEUET_RUN_ROLE"] == string(domain.RunReviewer) {
				_ = emit(plugin.Event{Output: "Checked 1-checkout/a.txt:1 and 2-checkout/b.txt:1.\nReview-Disposition: approve"})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			forRepoA := strings.Contains(req.Prompt, string(repoA.ID)) && strings.Contains(req.Prompt, "implement only the changes for repository "+string(repoA.ID))
			if forRepoA {
				if cwdA1 == "" {
					cwdA1 = filepath.Clean(req.CWD)
					if err := runSh(ctx, req.CWD, `echo "alice A1" > a.txt && git add a.txt && git commit --quiet -m "A1"`); err != nil {
						return err
					}
				} else {
					cwdA3 = filepath.Clean(req.CWD)
					if err := runSh(ctx, req.CWD, `echo "alice A3" >> a.txt && git add a.txt && git commit --quiet -m "A3"`); err != nil {
						return err
					}
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			bCalls++
			switch bCalls {
			case 1:
				cwdB1 = filepath.Clean(req.CWD)
				if err := runSh(ctx, req.CWD, `echo "alice B1" > b.txt && git add b.txt && git commit --quiet -m "B1"`); err != nil {
					return err
				}
				// Leave an uncommitted edit in B's checkout.
				if err := os.WriteFile(filepath.Join(req.CWD, "wip-b.txt"), []byte("alice uncommitted edit in B\n"), 0o644); err != nil {
					return err
				}
			case 2:
				cwdB2 = filepath.Clean(req.CWD)
				if data, err := os.ReadFile(filepath.Join(req.CWD, "wip-b.txt")); err == nil {
					sawWIPB = string(data)
				}
				tipB := gB.run("rev-parse", "refs/heads/main")
				if err := runSh(ctx, req.CWD, fmt.Sprintf(`git reset --hard %s && echo "alice+bob B2" > b.txt && git add b.txt && git commit --quiet -m "B2 resolved"`, tipB)); err != nil {
					return err
				}
			case 3:
				cwdB3 = filepath.Clean(req.CWD)
				if err := runSh(ctx, req.CWD, `echo "alice B3" >> b.txt && git add b.txt && git commit --quiet -m "B3"`); err != nil {
					return err
				}
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
		}}
		ag := newTransferAgent(t, f, node.ID, map[domain.ID]string{repoA.ID: gA.root, repoB.ID: gB.root}, rt)

		// Round 1: worker delivers A and B -> pre-merge verifier passes.
		f.sweep()
		worked, err := ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "round 1 worker", worked, true)
		// Small items are reviewed too: run the pre-merge review and verifier, whichever comes first.
		for range 2 {
			f.sweep()
			worked, err = ag.RunOnce(f.ctx())
			check(t, err)
			equal(t, "round 1 review or verifier", worked, true)
		}

		// Introduce a conflicting commit on B's main so A lands and B conflicts.
		check(t, os.WriteFile(filepath.Join(gB.root, "b.txt"), []byte("bob conflict B\n"), 0o644))
		gB.run("add", "b.txt")
		gB.run("-c", "core.hooksPath=/dev/null", "commit", "-m", "bob conflict B")

		// Merge runs: A commits, B conflicts -> queues worker rework for B.
		f.sweep()
		worked, err = ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "partial merge", worked, true)

		// Round 2: worker for B must reuse B's previous checkout and find wip-b.txt.
		f.sweep()
		worked, err = ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "round 2 worker for B", worked, true)
		if cwdB2 == "" || cwdB2 != cwdB1 {
			t.Fatalf("after partial landing B checkout changed: before=%q after=%q", cwdB1, cwdB2)
		}
		if sawWIPB != "alice uncommitted edit in B\n" {
			t.Fatalf("B uncommitted edit = %q, want %q", sawWIPB, "alice uncommitted edit in B\n")
		}

		// Now verifier and merge land B as well and close the delivery.
		bothLanded := func() bool {
			n := 0
			for _, se := range f.viewDossier(d.ID).SideEffects {
				if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted {
					n++
				}
			}
			return n == 2
		}
		for range 10 {
			f.sweep()
			worked, err = ag.RunOnce(f.ctx())
			check(t, err)
			if bothLanded() || !worked {
				break
			}
		}
		equal(t, "both repositories landed", bothLanded(), true)

		// Start a later round after full landing via goal revision: must get fresh worktrees.
		cur, err := f.l0.ReopenDossier(f.ctx(), owner, kernel.ReopenRequest{DossierID: d.ID, Reason: "Follow-up after full landing", Evidence: []string{"b.txt"}})
		check(t, err)
		_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{
			DossierID: cur.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating,
			Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{
				Goal: "Follow-up after full landing",
				Acceptance: append(append([]domain.Check{}, cur.Intent.Acceptance...),
					domain.Check{ID: "chk-2", Kind: domain.CheckProbe, Spec: "test -f a.txt || test -f b.txt", Required: true}),
			}},
		})
		check(t, err)
		f.sweep()
		worked, err = ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "post-landing worker", worked, true)
		if cwdA3 == "" || cwdA3 == cwdA1 {
			t.Fatalf("after full landing repo A did not get a fresh worktree: old=%q new=%q", cwdA1, cwdA3)
		}
		if cwdB3 == "" || cwdB3 == cwdB1 {
			t.Fatalf("after full landing repo B did not get a fresh worktree: old=%q new=%q", cwdB1, cwdB3)
		}
	})

	t.Run("partial landing revised to keep only unlanded repo still keeps its checkout", func(t *testing.T) {
		t.Parallel()
		f := newFleet(t)
		f.setCap(1000)
		gA, gB := newGitRepo(t), newGitRepo(t)
		gA.commit("base A")
		gB.commit("base B")
		repoA, repoB := f.registerRepo(gA), f.registerRepo(gB)
		node := f.registerNode("node-alice", []domain.ID{repoA.ID, repoB.ID})
		f.reportProbe(node.ID, "pool-1", 99, true, "", nil)

		tier := domain.ComplexityS
		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
			RepoTargets: []domain.RepoTarget{
				{RepoID: repoA.ID, PathsHint: []string{"a.txt"}},
				{RepoID: repoB.ID, PathsHint: []string{"b.txt"}},
			},
			Intent: domain.IntentDraft{
				Goal:       "Update repo A and repo B",
				Acceptance: []domain.Check{{ID: "chk-1", Kind: domain.CheckProbe, Spec: "true", Required: true}},
			},
		})
		check(t, err)
		authorizeTarget(t, f, d.ID, d.Intent.Rev, merge.RepositoryTarget(repoA.ID, "refs/heads/main"))
		authorizeTarget(t, f, d.ID, d.Intent.Rev, merge.RepositoryTarget(repoB.ID, "refs/heads/main"))

		var cwdB1, cwdB2, sawWIPB string
		var bCalls int
		rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
			if req.Env["TEUET_RUN_ROLE"] == string(domain.RunReviewer) {
				_ = emit(plugin.Event{Output: "Checked 1-checkout/a.txt:1 and 2-checkout/b.txt:1.\nReview-Disposition: approve"})
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			if strings.Contains(req.Prompt, string(repoA.ID)) && strings.Contains(req.Prompt, "implement only the changes for repository "+string(repoA.ID)) {
				if err := runSh(ctx, req.CWD, `echo "alice A1" > a.txt && git add a.txt && git commit --quiet -m "A1"`); err != nil {
					return err
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			bCalls++
			switch bCalls {
			case 1:
				cwdB1 = filepath.Clean(req.CWD)
				if err := runSh(ctx, req.CWD, `echo "alice B1" > b.txt && git add b.txt && git commit --quiet -m "B1"`); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(req.CWD, "wip-b.txt"), []byte("alice uncommitted edit in B\n"), 0o644); err != nil {
					return err
				}
			case 2:
				cwdB2 = filepath.Clean(req.CWD)
				if data, err := os.ReadFile(filepath.Join(req.CWD, "wip-b.txt")); err == nil {
					sawWIPB = string(data)
				}
				tipB := gB.run("rev-parse", "refs/heads/main")
				if err := runSh(ctx, req.CWD, fmt.Sprintf(`git reset --hard %s && echo "alice+bob B2" > b.txt && git add b.txt && git commit --quiet -m "B2 resolved"`, tipB)); err != nil {
					return err
				}
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
		}}
		ag := newTransferAgent(t, f, node.ID, map[domain.ID]string{repoA.ID: gA.root, repoB.ID: gB.root}, rt)

		// Round 1: worker delivers A and B -> pre-merge verifier passes.
		f.sweep()
		worked, err := ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "round 1 worker", worked, true)
		// Small items are reviewed too: run the pre-merge review and verifier, whichever comes first.
		for range 2 {
			f.sweep()
			worked, err = ag.RunOnce(f.ctx())
			check(t, err)
			equal(t, "round 1 review or verifier", worked, true)
		}

		// Introduce a conflicting commit on B's main so A lands and B conflicts.
		check(t, os.WriteFile(filepath.Join(gB.root, "b.txt"), []byte("bob conflict B\n"), 0o644))
		gB.run("add", "b.txt")
		gB.run("-c", "core.hooksPath=/dev/null", "commit", "-m", "bob conflict B")

		// Merge runs: A commits, B conflicts -> queues worker rework.
		f.sweep()
		worked, err = ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "partial merge", worked, true)

		// Before the replacement is leased, revise the item to keep only B.
		cur := f.dossier(d.ID)
		onlyB := []domain.RepoTarget{{RepoID: repoB.ID, PathsHint: []string{"b.txt"}}}
		_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{
			DossierID: cur.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating,
			Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{
				Intent:      &domain.IntentDraft{Goal: "Finish only repo B", Acceptance: cur.Intent.Acceptance},
				RepoTargets: &onlyB,
			},
		})
		check(t, err)

		// Replacement worker for B must still reuse B's checkout and keep wip-b.txt.
		f.sweep()
		worked, err = ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "revised worker for B", worked, true)
		if cwdB2 == "" || cwdB2 != cwdB1 {
			t.Fatalf("after partial landing + revision to B only, B checkout changed: before=%q after=%q", cwdB1, cwdB2)
		}
		if sawWIPB != "alice uncommitted edit in B\n" {
			t.Fatalf("B uncommitted edit = %q, want %q", sawWIPB, "alice uncommitted edit in B\n")
		}
	})
}
