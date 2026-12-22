package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestReviewWithoutConclusionIsRepeatedOnce(t *testing.T) {
	for _, approve := range []bool{true, false} {
		name := "second missing conclusion"
		if approve {
			name = "approval"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
			ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
			first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			}))(t)
			got := ff.dossier(d.ID)
			equal(t, "state", got.State, domain.DossierDelivered)
			equal(t, "rework count", got.ReworkCount, d.ReworkCount)
			equal(t, "no wake", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
			assertOneQueuedReview(t, &ff.db.tx, d)

			second := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			req := RunReceipt{RunID: second.Run.ID, LeaseEpoch: second.Run.LeaseEpoch, Outcome: domain.RunSucceeded}
			if approve {
				req.Review = &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove}
				req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			if approve {
				pullReviewFixtureRole(t, ff, domain.RunMerge)
				return
			}
			equal(t, "second missing conclusion enters rework", ff.dossier(d.ID).State, domain.DossierRunning)
			wakes := unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)
			equal(t, "one wake", len(wakes), 1)
			equal(t, "wake cause", wakes[0].Cause, domain.WakeReviewBlock)
		})
	}
}

func assertOneQueuedReview(t *testing.T, r store.Reader, d domain.Dossier) {
	t.Helper()
	var reviewers, queued int
	for _, run := range unwrap(r.Runs(t.Context(), &d.ID))(t) {
		if run.Role == domain.RunReviewer {
			reviewers++
			if run.EndedAt == nil && run.LeaseEpoch == 0 {
				queued++
			}
		}
	}
	equal(t, "reviewer runs", reviewers, 2)
	equal(t, "queued reviewer runs", queued, 1)
}

func countRunsByRole(t *testing.T, r store.Reader, id domain.ID, role domain.RunRole) (total, queued int) {
	t.Helper()
	for _, run := range unwrap(r.Runs(t.Context(), &id))(t) {
		if run.Role == role {
			total++
			if run.EndedAt == nil && run.LeaseEpoch == 0 {
				queued++
			}
		}
	}
	return total, queued
}

func TestFailedReviewIsRepeatedBeforeRework(t *testing.T) {
	for _, approve := range []bool{true, false} {
		name := "second failure"
		if approve {
			name = "approval"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
			ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
			first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch,
				Outcome: domain.RunFailed, ErrorClass: "failure",
				ErrorMessage: "review cites no changed file",
			}))(t)
			got := ff.dossier(d.ID)
			equal(t, "state after first failure", got.State, domain.DossierDelivered)
			equal(t, "rework count unchanged", got.ReworkCount, d.ReworkCount)
			equal(t, "no wake after first failure", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
			workers, _ := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
			equal(t, "no additional worker run", workers, 1)
			assertOneQueuedReview(t, &ff.db.tx, d)

			second := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			if approve {
				req := dispositionReceipt(t, *second.Run, commit.SHA256, domain.DecisionApprove)
				req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
				pullReviewFixtureRole(t, ff, domain.RunMerge)
				workers, _ = countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
				equal(t, "still no additional worker run", workers, 1)
				equal(t, "rework count still unchanged", ff.dossier(d.ID).ReworkCount, d.ReworkCount)
				return
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: second.Run.ID, LeaseEpoch: second.Run.LeaseEpoch,
				Outcome: domain.RunFailed, ErrorClass: "failure",
				ErrorMessage: "review ended abnormally",
			}))(t)
			got = ff.dossier(d.ID)
			equal(t, "second failure enters rework", got.State, domain.DossierRunning)
			equal(t, "waiting on L2", got.WaitingOn, domain.WaitL2)
			equal(t, "rework count still unchanged", got.ReworkCount, d.ReworkCount)
			workers, _ = countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
			equal(t, "no additional worker run on second failure", workers, 1)
			wakes := unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)
			equal(t, "one wake", len(wakes), 1)
			equal(t, "wake cause", wakes[0].Cause, domain.WakeReviewBlock)
		})
	}
}

func TestApprovalReopensReviewOfUnmergedDelivery(t *testing.T) {
	alice := owner
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}

	failReviewRound := func(t *testing.T, wait domain.WaitingOn, humanCheck bool) (*fleetFixture, domain.Dossier, domain.Artifact) {
		t.Helper()
		ctx := t.Context()
		ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
		svc := ff.svc.(*service)
		svc.cfg.Coord = coord.New(ff.ids)
		svc.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) {
			return true, nil
		}
		if humanCheck {
			cur := ff.dossier(d.ID)
			cur.Intent.Acceptance = append(cur.Intent.Acceptance, domain.Check{
				ID: "human-1", Kind: domain.CheckHuman, Spec: "Approve the delivery", Required: true,
			})
			put(&ff.db.tx.dossiers, d.ID, cur)
		}
		if wait == domain.WaitL3 {
			cur := ff.dossier(d.ID)
			cur.ReworkCount = dispatch.ReworkEscalationThreshold
			put(&ff.db.tx.dossiers, d.ID, cur)
		}
		first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
		completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch,
			Outcome: domain.RunFailed, ErrorClass: "failure",
		}))(t)
		second := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: second.Run.ID, LeaseEpoch: second.Run.LeaseEpoch,
			Outcome: domain.RunFailed, ErrorClass: "failure",
		}))(t)
		got := ff.dossier(d.ID)
		equal(t, "running before approval", got.State, domain.DossierRunning)
		equal(t, "waiting before approval", got.WaitingOn, wait)
		return ff, got, commit
	}

	approveBy := func(t *testing.T, ff *fleetFixture, d domain.Dossier, kind domain.VerdictProvenance) (domain.Verdict, error) {
		t.Helper()
		ctx := t.Context()
		req := VerdictRequest{
			DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
			Decision: domain.DecisionApprove, Provenance: kind, IdempotencyKey: "reopen-" + string(kind),
		}
		switch kind {
		case domain.VerdictHuman:
			return ff.svc.RecordVerdict(ctx, alice, req)
		case domain.VerdictHumanRelayed:
			req.OnBehalfOf = &alice.ID
			req.SourceMsgID = "msg-alice-1"
			req.Quote = "Re-run review for this delivery."
			return ff.svc.RecordVerdict(ctx, bob, req)
		case domain.VerdictL3Delegated:
			grant := unwrap(ff.svc.CreateGrant(ctx, alice, CreateGrantRequest{
				GranteeID: bob.ID, Scope: "verdict:approve",
			}))(t)
			req.GrantRef = string(grant.ID)
			return ff.svc.RecordVerdict(ctx, bob, req)
		default:
			t.Fatalf("unexpected provenance %q", kind)
			return domain.Verdict{}, nil
		}
	}

	for _, tc := range []struct {
		name       string
		wait       domain.WaitingOn
		provenance domain.VerdictProvenance
		humanCheck bool
	}{
		{"wait L2 human", domain.WaitL2, domain.VerdictHuman, false},
		{"wait L2 human-relayed", domain.WaitL2, domain.VerdictHumanRelayed, false},
		{"wait L2 l3-delegated keeps human check owed", domain.WaitL2, domain.VerdictL3Delegated, true},
		{"wait L3 human closes rework ask", domain.WaitL3, domain.VerdictHuman, false},
		{"wait L3 l3-delegated closes rework ask", domain.WaitL3, domain.VerdictL3Delegated, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, commit := failReviewRound(t, tc.wait, tc.humanCheck)
			reworkBefore := d.ReworkCount

			v := unwrap(approveBy(t, ff, d, tc.provenance))(t)
			after := ff.dossier(d.ID)
			equal(t, "returned to delivered", after.State, domain.DossierDelivered)
			equal(t, "no longer waiting on L2/L3", after.WaitingOn, domain.WaitNone)
			equal(t, "rework count unchanged", after.ReworkCount, reworkBefore)
			equal(t, "pending L2 wakes ended", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
			workers, _ := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
			equal(t, "no additional worker run", workers, 1)

			if tc.wait == domain.WaitL3 {
				asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
				var closedRework bool
				for _, a := range asks {
					if a.RootCauseKey == reworkCapAskPrefix+string(d.ID) {
						equal(t, "rework ask withdrawn", a.State, domain.AskWithdrawn)
						if a.AnswerVerdict == nil || *a.AnswerVerdict != v.ID {
							t.Fatalf("expected rework ask answered by %s, got %+v", v.ID, a.AnswerVerdict)
						}
						closedRework = true
					}
				}
				equal(t, "rework ask existed and closed", closedRework, true)
			}

			// Approval allows one fresh review; it does not replace review with merge.
			reviewers, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunReviewer)
			equal(t, "third reviewer queued", reviewers, 3)
			equal(t, "one queued reviewer", queued, 1)
			fresh := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			req := dispositionReceipt(t, *fresh.Run, commit.SHA256, domain.DecisionApprove)
			req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

			merge := pullReviewFixtureRole(t, ff, domain.RunMerge)
			workers, _ = countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
			equal(t, "still no additional worker run", workers, 1)
			equal(t, "rework count still unchanged", ff.dossier(d.ID).ReworkCount, reworkBefore)

			if tc.humanCheck {
				pub := reviewPublicationRequest(d, merge, commit.SHA256)
				permit := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, pub))(t)
				equal(t, "merge permit allowed", permit.Allowed, true)
				unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
					OpID: pub.OpID, RunID: pub.RunID, LeaseEpoch: pub.LeaseEpoch, LeaseNonce: pub.LeaseNonce,
					State: domain.SideEffectCommitted, ResultRef: string(commit.SHA256),
				}))(t)
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
					RunID: pub.RunID, LeaseEpoch: pub.LeaseEpoch, Outcome: domain.RunSucceeded,
				}))(t)
				// L3-delegated approval under a verdict grant still does not satisfy a human check.
				equal(t, "human check still owed", ff.dossier(d.ID).State, domain.DossierDelivered)
			}
		})
	}

	t.Run("explicit rejection keeps blocking", func(t *testing.T) {
		ctx := t.Context()
		ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
		ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
		first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
		completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

		req := dispositionReceipt(t, *first.Run, commit.SHA256, domain.DecisionReject)
		req.Review.Reason = "pkg/example.go:10 misses validation"
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:10 misses validation")}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
		cur := ff.dossier(d.ID)
		equal(t, "running after rejection", cur.State, domain.DossierRunning)
		equal(t, "waiting on L2", cur.WaitingOn, domain.WaitL2)

		unwrap(approveBy(t, ff, cur, domain.VerdictHuman))(t)
		after := ff.dossier(d.ID)
		equal(t, "still running after approval", after.State, domain.DossierRunning)
		equal(t, "still waiting on L2", after.WaitingOn, domain.WaitL2)
		equal(t, "rework count unchanged", after.ReworkCount, cur.ReworkCount)
		equal(t, "wake still pending", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 1)
		workers, _ := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
		equal(t, "no additional worker run", workers, 1)
		reviewers, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunReviewer)
		equal(t, "no fresh reviewer queued", reviewers, 1)
		equal(t, "zero queued reviewers", queued, 0)
	})

	t.Run("active worker run reports conflict", func(t *testing.T) {
		ctx := t.Context()
		ff, d, _ := failReviewRound(t, domain.WaitL2, false)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
		}))(t)
		ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
		check(t, ff.svc.Sweep(ctx))
		coordinator := pullReviewFixtureRole(t, ff, domain.RunCoordinator)
		cur := ff.dossier(d.ID)
		res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
			RunID: coordinator.Run.ID, LeaseEpoch: coordinator.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{
				DossierID: d.ID, BaseRev: cur.Rev, Decision: domain.CoordPatch, Brief: "retry the delivery",
			},
		}))(t)
		equal(t, "coordinator decision applied", res.Applied, true)
		check(t, ff.svc.Sweep(ctx))
		activeWorker := pullReviewFixtureRole(t, ff, domain.RunWorker)
		equal(t, "worker run active", activeWorker.Run.EndedAt == nil, true)

		cur = ff.dossier(d.ID)
		reworkBefore := cur.ReworkCount
		_, err := approveBy(t, ff, cur, domain.VerdictHuman)
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected conflict error for active worker run, got %v", err)
		}
		after := ff.dossier(d.ID)
		equal(t, "still running", after.State, domain.DossierRunning)
		equal(t, "rework count unchanged by rejected approval", after.ReworkCount, reworkBefore)
	})

	t.Run("active worker run after explicit rejection reports conflict", func(t *testing.T) {
		ctx := t.Context()
		ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
		ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
		first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
		completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

		req := dispositionReceipt(t, *first.Run, commit.SHA256, domain.DecisionReject)
		req.Review.Reason = "pkg/example.go:10 misses validation"
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:10 misses validation")}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
		}))(t)
		ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
		check(t, ff.svc.Sweep(ctx))
		coordinator := pullReviewFixtureRole(t, ff, domain.RunCoordinator)
		cur := ff.dossier(d.ID)
		res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
			RunID: coordinator.Run.ID, LeaseEpoch: coordinator.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{
				DossierID: d.ID, BaseRev: cur.Rev, Decision: domain.CoordPatch, Brief: "fix validation",
			},
		}))(t)
		equal(t, "coordinator decision applied", res.Applied, true)
		check(t, ff.svc.Sweep(ctx))
		activeWorker := pullReviewFixtureRole(t, ff, domain.RunWorker)
		equal(t, "worker run active", activeWorker.Run.EndedAt == nil, true)

		cur = ff.dossier(d.ID)
		_, err := approveBy(t, ff, cur, domain.VerdictHuman)
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected conflict error for active worker run after explicit rejection, got %v", err)
		}
		equal(t, "still running", ff.dossier(d.ID).State, domain.DossierRunning)
	})

	for _, tc := range []struct {
		name         string
		provenance   domain.VerdictProvenance
		withDecision bool
	}{
		{"leased coordinator finishes without decision human-relayed", domain.VerdictHumanRelayed, false},
		{"leased coordinator finishes with decision human-relayed", domain.VerdictHumanRelayed, true},
		{"leased coordinator finishes without decision l3-delegated", domain.VerdictL3Delegated, false},
		{"leased coordinator finishes with decision l3-delegated", domain.VerdictL3Delegated, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, commit := failReviewRound(t, domain.WaitL2, false)
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
				PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
			}))(t)
			ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
			check(t, ff.svc.Sweep(ctx))
			coordinator := pullReviewFixtureRole(t, ff, domain.RunCoordinator)
			baseRev := ff.dossier(d.ID).Rev
			reworkBefore := ff.dossier(d.ID).ReworkCount

			unwrap(approveBy(t, ff, ff.dossier(d.ID), tc.provenance))(t)
			after := ff.dossier(d.ID)
			equal(t, "returned to delivered", after.State, domain.DossierDelivered)
			equal(t, "waiting cleared", after.WaitingOn, domain.WaitNone)
			equal(t, "rework count unchanged", after.ReworkCount, reworkBefore)
			equal(t, "no pending wakes", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)

			if tc.withDecision {
				res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
					RunID: coordinator.Run.ID, LeaseEpoch: coordinator.Run.LeaseEpoch,
					Decision: domain.CoordinatorDecision{
						DossierID: d.ID, BaseRev: baseRev, Decision: domain.CoordPatch, Brief: "rework the delivery",
					},
				}))(t)
				equal(t, "stale coordinator decision not applied", res.Applied, false)
				equal(t, "stale coordinator decision marked stale", res.StaleBaseRev, true)
				equal(t, "stale coordinator decision does not escalate", res.EscalatedToL3, false)
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: coordinator.Run.ID, LeaseEpoch: coordinator.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			}))(t)

			afterCoord := ff.dossier(d.ID)
			equal(t, "still delivered after coordinator finishes", afterCoord.State, domain.DossierDelivered)
			equal(t, "still not waiting after coordinator finishes", afterCoord.WaitingOn, domain.WaitNone)
			equal(t, "rework count unchanged after coordinator finishes", afterCoord.ReworkCount, reworkBefore)
			equal(t, "no wake requeued after coordinator finishes", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
			workers, _ := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
			equal(t, "no additional worker run", workers, 1)
			reviewers, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunReviewer)
			equal(t, "third reviewer queued", reviewers, 3)
			equal(t, "one queued reviewer", queued, 1)

			fresh := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			req := dispositionReceipt(t, *fresh.Run, commit.SHA256, domain.DecisionApprove)
			req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			pullReviewFixtureRole(t, ff, domain.RunMerge)
		})
	}
}

func TestApprovalReopensReviewOfMergedDelivery(t *testing.T) {
	alice := owner
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}

	for _, tc := range []struct {
		name       string
		provenance domain.VerdictProvenance
		humanCheck bool
		wantWait   domain.WaitingOn
		wantState  domain.DossierState
	}{
		{"human-relayed confirms once required checks pass", domain.VerdictHumanRelayed, true, domain.WaitNone, domain.DossierConfirmed},
		{"l3-delegated keeps open human check owed", domain.VerdictL3Delegated, true, domain.WaitHuman, domain.DossierDelivered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
			svc := ff.svc.(*service)
			svc.cfg.Coord = coord.New(ff.ids)
			svc.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) {
				return true, nil
			}
			if tc.humanCheck {
				cur := ff.dossier(d.ID)
				cur.Intent.Acceptance = append(cur.Intent.Acceptance, domain.Check{
					ID: "human-1", Kind: domain.CheckHuman, Spec: "Approve the delivery", Required: true,
				})
				put(&ff.db.tx.dossiers, d.ID, cur)
			}
			first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

			// Simulate an older release where the review succeeded without a conclusion,
			// the delivery merged to main, and the item later ended up running on WaitL3
			// with an open rework Ask.
			ended := ff.clock.at
			firstRun := *first.Run
			firstRun.EndedAt, firstRun.Outcome = &ended, ptr(domain.RunSucceeded)
			firstDone := processorEvent(ff.ids, domain.EventRunCompleted, domain.EntityRun, firstRun.ID, &d.ID, ended)
			check(t, ff.db.tx.UpdateRun(ctx, firstRun.LeaseEpoch, firstRun, firstDone))

			mergedOID := strings.Repeat("b", 40)
			mergeRun := domain.Run{
				ID: ff.ids.NewID(), DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunMerge,
				NodeID: ff.node.ID, Runtime: "fake", Model: ptr("fake-mid"), PoolID: "review-pool",
				LeaseEpoch: 1, StartedAt: ended, EndedAt: &ended, Outcome: ptr(domain.RunSucceeded),
			}
			mergeLeased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, mergeRun.ID, &d.ID, ended)
			mergeLeased.Detail.ArtifactHashes = []domain.Hash{commit.SHA256}
			check(t, ff.db.tx.InsertRun(ctx, mergeRun, mergeLeased))
			opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
			se := domain.SideEffect{
				OpID: opID, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: mergeRun.ID,
				Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted,
				ResultRef: mergedOID, RequestedAt: ended,
			}
			seEv := processorEvent(ff.ids, domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(opID), &d.ID, ended)
			check(t, ff.db.tx.InsertSideEffect(ctx, se, seEv))

			cur := ff.dossier(d.ID)
			cur.State = domain.DossierRunning
			cur.WaitingOn = domain.WaitL3
			cur.ReworkCount = dispatch.ReworkEscalationThreshold
			put(&ff.db.tx.dossiers, d.ID, cur)
			reworkAsk := domain.Ask{
				ID: ff.ids.NewID(), Kind: domain.AskProductTradeoff, Addressee: alice.ID,
				DossierIDs: []domain.ID{d.ID}, RootCauseKey: reworkCapAskPrefix + string(d.ID),
				Question: "Rework cap reached", Options: []string{"retry", "cancel"},
				Deadline: ended.Add(time.Hour), TimeoutDefault: domain.TimeoutKeepWaiting,
				Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: ended,
			}
			askEv := processorEvent(ff.ids, domain.EventAskOpened, domain.EntityAsk, reworkAsk.ID, &d.ID, ended)
			check(t, ff.db.tx.InsertAsk(ctx, reworkAsk, askEv))

			reworkBefore := cur.ReworkCount
			req := VerdictRequest{
				DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
				Decision: domain.DecisionApprove, Provenance: tc.provenance,
				IdempotencyKey: "merged-reopen-" + string(tc.provenance),
			}
			switch tc.provenance {
			case domain.VerdictHumanRelayed:
				req.OnBehalfOf = &alice.ID
				req.SourceMsgID = "msg-alice-merged"
				req.Quote = "Re-run review on this merged delivery."
			case domain.VerdictL3Delegated:
				grant := unwrap(ff.svc.CreateGrant(ctx, alice, CreateGrantRequest{
					GranteeID: bob.ID, Scope: "verdict:approve",
				}))(t)
				req.GrantRef = string(grant.ID)
			}
			v := unwrap(ff.svc.RecordVerdict(ctx, bob, req))(t)

			after := ff.dossier(d.ID)
			equal(t, "returned to delivered", after.State, domain.DossierDelivered)
			equal(t, "no longer waiting on L3", after.WaitingOn, tc.wantWait)
			equal(t, "rework count unchanged", after.ReworkCount, reworkBefore)
			workers, _ := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
			equal(t, "no worker run queued", workers, 1)
			reviewers, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunReviewer)
			equal(t, "exactly one new reviewer run", reviewers, 2)
			equal(t, "one queued reviewer", queued, 1)
			asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
			for _, a := range asks {
				if a.ID == reworkAsk.ID {
					equal(t, "rework ask withdrawn", a.State, domain.AskWithdrawn)
					if a.AnswerVerdict == nil || *a.AnswerVerdict != v.ID {
						t.Fatalf("expected rework ask answered by %s, got %+v", v.ID, a.AnswerVerdict)
					}
				}
			}

			fresh := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			approveReq := dispositionReceipt(t, *fresh.Run, commit.SHA256, domain.DecisionApprove)
			approveReq.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approveReq))(t)

			// Required post-merge check has not passed yet, so the item stays delivered.
			equal(t, "stays delivered before post-merge check passes", ff.dossier(d.ID).State, domain.DossierDelivered)

			postProbe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *postProbe.Run, commit.SHA256)
			equal(t, "state after required checks pass", ff.dossier(d.ID).State, tc.wantState)
		})
	}
}

func TestRelayedApprovalIsBoundToDelivery(t *testing.T) {
	ctx := t.Context()
	alice := owner
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}

	newBoundFixture := func(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
		t.Helper()
		ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
		svc := ff.svc.(*service)
		svc.cfg.Coord = coord.New(ff.ids)
		svc.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) {
			return true, nil
		}
		return ff, d, commit
	}

	relayApprove := func(ff *fleetFixture, d domain.Dossier, intentRev domain.Revision, sha domain.Hash, msgID, key string) (domain.Verdict, error) {
		return ff.svc.RecordVerdict(ctx, bob, VerdictRequest{
			DossierID: d.ID, IntentRev: intentRev, ArtifactSHA256: sha,
			Decision: domain.DecisionApprove, Provenance: domain.VerdictHumanRelayed,
			OnBehalfOf: &alice.ID, SourceMsgID: msgID, Quote: "Approve this delivery.",
			IdempotencyKey: key,
		})
	}

	t.Run("same message with new key on same delivery reopens review", func(t *testing.T) {
		ff, d, commit := newBoundFixture(t)
		// Record an earlier relayed approval for the same delivery (e.g. before an upgrade).
		unwrap(relayApprove(ff, d, d.Intent.Rev, commit.SHA256, "msg-alice-same", "key-1"))(t)

		first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
		completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure",
		}))(t)
		second := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: second.Run.ID, LeaseEpoch: second.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure",
		}))(t)
		equal(t, "running before re-relay", ff.dossier(d.ID).State, domain.DossierRunning)

		// Relay the same human message with a new idempotency key on the same delivery.
		unwrap(relayApprove(ff, d, d.Intent.Rev, commit.SHA256, "msg-alice-same", "key-2"))(t)
		after := ff.dossier(d.ID)
		equal(t, "reopened to delivered", after.State, domain.DossierDelivered)
		equal(t, "waiting cleared", after.WaitingOn, domain.WaitNone)
		reviewers, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunReviewer)
		equal(t, "fresh reviewer queued", reviewers, 3)
		equal(t, "one queued reviewer", queued, 1)
	})

	t.Run("rejected on new artifact", func(t *testing.T) {
		ff, d, commitA := newBoundFixture(t)
		unwrap(relayApprove(ff, d, d.Intent.Rev, commitA.SHA256, "msg-alice-art", "art-1"))(t)

		// Send back to running and deliver a new artifact on the same intent rev.
		first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		rejectReq := dispositionReceipt(t, *first.Run, commitA.SHA256, domain.DecisionReject)
		rejectReq.Review.Reason = "pkg/example.go:1 needs fix"
		rejectReq.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 needs fix")}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, rejectReq))(t)

		cur := ff.dossier(d.ID)
		unwrap(ff.svc.ApplySteer(ctx, alice, steer.Request{
			DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			Payload: domain.SteerPayload{Approach: ptr("fix the validation")},
		}))(t)
		worker2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
		commitB := artifact(domain.ArtifactCommit, "second delivery")
		rec := receipt(*worker2.Run, commitB)
		rec.ChangedPaths = []string{"pkg/example.go"}
		rec.FileStats = []domain.FileStat{{Path: "pkg/example.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, rec))(t)
		cur = ff.dossier(d.ID)
		equal(t, "new delivery artifact", cur.Delivery.ArtifactSHA256, commitB.SHA256)

		// Stale artifact in request is rejected.
		_, err := relayApprove(ff, cur, cur.Intent.Rev, commitA.SHA256, "msg-alice-art", "art-2")
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected conflict for stale artifact, got %v", err)
		}
		// Same source message on the new artifact is also rejected.
		_, err = relayApprove(ff, cur, cur.Intent.Rev, commitB.SHA256, "msg-alice-art", "art-3")
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected conflict for carried-over message on new artifact, got %v", err)
		}
	})

	t.Run("rejected on new intent revision", func(t *testing.T) {
		ff, d, commitA := newBoundFixture(t)
		unwrap(relayApprove(ff, d, d.Intent.Rev, commitA.SHA256, "msg-alice-rev", "rev-1"))(t)

		cur := ff.dossier(d.ID)
		unwrap(ff.svc.ApplySteer(ctx, alice, steer.Request{
			DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{
				Goal:       "Revised delivery goal",
				Acceptance: []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}},
			}},
		}))(t)
		check(t, ff.svc.Sweep(ctx))
		worker2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
		commitC := artifact(domain.ArtifactCommit, "revised intent delivery")
		rec := receipt(*worker2.Run, commitC)
		rec.ChangedPaths = []string{"pkg/example.go"}
		rec.FileStats = []domain.FileStat{{Path: "pkg/example.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, rec))(t)
		cur = ff.dossier(d.ID)
		equal(t, "intent rev bumped", cur.Intent.Rev, d.Intent.Rev+1)

		// Stale intent rev in request is rejected.
		_, err := relayApprove(ff, cur, d.Intent.Rev, commitA.SHA256, "msg-alice-rev", "rev-2")
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected conflict for stale intent rev, got %v", err)
		}
		// Same source message on the new intent rev is also rejected.
		_, err = relayApprove(ff, cur, cur.Intent.Rev, commitC.SHA256, "msg-alice-rev", "rev-3")
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected conflict for carried-over message on new intent rev, got %v", err)
		}
	})

	t.Run("one message may approve several items", func(t *testing.T) {
		ff, d1, commit1 := newBoundFixture(t)
		unwrap(relayApprove(ff, d1, d1.Intent.Rev, commit1.SHA256, "msg-alice-multi", "multi-1"))(t)

		draft2 := ff.draft()
		draft2.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		tier := domain.ComplexityM
		draft2.ComplexityTier, draft2.Weight = &tier, domain.WeightStandard
		draft2.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
		d2 := unwrap(ff.svc.CreateDossier(ctx, alice, draft2))(t)
		check(t, ff.svc.Sweep(ctx))
		// Drain d1's reviewer/verifier or pull until we get d2's worker.
		var worker2 *domain.Run
		for range 5 {
			pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if pull.Run != nil && pull.Run.DossierID != nil && *pull.Run.DossierID == d2.ID && pull.Run.Role == domain.RunWorker {
				worker2 = pull.Run
				break
			}
		}
		if worker2 == nil {
			t.Fatalf("did not lease worker for second item %s", d2.ID)
		}
		commit2 := artifact(domain.ArtifactCommit, "second item delivery")
		rec := receipt(*worker2, commit2)
		rec.ChangedPaths = []string{"pkg/other.go"}
		rec.FileStats = []domain.FileStat{{Path: "pkg/other.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, rec))(t)
		d2 = ff.dossier(d2.ID)

		v2 := unwrap(relayApprove(ff, d2, d2.Intent.Rev, commit2.SHA256, "msg-alice-multi", "multi-2"))(t)
		equal(t, "second item approved by same message", v2.SourceMsgID, "msg-alice-multi")
		equal(t, "second item verdict dossier", v2.DossierID, d2.ID)
	})
}

func TestUpgradedLedgerKeepsDeliveredItems(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	db := unwrap(store.OpenSQLite(ctx, path))(t)
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	cfg := Config{Broker: broker.New(ids), Dispatch: dispatch.New(ids), Coord: coord.New(ids)}
	svc := New(db, clock, ids, cfg, nil, nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	o := unwrap(svc.CreateObjective(ctx, alice, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, alice, o.ID, "Result"))(t)
	node := unwrap(svc.RegisterNode(ctx, alice, RegisterNodeRequest{
		ID: "node", Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("test token")),
		AcceptFrom: []domain.ID{alice.ID}, Runtimes: []string{"fake"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		PoolID: "pool", NodeID: node.ID, Runtime: "fake", Models: []string{"fake-mid"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	var delivered []domain.Dossier
	var reviews []domain.Run
	for _, human := range []bool{false, true} {
		draft := domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Weight: domain.WeightStandard,
			Intent: domain.IntentDraft{Goal: "Deliver the fixture"}}
		if human {
			draft.Intent.Acceptance = []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "Approve the result", Required: true}}
		}
		d := unwrap(svc.CreateDossier(ctx, alice, draft))(t)
		check(t, svc.Sweep(ctx))
		worker := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
		if worker.Run == nil || worker.Run.Role != domain.RunWorker {
			t.Fatalf("wanted worker, got %+v", worker.Run)
		}
		unwrap(svc.RecordReceipt(ctx, nodeActor, receipt(*worker.Run, artifact(domain.ArtifactDeployReceipt, string(d.ID)))))(t)
		review := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
		if review.Run == nil || review.Run.Role != domain.RunReviewer {
			t.Fatalf("wanted reviewer, got %+v", review.Run)
		}
		reviews = append(reviews, *review.Run)
		delivered = append(delivered, unwrap(svc.Dossier(ctx, d.ID))(t))
	}
	for _, run := range reviews {
		run.EndedAt, run.Outcome = &clock.at, ptr(domain.RunSucceeded)
		check(t, db.Update(ctx, func(tx store.Tx) error {
			event := processorEvent(ids, domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID, clock.at)
			return tx.UpdateRun(ctx, run.LeaseEpoch, run, event)
		}))
	}
	check(t, db.Close())

	db = unwrap(store.OpenSQLite(ctx, path))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	svc = New(db, clock, ids, cfg, nil, nil)
	check(t, svc.Sweep(ctx))
	check(t, svc.Sweep(ctx))
	for _, d := range delivered {
		got := unwrap(svc.Dossier(ctx, d.ID))(t)
		equal(t, "state", got.State, domain.DossierDelivered)
		equal(t, "rework count", got.ReworkCount, d.ReworkCount)
	}
	check(t, db.View(ctx, func(r store.Reader) error {
		equal(t, "no wakes", len(unwrap(r.WakeTriggers(ctx, "", true))(t)), 0)
		for _, d := range delivered {
			assertOneQueuedReview(t, r, d)
		}
		return nil
	}))
}
