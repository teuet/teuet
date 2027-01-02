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
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestUnchangedWorkerDelivery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                       string
		amend                      []string
		reject, advance, failAgain bool
	}{
		{name: "same commit"},
		{name: "final check", failAgain: true},
		{name: "date-only amend", amend: []string{"--no-edit", "--date=2001-01-01T00:00:00Z"}},
		{name: "replay after rejecting review", reject: true, advance: true},
		{name: "replay on repaired base", advance: true},
		{name: "replay fails the same check", advance: true, failAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			casRoot := t.TempDir()
			x := newExternalDrill(t, "", casRoot)
			x.bind("fake=" + externalProject)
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
			x.equal("unchanged delivery stays blocked", after.State, domain.DossierRunning)
			x.equal("one charged rework", domain.ReworkAttempts(after), 1)
			attempt := after.Attempts[len(after.Attempts)-1]
			if !slices.Contains(attempt.RunIDs, worker.Run.ID) || !strings.Contains(attempt.Approach, answer) || attempt.CountsAgainstBudget {
				t.Fatalf("attempt did not record the unchanged answer: %+v", attempt)
			}
			x.idle(domain.RunWorker)
			x.idle(domain.RunVerifier)
			if tc.reject {
				x.pass(x.node, coord.CoalesceWindow)
				wake := x.pull(domain.RunCoordinator)
				for _, want := range []string{answer, "The guide omits the command."} {
					if !strings.Contains(wake.Brief, want) {
						t.Fatalf("coordinator brief missing %q: %s", want, wake.Brief)
					}
				}
			} else {
				checkStoppedWake(x, answer)
			}
		})
	}
}

func TestWorkerHandsInEarlierDelivery(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"steer", "new goal", "reopen", "unread message", "message rework", "human rejection"} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()
			casRoot := t.TempDir()
			x := newExternalDrill(t, "", casRoot)
			x.node.cfg.CASRoot = casRoot
			x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			x.node.verifier = plugin.NewCommandVerifier(casRoot)
			objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
			x.ok(err)
			d := x.create("Document the command", domain.Check{ID: "status", Kind: domain.CheckProbe, Spec: "git status", Required: true})
			commit := x.commit(x.main(), "docs/guide.md=Instructions")
			testGit(t, x.root, "branch", "fixture-delivery", commit)

			const answer = "The guide already covers the command."
			runWorker := func(edit func(plugin.StartRequest)) (*domain.Run, kernel.RunReceipt) {
				rt := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					edit(req)
					if err := emit(plugin.Event{Output: answer}); err != nil {
						return err
					}
					return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
				}}
				if cause == "unread message" {
					// The worker delivers before the node acknowledges the injection.
					rt.hs.Capabilities = []string{plugin.CapabilityInject}
				}
				x.node.runtimes["fake"] = rt
				lease := x.pull(domain.RunWorker)
				receipt := x.node.executeRun(x.ctx, *lease.Run, lease)
				x.finish(lease.Run, receipt)
				return lease.Run, receipt
			}
			say := func(note string, rework bool) {
				_, err := x.l0.ApplySteer(x.ctx, x.owner, steer.Request{
					DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
					Payload: domain.SteerPayload{Note: &note, Rework: rework},
				})
				x.ok(err)
			}
			_, first := runWorker(func(req plugin.StartRequest) {
				testGit(t, req.CWD, "fetch", "--no-tags", "--", x.root, "fixture-delivery")
				testGit(t, req.CWD, "reset", "--hard", commit)
				if cause == "unread message" {
					say("Check whether the guide covers the command.", false)
				}
			})
			if first.DeliverySHA256 == nil {
				t.Fatalf("initial delivery failed: %s", first.ErrorMessage)
			}
			artifact := *first.DeliverySHA256
			if cause != "unread message" {
				verifier := x.pull(domain.RunVerifier)
				x.finish(verifier.Run, x.node.executeRun(x.ctx, *verifier.Run, verifier))
				if cause == "steer" {
					for range 2 {
						x.finish(x.pull(domain.RunReviewer).Run, kernel.RunReceipt{
							Outcome: domain.RunFailed, ErrorClass: "failure",
						})
					}
				} else {
					review, err := objects.Put(x.ctx, domain.ArtifactReview, 1, "evidence", []byte("review"))
					x.ok(err)
					x.finish(x.pull(domain.RunReviewer).Run, kernel.RunReceipt{
						Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{review},
						Review: &kernel.ReviewDisposition{ArtifactSHA256: artifact, Decision: domain.DecisionApprove},
					})
				}
			}

			switch cause {
			case "steer":
				x.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: ptr("Read the guide against the command help.")})
			case "message rework":
				say("Check whether the guide covers the command.", true)
			case "new goal":
				x.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Document how to use the command"}})
			case "reopen":
				_, landed := x.merge()
				x.equal("merge outcome", landed.Outcome, domain.RunSucceeded)
				x.equal("confirmed", x.dossier(d).State, domain.DossierConfirmed)
				_, err := x.l0.ReopenDossier(x.ctx, x.owner, kernel.ReopenRequest{
					DossierID: d.ID, Reason: "Check whether the guide still covers the command", Evidence: []string{commit},
				})
				x.ok(err)
			case "human rejection":
				x.rework(d)
				x.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: ptr("Read the rejection and check the guide.")})
			}
			_, unchanged := runWorker(func(req plugin.StartRequest) {
				if cause == "reopen" {
					x.equal("fresh checkout is at the target", testGit(t, req.CWD, "rev-parse", "HEAD"), x.main())
				}
				if cause == "steer" {
					testGit(t, req.CWD, "commit", "--allow-empty", "-m", "No changes")
				}
			})
			after := x.dossier(d)
			if cause == "human rejection" {
				x.equal("rejected delivery stays in work", after.State, domain.DossierRunning)
				runWorker(func(plugin.StartRequest) {})
				x.equal("second rejected answer stays in work", x.dossier(d).State, domain.DossierRunning)
				x.idle(domain.RunVerifier)
				return
			}
			x.equal("unchanged answer returned the delivery", after.State, domain.DossierDelivered)
			x.equal("same artifact", after.Delivery.ArtifactSHA256, artifact)
			x.equal("current goal revision", after.Delivery.IntentRev, after.Intent.Rev)
			x.equal("no new commit", unchanged.DeliverySHA256, (*domain.Hash)(nil))
			x.idle(domain.RunWorker)
			switch cause {
			case "steer":
				x.idle(domain.RunVerifier)
				x.pull(domain.RunReviewer)
			case "message rework":
				x.idle(domain.RunVerifier)
				x.idle(domain.RunReviewer)
			default:
				verifier := x.pull(domain.RunVerifier)
				x.finish(verifier.Run, x.node.executeRun(x.ctx, *verifier.Run, verifier))
				x.pull(domain.RunReviewer)
			}

			say("Check the guide once more.", true)
			runWorker(func(plugin.StartRequest) {})
			x.equal("second answer stays in work", x.dossier(d).State, domain.DossierRunning)
			x.idle(domain.RunWorker)
			x.idle(domain.RunVerifier)
			x.pass(x.node, coord.CoalesceWindow)
			wake := x.pull(domain.RunCoordinator)
			if !strings.Contains(wake.Brief, string(domain.WakeWorkerStopped)) || !strings.Contains(wake.Brief, answer) {
				t.Fatalf("coordinator did not get the second answer: %s", wake.Brief)
			}
		})
	}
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

func TestMessageOnlyAmendIsANewDelivery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fresh bool
	}{
		{name: "resumed worktree"},
		{name: "fresh replayed worktree", fresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			casRoot := t.TempDir()
			x := newExternalDrill(t, "", casRoot)
			x.bind("fake=" + externalProject)
			x.node.cfg.CASRoot = casRoot
			x.node.verifier = plugin.NewCommandVerifier(casRoot)
			x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
			x.ok(err)

			d := x.create("Document the command",
				domain.Check{ID: "status", Kind: domain.CheckProbe, Spec: "git status", Required: true})

			runWorker := func(edit func(plugin.StartRequest)) (kernel.PullLeaseResult, kernel.RunReceipt) {
				x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					edit(req)
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				}}
				lease := x.pull(domain.RunWorker)
				return lease, x.node.executeRun(x.ctx, *lease.Run, lease)
			}

			const oldMsg = "Make the authority table..."
			const newMsg = "Make the authority table green"
			var firstOID string
			first, initialReceipt := runWorker(func(req plugin.StartRequest) {
				writeFile(t, req.CWD, "docs/guide.md", "Instructions\n")
				testGit(t, req.CWD, "add", "docs/guide.md")
				testGit(t, req.CWD, "commit", "-m", oldMsg)
				firstOID = testGit(t, req.CWD, "rev-parse", "HEAD")
			})
			if initialReceipt.DeliverySHA256 == nil {
				t.Fatalf("initial worker did not deliver: %+v", initialReceipt)
			}
			x.finish(first.Run, initialReceipt)
			firstArtifact := *initialReceipt.DeliverySHA256

			verifier := x.pull(domain.RunVerifier)
			x.finish(verifier.Run, x.node.executeRun(x.ctx, *verifier.Run, verifier))

			// Reviewer rejects the initial commit because of its commit message.
			reviewLease := x.pull(domain.RunReviewer)
			var firstReviewedOID, firstReviewedMsg string
			x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				firstReviewedOID = testGit(t, req.CWD, "rev-parse", "HEAD")
				firstReviewedMsg = strings.TrimSpace(testGit(t, req.CWD, "log", "-1", "--format=%B", "HEAD"))
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}}
			_ = x.node.executeRun(x.ctx, *reviewLease.Run, reviewLease)
			x.equal("initial reviewer HEAD", firstReviewedOID, firstOID)
			x.equal("initial reviewer message", firstReviewedMsg, oldMsg)

			reviewArt, err := objects.Put(x.ctx, domain.ArtifactReview, 1, "evidence", []byte("review"))
			x.ok(err)
			x.finish(reviewLease.Run, kernel.RunReceipt{
				Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{reviewArt},
				Review: &kernel.ReviewDisposition{
					ArtifactSHA256: firstArtifact, Decision: domain.DecisionReject,
					Findings: []domain.ReviewFinding{{
						Location: "docs/guide.md:1", Reach: domain.ReachOrdinary, Effect: domain.EffectGoalUnmet,
						FixLines: ptr(1), Scenario: "Commit subject must not end with ellipsis.",
					}},
				},
			})

			if tc.fresh {
				// Simulate a fresh worktree on moved main so replayEarlierDelivery runs.
				moved := x.commit(x.main(), "other.txt=advance main")
				testGit(t, x.root, "merge", "--ff-only", moved)
				x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			}

			// Rework only amends the commit message (same tree, same parent).
			var amendedOID string
			rework, reworkReceipt := runWorker(func(req plugin.StartRequest) {
				testGit(t, req.CWD, "-c", "core.hooksPath="+os.DevNull, "commit", "--amend", "-m", newMsg)
				amendedOID = testGit(t, req.CWD, "rev-parse", "HEAD")
			})
			if reworkReceipt.Outcome != domain.RunSucceeded || reworkReceipt.DeliverySHA256 == nil {
				t.Fatalf("message-only amend was not delivered: outcome=%s err=%q", reworkReceipt.Outcome, reworkReceipt.ErrorMessage)
			}
			newArtifact := *reworkReceipt.DeliverySHA256
			if newArtifact == firstArtifact {
				t.Fatalf("expected a new delivery artifact, still got %s", newArtifact)
			}
			recordedOID, err := plugin.ReadCommit(casRoot, newArtifact)
			x.ok(err)
			x.equal("recorded amended commit", recordedOID, amendedOID)
			x.finish(rework.Run, reworkReceipt)

			after := x.dossier(d)
			x.equal("item returned to delivered", after.State, domain.DossierDelivered)
			x.equal("current delivery updated", after.Delivery.ArtifactSHA256, newArtifact)

			verifier2 := x.pull(domain.RunVerifier)
			x.finish(verifier2.Run, x.node.executeRun(x.ctx, *verifier2.Run, verifier2))

			// Reviewer must check out the new commit and see the rewritten message.
			reviewLease2 := x.pull(domain.RunReviewer)
			x.equal("reviewer artifact", reviewLease2.ReviewArtifact, newArtifact)
			var reviewedOID, reviewedMsg string
			x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				reviewedOID = testGit(t, req.CWD, "rev-parse", "HEAD")
				reviewedMsg = strings.TrimSpace(testGit(t, req.CWD, "log", "-1", "--format=%B", "HEAD"))
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			}}
			_ = x.node.executeRun(x.ctx, *reviewLease2.Run, reviewLease2)
			x.equal("reviewer checked out amended commit", reviewedOID, amendedOID)
			x.equal("reviewer sees new commit message", reviewedMsg, newMsg)
		})
	}
}

func TestUnchangedReworkSaysSo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		humanRejection bool
		dateOnlyAmend  bool
		nodeReplay     bool
	}{
		{name: "review rejection unchanged"},
		{name: "review rejection date-only amend", dateOnlyAmend: true},
		{name: "review rejection node replay", nodeReplay: true},
		{name: "human rejection unchanged", humanRejection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			casRoot := t.TempDir()
			x := newExternalDrill(t, "", casRoot)
			x.bind("fake=" + externalProject)
			x.node.cfg.CASRoot = casRoot
			x.node.verifier = plugin.NewCommandVerifier(casRoot)
			x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
			x.ok(err)

			d := x.create("Document the command",
				domain.Check{ID: "status", Kind: domain.CheckProbe, Spec: "git status", Required: true})

			runWorker := func(edit func(plugin.StartRequest)) (kernel.PullLeaseResult, kernel.RunReceipt, string) {
				var prompt string
				x.node.runtimes["fake"] = &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					prompt = req.Prompt
					edit(req)
					if err := emit(plugin.Event{Output: "Checked again; nothing changed."}); err != nil {
						return err
					}
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				}}
				lease := x.pull(domain.RunWorker)
				return lease, x.node.executeRun(x.ctx, *lease.Run, lease), prompt
			}

			first, initialReceipt, _ := runWorker(func(req plugin.StartRequest) {
				writeFile(t, req.CWD, "docs/guide.md", "Instructions\n")
				testGit(t, req.CWD, "add", "docs/guide.md")
				testGit(t, req.CWD, "commit", "-m", "Add guide")
			})
			if initialReceipt.DeliverySHA256 == nil {
				t.Fatalf("initial delivery failed: %+v", initialReceipt)
			}
			x.finish(first.Run, initialReceipt)
			artifact := *initialReceipt.DeliverySHA256

			verifier := x.pull(domain.RunVerifier)
			x.finish(verifier.Run, x.node.executeRun(x.ctx, *verifier.Run, verifier))

			reviewArt, err := objects.Put(x.ctx, domain.ArtifactReview, 1, "evidence", []byte("review"))
			x.ok(err)
			if tc.humanRejection {
				x.finish(x.pull(domain.RunReviewer).Run, kernel.RunReceipt{
					Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{reviewArt},
					Review: &kernel.ReviewDisposition{ArtifactSHA256: artifact, Decision: domain.DecisionApprove},
				})
				x.rework(d)
				x.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: ptr("Rewrite the guide.")})
			} else {
				x.finish(x.pull(domain.RunReviewer).Run, kernel.RunReceipt{
					Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{reviewArt},
					Review: &kernel.ReviewDisposition{
						ArtifactSHA256: artifact, Decision: domain.DecisionReject,
						Findings: []domain.ReviewFinding{{
							Location: "docs/guide.md:1", Reach: domain.ReachOrdinary, Effect: domain.EffectGoalUnmet,
							FixLines: ptr(1), Scenario: "The guide omits the command.",
						}},
					},
				})
			}

			if tc.nodeReplay {
				// Fresh worktree so the node itself replays the earlier delivery with new timestamps.
				x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			}

			// Rework changes nothing (or only timestamps).
			rework, reworkReceipt, _ := runWorker(func(req plugin.StartRequest) {
				if tc.dateOnlyAmend {
					testGit(t, req.CWD, "-c", "core.hooksPath="+os.DevNull, "commit", "--amend", "--no-edit", "--date=2001-01-01T00:00:00Z")
				}
			})
			x.equal("no new delivery", reworkReceipt.DeliverySHA256, (*domain.Hash)(nil))
			x.equal("unchanged delivery reported", reworkReceipt.UnchangedDelivery, artifact)
			if !strings.Contains(strings.ToLower(reworkReceipt.ErrorMessage), "unchanged") {
				t.Fatalf("receipt error message does not plainly say delivery is unchanged: %q", reworkReceipt.ErrorMessage)
			}
			x.finish(rework.Run, reworkReceipt)

			after := x.dossier(d)
			x.equal("stays in running", after.State, domain.DossierRunning)
			x.equal("delivery unchanged", after.Delivery.ArtifactSHA256, artifact)
			x.idle(domain.RunReviewer)

			// The person is told plainly via an open notice that the delivery is unchanged.
			open := domain.AlertOpen
			var notices []domain.Alert
			x.ok(x.db.View(x.ctx, func(r store.Reader) error {
				alerts, err := r.Alerts(x.ctx, &open)
				for _, a := range alerts {
					if a.Kind == domain.AlertNotice && a.Addressee == x.owner.ID && slices.Contains(a.DossierIDs, d.ID) {
						notices = append(notices, a)
					}
				}
				return err
			}))
			if len(notices) == 0 || !strings.Contains(strings.ToLower(notices[0].Message), "unchanged") {
				t.Fatalf("expected open notice to owner stating delivery is unchanged, got %+v", notices)
			}

			if tc.humanRejection {
				// The continued worker is told plainly that the delivery is unchanged (not "stopped without a delivery").
				next, nextReceipt, nextPrompt := runWorker(func(req plugin.StartRequest) {
					testGit(t, req.CWD, "-c", "core.hooksPath="+os.DevNull, "commit", "--amend", "-m", "Add guide with command")
				})
				combined := next.Brief + "\n" + next.Run.ResumeBriefDelta + "\n" + nextPrompt
				if !strings.Contains(strings.ToLower(combined), "unchanged") {
					t.Fatalf("continued worker was not told plainly that the delivery is unchanged:\n%s", combined)
				}
				if nextReceipt.DeliverySHA256 == nil {
					t.Fatalf("amended delivery failed: %+v", nextReceipt)
				}
				x.finish(next.Run, nextReceipt)
				// Once a new delivery lands, the unchanged-delivery notice is cleared.
				var remaining []domain.Alert
				x.ok(x.db.View(x.ctx, func(r store.Reader) error {
					alerts, err := r.Alerts(x.ctx, &open)
					for _, a := range alerts {
						if a.Kind == domain.AlertNotice && a.Addressee == x.owner.ID && slices.Contains(a.DossierIDs, d.ID) {
							remaining = append(remaining, a)
						}
					}
					return err
				}))
				x.equal("notice cleared after new delivery", len(remaining), 0)
				return
			}
			x.pass(x.node, coord.CoalesceWindow)
			wake := x.pull(domain.RunCoordinator)
			if !strings.Contains(strings.ToLower(wake.Brief), "unchanged") {
				t.Fatalf("coordinator wake does not say delivery is unchanged: %s", wake.Brief)
			}
		})
	}
}
