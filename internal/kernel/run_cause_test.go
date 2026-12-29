package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

func TestWorkerCauseSkipsUnleasedRuns(t *testing.T) {
	for _, tc := range []struct {
		name       string
		priorLease bool
		changeGoal bool
		approach   bool
		want       domain.RunCause
	}{
		{name: "park and release", want: domain.RunCauseFirst},
		{name: "goal steer", changeGoal: true, want: domain.RunCauseFirst},
		{name: "approach steer", approach: true, want: domain.RunCauseFirst},
		{name: "rejected delivery", priorLease: true, want: domain.RunCauseRejected},
		{name: "changed goal after delivery", priorLease: true, changeGoal: true, want: domain.RunCauseGoalChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, db, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC))
			d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
				KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the change"},
			}))(t)
			apply := func(scope domain.SteerScope, payload domain.SteerPayload) {
				t.Helper()
				d = unwrap(svc.Dossier(ctx, d.ID))(t)
				res := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: scope, Payload: payload,
				}))(t)
				equal(t, "steer result", res.Outcome, steer.Applied)
			}
			pull := func() domain.Run {
				t.Helper()
				lease := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
				equal(t, "worker leased", lease.Leased, true)
				equal(t, "leased role", lease.Run.Role, domain.RunWorker)
				return *lease.Run
			}
			check(t, svc.Sweep(ctx))
			if tc.priorLease {
				worker := pull()
				unwrap(svc.RecordReceipt(ctx, nodeActor, bundleReceipt(t, worker, "delivery")))(t)
				d = unwrap(svc.Dossier(ctx, d.ID))(t)
				unwrap(svc.RecordVerdict(ctx, owner, verdict(d, "reject", domain.DecisionReject)))(t)
				apply(domain.SteerApproach, domain.SteerPayload{Approach: ptr("Repair the delivery")})
				check(t, svc.Sweep(ctx))
			}
			var queued domain.ID
			for _, run := range runsFor(t, db, d.ID) {
				if run.Role == domain.RunWorker && run.EndedAt == nil {
					equal(t, "queued worker has no lease", run.LeasedAt, nil)
					queued = run.ID
				}
			}
			if queued == "" {
				t.Fatal("expected a queued worker")
			}

			switch {
			case tc.changeGoal:
				apply(domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Ship a different change"}})
			case tc.approach:
				apply(domain.SteerApproach, domain.SteerPayload{Approach: ptr("Change the implementation")})
			default:
				apply(domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Hold the delivery"}})
				apply(domain.SteerReactivate, domain.SteerPayload{})
			}
			if tc.priorLease && tc.changeGoal {
				// The queued replacement already has the current revision but never leases.
				apply(domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Hold the revised goal"}})
				apply(domain.SteerReactivate, domain.SteerPayload{})
			}
			check(t, svc.Sweep(ctx))
			worker := pull()
			if worker.ID == queued {
				t.Fatal("expected a replacement worker")
			}
			equal(t, "replacement cause", worker.Cause, tc.want)
		})
	}
}

func TestWorkerCauseKeepsFailedCheckAfterQueuedCancellation(t *testing.T) {
	ff, d, _ := reviewFixture(t, domain.ComplexityM, 250)
	failRepeatedReviewCheck(t, ff, d)
	failRepeatedReviewCheck(t, ff, d)
	ff.steer(ff.dossier(d.ID), domain.SteerApproach, domain.SteerPayload{Approach: ptr("Repair the failing check")})
	check(t, ff.svc.Sweep(t.Context()))

	var queued domain.ID
	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunWorker && run.EndedAt == nil {
			equal(t, "queued worker has no lease", run.LeasedAt, nil)
			queued = run.ID
		}
	}
	if queued == "" {
		t.Fatal("expected queued rework after the failed check")
	}
	ff.steer(ff.dossier(d.ID), domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Hold the repair"}})
	ff.steer(ff.dossier(d.ID), domain.SteerReactivate, domain.SteerPayload{})
	check(t, ff.svc.Sweep(t.Context()))
	rework := pullReviewFixtureRole(t, ff, domain.RunWorker)
	if rework.Run.ID == queued {
		t.Fatal("expected a replacement worker")
	}
	equal(t, "replacement cause", rework.Run.Cause, domain.RunCauseFailedCheck)
}
