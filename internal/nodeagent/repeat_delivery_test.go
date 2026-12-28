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

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestUnchangedWorkerDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		amend, reject, failAgain bool
	}{
		{name: "same commit"},
		{name: "message-only amend", amend: true},
		{name: "check fails again", failAgain: true},
		{name: "rejecting review", amend: true, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			casRoot := t.TempDir()
			x := newExternalDrill(t, "fake", casRoot)
			x.node.cfg.CASRoot = casRoot
			x.node.verifier = plugin.NewCommandVerifier(casRoot)
			objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
			x.ok(err)
			x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			configPath := filepath.Join(t.TempDir(), "check.gitconfig")
			passCheck := func() {
				x.ok(os.WriteFile(configPath, []byte("[fixture]\nanswer = pass\n"), 0o600))
			}
			x.ok(os.WriteFile(configPath, []byte("!invalid config\n"), 0o600))
			d := x.create("Document the command",
				domain.Check{ID: "config", Kind: domain.CheckProbe, Spec: fmt.Sprintf("git config --file %q --get fixture.answer", filepath.ToSlash(configPath)), Required: true, Final: tc.failAgain},
				domain.Check{ID: "status", Kind: domain.CheckProbe, Spec: "git status", Required: true})
			commit := x.commit(x.main(), "docs/guide.md=Instructions")
			testGit(t, x.root, "branch", "fixture-delivery", commit)
			art, err := plugin.PutCommit(x.node.cfg.CASRoot, commit)
			x.ok(err)
			x.finish(x.pull(domain.RunWorker).Run, kernel.RunReceipt{
				Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256,
			})
			d = x.dossier(d)
			failed, passed := d.Intent.Acceptance[0], d.Intent.Acceptance[1]
			report := func(result domain.VerificationResult, withPassed bool) {
				lease := x.pull(domain.RunVerifier)
				var brief struct{ Checks []domain.Check }
				x.ok(json.Unmarshal([]byte(lease.Brief), &brief))
				want := []domain.ID{failed.ID}
				if withPassed {
					want = append(want, passed.ID)
				}
				var got []domain.ID
				for _, check := range brief.Checks {
					got = append(got, check.ID)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("verifier got checks %v, want %v", got, want)
				}
				receipt := x.node.executeRun(x.ctx, *lease.Run, lease)
				x.equal("verifier outcome", receipt.Outcome, domain.RunSucceeded)
				x.equal("number of check results", len(receipt.Probes), len(want))
				for _, p := range receipt.Probes {
					x.equal("checked delivery", p.DeliverySHA256, art.SHA256)
					x.equal("replayed check result", p.ReusedFrom, domain.Hash(""))
					expected := domain.VerificationPass
					if p.CheckID == failed.ID {
						expected = result
					}
					x.equal("check result", p.Result, expected)
				}
				x.finish(lease.Run, receipt)
			}
			initial := domain.VerificationFail
			if tc.reject {
				passCheck()
				initial = domain.VerificationPass
			}
			report(initial, true)
			if tc.reject {
				review, err := objects.Put(x.ctx, domain.ArtifactReview, 1, "evidence", []byte("review"))
				x.ok(err)
				x.finish(x.pull(domain.RunReviewer).Run, kernel.RunReceipt{
					Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{review},
					Review: &kernel.ReviewDisposition{ArtifactSHA256: art.SHA256, Decision: domain.DecisionReject,
						Findings: []domain.ReviewFinding{{
							Location: "docs/guide.md:1", Reach: domain.ReachOrdinary, Effect: domain.EffectGoalUnmet,
							FixLines: ptr(1), Scenario: "The guide omits the command.",
						}},
					},
				})
			} else if !tc.failAgain {
				report(initial, false)
			}
			patch := func(l2 kernel.PullLeaseResult) {
				t.Helper()
				current := x.dossier(d)
				decision, err := x.l0.ApplyCoordinatorDecision(x.ctx, x.node.client.(*kernelForwardingClient).actor, kernel.ApplyCoordinatorDecisionRequest{
					RunID: l2.Run.ID, LeaseEpoch: l2.Run.LeaseEpoch, Decision: domain.CoordinatorDecision{
						DossierID: d.ID, BaseRev: current.Rev, Decision: domain.CoordPatch, Brief: "Address the issue",
					},
				})
				x.ok(err)
				x.equal("L2 applied correction", decision.Applied, true)
				x.finish(l2.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded})
				x.ok(x.l0.Sweep(x.ctx))
			}
			x.pass(x.node, coord.CoalesceWindow)
			patch(x.pull(domain.RunCoordinator))

			const answer = "I checked the delivery and it should stand."
			x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				testGit(t, req.CWD, "reset", "--hard", commit)
				if tc.amend {
					testGit(t, req.CWD, "-c", "core.hooksPath="+os.DevNull, "commit", "--amend", "-m", "Same files and parent")
				}
				if err := emit(plugin.Event{Output: answer}); err != nil {
					return err
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}}
			worker := x.pull(domain.RunWorker)
			receipt := x.node.executeRun(x.ctx, *worker.Run, worker)
			x.finish(worker.Run, receipt)
			x.finish(worker.Run, receipt)
			after := x.dossier(d)
			x.equal("current delivery", after.Delivery.ArtifactSHA256, art.SHA256)
			if tc.reject {
				x.equal("item after rejecting review", after.State, domain.DossierRunning)
				x.idle(domain.RunVerifier)
				x.pull(domain.RunWorker)
				return
			}
			x.equal("item after unchanged check answer", after.State, domain.DossierDelivered)
			attempt := after.Attempts[len(after.Attempts)-1]
			if !slices.Contains(attempt.RunIDs, worker.Run.ID) || !strings.Contains(attempt.Approach, answer) || attempt.CountsAgainstBudget {
				t.Fatalf("attempt did not record the unchanged answer: %+v", attempt)
			}
			x.idle(domain.RunWorker)
			if tc.failAgain {
				report(domain.VerificationFail, false)
				x.idle(domain.RunWorker)
				x.idle(domain.RunVerifier)
				x.pass(x.node, coord.CoalesceWindow)
				wake := x.pull(domain.RunCoordinator)
				var pack coord.ContextPack
				x.ok(json.Unmarshal([]byte(wake.Brief), &pack))
				if len(pack.Triggers) != 1 || pack.Triggers[0].Cause != domain.WakeWorkerStopped || !strings.Contains(pack.Triggers[0].Detail, answer) ||
					len(pack.Triggered) != 1 || !strings.Contains(pack.Triggered[0].FailedChecks, "bad config line") {
					t.Fatalf("L2 did not get one wake with both sides: %s", wake.Brief)
				}
				patch(wake)
				second := x.pull(domain.RunWorker)
				x.finish(second.Run, x.node.executeRun(x.ctx, *second.Run, second))
				x.equal("item after a second unchanged answer", x.dossier(d).State, domain.DossierRunning)
				x.idle(domain.RunVerifier)
				x.idle(domain.RunWorker)
				return
			}
			passCheck()
			report(domain.VerificationPass, false)
			x.idle(domain.RunWorker)
			x.pull(domain.RunReviewer)
		})
	}
}
