package kernel

import (
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// TestReworkLimitPerGoalRevision: the limit counts the counted attempts of the current goal
// revision, a goal revision allows two more, and the delivery and revision totals keep growing.
func TestReworkLimitPerGoalRevision(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	shardKey := "KR:" + string(ff.kr.ID)
	exp := ff.clock.at.Add(dispatch.LeaseTTL)
	coordRun := domain.Run{
		ID: ff.ids.NewID(), Role: domain.RunCoordinator, Runtime: "fake", NodeID: ff.node.ID, LeaseEpoch: 1,
		LeaseExpiresAt: &exp, ShardKey: shardKey, RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: dispatch.PolicyPackVer, StartedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, coordRun.ID, coordRun)
	put(&ff.db.tx.shardLocks, shardKey, domain.ShardLock{
		ShardKey: shardKey, Epoch: 1, HolderRunID: &coordRun.ID, LeaseExpiresAt: &exp, Buckets: 1, UpdatedAt: ff.clock.at,
	})

	deliveries := 0
	deliver := func() {
		t.Helper()
		check(t, ff.svc.Sweep(ctx))
		var pulled PullLeaseResult
		for range 4 { // a queued reviewer may come first
			pulled = unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if !pulled.Leased || pulled.Run.Role == domain.RunWorker {
				break
			}
		}
		if !pulled.Leased || pulled.Run.Role != domain.RunWorker {
			t.Fatalf("expected a worker lease, got %+v", pulled)
		}
		deliveries++
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*pulled.Run, artifact(domain.ArtifactCommit, fmt.Sprint("delivery-", deliveries)))))(t)
	}
	reject := func() {
		t.Helper()
		cur := ff.dossier(d.ID)
		res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
			RunID: coordRun.ID, LeaseEpoch: 1,
			Decision: domain.CoordinatorDecision{
				DossierID: d.ID, Decision: domain.CoordPatch, Brief: "again", BaseRev: cur.Rev,
				FailureClass: domain.FailureCapability, Hypothesis: "not yet",
			},
		}))(t)
		equal(t, "decision applied", res.Applied, true)
	}
	// failWorker ends a worker run with a failure, the next acceptance failure after the limit.
	failWorker := func() domain.WaitingOn {
		t.Helper()
		cur := ff.dossier(d.ID)
		run := domain.Run{
			ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", NodeID: ff.node.ID,
			LeaseEpoch: 1, LeaseExpiresAt: &exp, IntentRev: cur.Intent.Rev, PolicyPackVer: cur.PolicyPackVer,
			RouterStateVer: dispatch.RouterStateVer, StartedAt: ff.clock.at,
		}
		put(&ff.db.tx.runs, run.ID, run)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: run.ID, LeaseEpoch: 1, Outcome: domain.RunFailed, Cost: ptr(0.1), CostBasis: ptr(domain.BasisMeasured),
		}))(t)
		return ff.dossier(d.ID).WaitingOn
	}

	deliver()
	reject()
	deliver()
	reject()
	equal(t, "two counted attempts", domain.ReworkAttempts(ff.dossier(d.ID)), 2)
	equal(t, "two rejections reach the limit", failWorker(), domain.WaitL3)

	ff.steer(ff.dossier(d.ID), domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal for alice"}})
	ff.clock.at = ff.clock.at.Add(time.Minute)
	equal(t, "a goal revision starts a fresh count", domain.ReworkAttempts(ff.dossier(d.ID)), 0)

	deliver()
	reject()
	deliver()
	reject()
	equal(t, "two more attempts under the revision", domain.ReworkAttempts(ff.dossier(d.ID)), 2)
	equal(t, "the limit holds again", failWorker(), domain.WaitL3)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	equal(t, "deliveries shown", view.Deliveries, 4)
	equal(t, "goal revisions shown", view.GoalRevisions, 1)
	equal(t, "stored count keeps its meaning", view.Dossier.ReworkCount, 4)
}
