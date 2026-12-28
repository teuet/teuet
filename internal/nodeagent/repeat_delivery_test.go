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
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

func TestUnchangedWorkerDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		amend                      []string
		reject, advance, failAgain bool
	}{
		{name: "same commit"},
		{name: "check fails again", failAgain: true},
		{name: "message-only amend", amend: []string{"-m", "Same files and parent"}},
		{name: "date-only amend", amend: []string{"--no-edit", "--date=2001-01-01T00:00:00Z"}},
		{name: "replay after rejecting review", reject: true, advance: true},
		{name: "replay on repaired base", advance: true},
		{name: "replay fails the same check", advance: true, failAgain: true},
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
			base := x.main()
			checkSpec := fmt.Sprintf("git config --file %q --get fixture.answer", filepath.ToSlash(configPath))
			if tc.advance {
				config := "invalid config"
				if tc.reject {
					config = "[fixture]\nanswer = pass"
				}
				base = x.commit(base, "check.gitconfig="+config)
				testGit(t, x.root, "merge", "--ff-only", base)
				checkSpec = "git config --file check.gitconfig --get fixture.answer"
			}
			d := x.create("Document the command",
				domain.Check{ID: "config", Kind: domain.CheckProbe, Spec: checkSpec, Required: true, Final: tc.failAgain && !tc.advance},
				domain.Check{ID: "status", Kind: domain.CheckProbe, Spec: "git status", Required: true})
			commit := x.commit(base, "docs/guide.md=Instructions")
			testGit(t, x.root, "branch", "fixture-delivery", commit)
			runWorker := func(edit func(plugin.StartRequest)) (kernel.PullLeaseResult, kernel.RunReceipt) {
				x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					edit(req)
					if err := emit(plugin.Event{Output: "I checked the delivery and it should stand."}); err != nil {
						return err
					}
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				}}
				lease := x.pull(domain.RunWorker)
				return lease, x.node.executeRun(x.ctx, *lease.Run, lease)
			}
			first, initialReceipt := runWorker(func(req plugin.StartRequest) {
				testGit(t, req.CWD, "fetch", "--no-tags", "--", x.root, "fixture-delivery")
				testGit(t, req.CWD, "reset", "--hard", commit)
			})
			if initialReceipt.DeliverySHA256 == nil {
				t.Fatalf("initial worker did not deliver: %+v", initialReceipt)
			}
			x.finish(first.Run, initialReceipt)
			artifact := *initialReceipt.DeliverySHA256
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
					x.equal("checked delivery", p.DeliverySHA256, artifact)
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
					Review: &kernel.ReviewDisposition{ArtifactSHA256: artifact, Decision: domain.DecisionReject,
						Findings: []domain.ReviewFinding{{
							Location: "docs/guide.md:1", Reach: domain.ReachOrdinary, Effect: domain.EffectGoalUnmet,
							FixLines: ptr(1), Scenario: "The guide omits the command.",
						}},
					},
				})
			} else if !tc.failAgain || tc.advance {
				report(initial, false)
			}
			if tc.advance && !tc.reject {
				// Model an approval from before required checks gated reviewer leases.
				recordEarlierApproval(x, d, artifact)
			}
			moved := base
			if tc.advance {
				change := "check.gitconfig=[fixture]\nanswer = pass"
				if tc.failAgain || tc.reject {
					change = "landing.txt=Advance main"
				}
				moved = x.commit(base, change)
				testGit(t, x.root, "merge", "--ff-only", moved)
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
			if tc.advance && tc.failAgain {
				x.steer(x.dossier(d), domain.SteerApproach, domain.SteerPayload{Approach: ptr("Address the failed check")})
			} else {
				x.pass(x.node, coord.CoalesceWindow)
				patch(x.pull(domain.RunCoordinator))
			}

			const answer = "I checked the delivery and it should stand."
			var tip string
			worker, receipt := runWorker(func(req plugin.StartRequest) {
				x.equal("worktree resumed", req.CWD, initialReceipt.WorktreePath)
				if tc.advance {
					testGit(t, req.CWD, "rebase", moved)
				}
				if len(tc.amend) > 0 {
					args := append([]string{"-c", "core.hooksPath=" + os.DevNull, "commit", "--amend"}, tc.amend...)
					testGit(t, req.CWD, args...)
				}
				tip = testGit(t, req.CWD, "rev-parse", "HEAD")
			})
			if tc.advance && !tc.reject {
				if receipt.DeliverySHA256 == nil {
					t.Fatalf("rebased worker did not deliver: %s", receipt.ErrorMessage)
				}
				previous := artifact
				artifact = *receipt.DeliverySHA256
				oid, err := plugin.ReadCommit(casRoot, artifact)
				x.ok(err)
				x.equal("recorded commit", oid, tip)
				x.equal("patch identity", receipt.PatchIdentity, initialReceipt.PatchIdentity)
				x.finish(worker.Run, receipt)
				x.finish(worker.Run, receipt)
				x.equal("current delivery", x.dossier(d).Delivery.ArtifactSHA256, artifact)
				view, err := x.l0.DossierView(x.ctx, d.ID)
				x.ok(err)
				x.equal("retained approval", view.ReviewRetainedFrom, previous)
				result := domain.VerificationPass
				if tc.failAgain {
					result = domain.VerificationFail
				}
				report(result, true)
				x.idle(domain.RunVerifier)
				x.idle(domain.RunWorker)
				x.idle(domain.RunReviewer)
				if tc.failAgain {
					checkStoppedWake(x, answer)
					x.pass(x.node, coord.CoalesceWindow)
					x.idle(domain.RunCoordinator)
				} else {
					x.pull(domain.RunMerge)
				}
				return
			}
			x.equal("no delivery", receipt.DeliverySHA256, (*domain.Hash)(nil))
			for _, oid := range []string{tip, commit, moved} {
				if !strings.Contains(receipt.ErrorMessage, oid) {
					t.Fatalf("no-delivery message lacks %s: %s", oid, receipt.ErrorMessage)
				}
			}
			x.finish(worker.Run, receipt)
			x.finish(worker.Run, receipt)
			after := x.dossier(d)
			x.equal("current delivery", after.Delivery.ArtifactSHA256, artifact)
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
				wake := checkStoppedWake(x, answer)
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

func TestRevisedGoalKeepsFinishedCommit(t *testing.T) {
	casRoot := t.TempDir()
	x := newExternalDrill(t, "fake", casRoot)
	x.node.cfg.CASRoot = casRoot
	x.node.worktrees = NewGitWorktreeManager(t.TempDir())
	d := x.create("Document the command", domain.Check{ID: "status", Kind: domain.CheckProbe, Spec: "git status", Required: true})
	runWorker := func(edit func(plugin.StartRequest)) (*domain.Run, kernel.RunReceipt) {
		x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			edit(req)
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}}
		lease := x.pull(domain.RunWorker)
		receipt := x.node.executeRun(x.ctx, *lease.Run, lease)
		x.finish(lease.Run, receipt)
		return lease.Run, receipt
	}
	commit := x.commit(x.main(), "docs/guide.md=Instructions")
	testGit(t, x.root, "branch", "fixture-delivery", commit)
	_, first := runWorker(func(req plugin.StartRequest) {
		testGit(t, req.CWD, "fetch", "--no-tags", "--", x.root, "fixture-delivery")
		testGit(t, req.CWD, "reset", "--hard", commit)
	})
	current := x.dossier(d)
	checks := append(slices.Clone(current.Intent.Acceptance), domain.Check{ID: "log", Kind: domain.CheckProbe, Spec: "git log -1", Required: true})
	x.steer(current, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Acceptance: checks}})
	x.ok(x.l0.Sweep(x.ctx))
	run, second := runWorker(func(req plugin.StartRequest) {
		x.equal("worktree resumed", req.CWD, first.WorktreePath)
	})
	x.equal("run cause", run.Cause, domain.RunCauseGoalChanged)
	if first.DeliverySHA256 == nil || second.DeliverySHA256 == nil {
		t.Fatalf("finished commit was not delivered for the revised goal: %s", second.ErrorMessage)
	}
	x.equal("delivered commit", *second.DeliverySHA256, *first.DeliverySHA256)
	x.equal("item state", x.dossier(d).State, domain.DossierDelivered)
	x.idle(domain.RunWorker)
	x.pull(domain.RunVerifier)
}

func checkStoppedWake(x *externalDrill, answer string) kernel.PullLeaseResult {
	x.t.Helper()
	x.pass(x.node, coord.CoalesceWindow)
	wake := x.pull(domain.RunCoordinator)
	var pack coord.ContextPack
	x.ok(json.Unmarshal([]byte(wake.Brief), &pack))
	if len(pack.Triggers) != 1 || pack.Triggers[0].Cause != domain.WakeWorkerStopped || !strings.Contains(pack.Triggers[0].Detail, answer) ||
		len(pack.Triggered) != 1 || !strings.Contains(pack.Triggered[0].FailedChecks, "bad config line") {
		x.t.Fatalf("L2 did not get one wake with both sides: %s", wake.Brief)
	}
	return wake
}

func recordEarlierApproval(x *externalDrill, d domain.Dossier, artifact domain.Hash) {
	x.t.Helper()
	at := x.clock.Now()
	run := domain.Run{ID: "fixture-review", DossierID: &d.ID, Role: domain.RunReviewer,
		IntentRev: d.Intent.Rev, LeaseEpoch: 1, QueuedAt: at, LeasedAt: &at, EndedAt: &at, Outcome: ptr(domain.RunSucceeded)}
	reviewer := domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
	verdict := domain.Verdict{ID: "fixture-approval", DossierID: d.ID, ArtifactSHA256: artifact,
		IntentRev: d.Intent.Rev, Decision: domain.DecisionApprove, Principal: reviewer, Provenance: domain.VerdictAgent,
		IdempotencyKey: dispatch.ReviewDispositionKey(run), CreatedAt: at}
	x.ok(x.db.Update(x.ctx, func(tx store.Tx) error {
		if err := tx.InsertRun(x.ctx, run, domain.AuditRow{EventID: "fixture-review-lease", Kind: domain.EventRunLeased,
			EntityKind: domain.EntityRun, EntityID: run.ID, DossierID: &d.ID, Actor: x.owner, At: at,
			Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{artifact}}}); err != nil {
			return err
		}
		return tx.InsertVerdict(x.ctx, verdict, domain.AuditRow{EventID: "fixture-review-verdict", Kind: domain.EventVerdictRecorded,
			EntityKind: domain.EntityVerdict, EntityID: verdict.ID, DossierID: &d.ID, Actor: reviewer, At: at,
			Detail: domain.EventDetail{ReasonCode: dispatch.ReviewDispositionCode, RelatedIDs: []domain.ID{run.ID},
				ArtifactHashes: []domain.Hash{artifact, artifact}}})
	}))
}
