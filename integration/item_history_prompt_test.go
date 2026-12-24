package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
)

type historyPromptRuntime struct {
	severalRuntime
	starts      []plugin.StartRequest
	resumes     []plugin.StartRequest
	work        int
	onSecondRun func()
}

func (r *historyPromptRuntime) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return r, nil
}

func (r *historyPromptRuntime) Start(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	if domain.RunRole(req.Env["TEUET_RUN_ROLE"]) == domain.RunWorker {
		r.starts = append(r.starts, req)
	}
	return r.run(req, emit)
}

func (r *historyPromptRuntime) Resume(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	if domain.RunRole(req.Env["TEUET_RUN_ROLE"]) == domain.RunWorker {
		r.resumes = append(r.resumes, req)
	}
	return r.run(req, emit)
}

func (r *historyPromptRuntime) run(req plugin.StartRequest, emit func(plugin.Event) error) error {
	output := "done"
	switch domain.RunRole(req.Env["TEUET_RUN_ROLE"]) {
	case domain.RunWorker:
		r.work++
		check(r.t, emit(plugin.Event{SessionID: fmt.Sprintf("sess-%d", r.work)}))
		if r.onSecondRun == nil {
			check(r.t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
		} else if r.work == 2 {
			// Simulate an approach steer arriving while the worker is active so L0 calls
			// resumeWorkerWithApproach with a live predecessor session.
			r.onSecondRun()
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}
		g := gitRepo{t: r.t, root: req.CWD}
		check(r.t, os.WriteFile(filepath.Join(req.CWD, "alice.txt"), fmt.Appendf(nil, "round %d\n", r.work), 0o600))
		g.run("add", "alice.txt")
		g.run("commit", "--quiet", "-m", fmt.Sprintf("round %d", r.work))
		check(r.t, emit(plugin.Event{
			Output:   "done",
			Approach: fmt.Sprintf("Changed: round %d change.\nDecision: kept simple.\nEvidence: ok\nRisk: none", r.work),
		}))
	case domain.RunReviewer:
		output = "Finding: ordinary | goal_unmet | 1 | alice.txt:1 | leading tabs are dropped\nReview-Disposition: request_changes"
	}
	check(r.t, emit(plugin.Event{Output: output}))
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
}

// TestRuntimePromptHistoryAndCorrectionOnce exercises the real L0 (resumeWorkerWithApproach)
// -> dispatch (renderLeaseBrief) -> nodeagent (resumePrompt) -> runtime Start/Resume path for
// both a successful resume and a fresh start after vendor failover.
func TestRuntimePromptHistoryAndCorrectionOnce(t *testing.T) {
	const correction = "Preserve leading tabs in alice.txt"
	for _, tc := range []struct {
		name        string
		failover    bool
		wantResumes int
		wantStarts  int
	}{
		{"successful resume keeps history once and correction once", false, 1, 1},
		{"fresh start after vendor failover keeps history once and correction once", true, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g := newGitRepo(t)
			g.commit("base")
			repo := f.registerRepo(g)
			node, err := f.l0.RegisterNode(f.ctx(), owner, kernel.RegisterNodeRequest{
				ID: "node", Owner: owner.ID, TokenHash: tokenHash("tok-hist"),
				AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{repo.ID},
				Runtimes: []string{"claude", "codex"}, QuotaSharing: domain.QuotaTeamPool,
			})
			check(t, err)
			for _, p := range []struct{ id, rt, model string }{
				{"pool-claude", "claude", "sonnet-4"},
				{"pool-codex", "codex", "gpt-5"},
			} {
				_, err := f.l0.ReportProbe(f.ctx(), nodePrincipal(node.ID), kernel.ReportProbeRequest{
					NodeID: node.ID, PoolID: domain.ID(p.id), Runtime: p.rt, Vendor: p.rt, OK: true, Models: []string{p.model},
				})
				check(t, err)
			}
			tier := domain.ComplexityM
			d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
				KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
				RepoTargets:          []domain.RepoTarget{{RepoID: repo.ID}},
				RequiredCapabilities: []string{"claude/sonnet-4"},
				Intent: domain.IntentDraft{
					Title: "Normalize alice.txt", Goal: "Normalize alice.txt",
					Acceptance: []domain.Check{{ID: "ok", Kind: domain.CheckProbe, Required: true, Spec: "true"}},
				},
			})
			check(t, err)

			rt := &historyPromptRuntime{severalRuntime: severalRuntime{t: t}}
			if tc.failover {
				rt.onSecondRun = func() {
					for _, run := range f.runs(d.ID) {
						if run.Role == domain.RunWorker && run.EndedAt == nil {
							_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(node.ID), kernel.HeartbeatRequest{
								NodeID: node.ID,
								Leases: []domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, SessionID: "sess-2"}},
							})
							check(t, err)
						}
					}
					cur := f.dossier(d.ID)
					corr := correction
					_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
						DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
						Payload: domain.SteerPayload{Approach: &corr},
					})
					check(t, err)
					cur = f.dossier(d.ID)
					caps := []string{"codex/gpt-5"}
					_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{
						DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
						Payload: domain.SteerPayload{RequiredCapabilities: &caps},
					})
					check(t, err)
				}
			}

			cas := filepath.Join(filepath.Dir(f.path), "cas")
			ag := nodeagent.New(nodeagent.Config{
				NodeID: node.ID, CASRoot: cas, RepoRoots: map[domain.ID]string{repo.ID: g.root},
				Runtimes: []nodeagent.RuntimeSpec{
					{Name: "claude", Command: "claude", PoolID: "pool-claude", ModelCapabilities: []domain.ModelCapability{{Name: "sonnet-4", Tier: domain.TierMid}}},
					{Name: "codex", Command: "codex", PoolID: "pool-codex", ModelCapabilities: []domain.ModelCapability{{Name: "gpt-5", Tier: domain.TierMid}}},
				},
			}, kernelClient{f: f, node: nodePrincipal(node.ID)}, rt, nil,
				nodeagent.NewGitWorktreeManager(t.TempDir()), f.runner(node.ID), plugin.NewCommandVerifier(cas), f.clock)
			check(t, ag.Qualify(t.Context()))

			// Round 1: claude worker delivers with closing lines, then reviewer rejects -> WaitL2.
			for range 12 {
				f.sweep()
				worked, err := ag.RunOnce(f.ctx())
				check(t, err)
				if !worked && len(f.dossier(d.ID).Attempts) >= 1 && f.dossier(d.ID).WaitingOn == domain.WaitL2 {
					break
				}
			}
			equal(t, "round 1 starts", len(rt.starts), 1)

			// Round 2 goes on in the session of round 1, or onSecondRun steers it to another vendor, whose
			// round 3 starts new.
			cur := f.dossier(d.ID)
			initRework := correction
			if tc.failover {
				initRework = "Retry with cleaner parser"
			}
			_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{
				DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
				Payload: domain.SteerPayload{Approach: &initRework},
			})
			check(t, err)

			for range 8 {
				f.sweep()
				worked, err := ag.RunOnce(f.ctx())
				if err != nil && !strings.Contains(err.Error(), "stale lease") {
					check(t, err)
				}
				if len(rt.starts)+len(rt.resumes) == tc.wantStarts+tc.wantResumes || (!worked && err == nil) {
					break
				}
			}
			equal(t, "resumes", len(rt.resumes), tc.wantResumes)
			equal(t, "starts", len(rt.starts), tc.wantStarts)

			var prompt string
			if tc.failover {
				prompt = rt.starts[2].Prompt
			} else {
				prompt = rt.resumes[0].Prompt
			}
			if got := strings.Count(prompt, "--- BEGIN ITEM HISTORY ---"); got != 1 {
				t.Fatalf("BEGIN ITEM HISTORY count = %d, want 1\nprompt:\n%s", got, prompt)
			}
			if got := strings.Count(prompt, "--- END ITEM HISTORY ---"); got != 1 {
				t.Fatalf("END ITEM HISTORY count = %d, want 1\nprompt:\n%s", got, prompt)
			}
			if got := strings.Count(prompt, "Changed: round 1 change."); got != 1 {
				t.Fatalf("round 1 closing count = %d, want 1\nprompt:\n%s", got, prompt)
			}
			if got := strings.Count(prompt, correction); got != 1 {
				t.Fatalf("correction count = %d, want 1\nprompt:\n%s", got, prompt)
			}
			if strings.Index(prompt, correction) < strings.Index(prompt, "--- END ITEM HISTORY ---") {
				t.Fatalf("active correction must stand apart after END ITEM HISTORY:\n%s", prompt)
			}
		})
	}
}
