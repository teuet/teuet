package kernel

import (
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// coordinator holds the shard lease of L2 and submits its decisions.
func (ff *fleetFixture) coordinator(t *testing.T) func(domain.CoordinatorDecision) {
	shardKey := "KR:" + string(ff.kr.ID)
	exp := ff.clock.at.Add(dispatch.LeaseTTL)
	coordRun := domain.Run{
		ID: ff.ids.NewID(), Role: domain.RunCoordinator, Runtime: "fake", NodeID: ff.node.ID, LeaseEpoch: 1,
		LeaseExpiresAt: &exp, ShardKey: shardKey, RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: dispatch.PolicyPackVer, QueuedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, coordRun.ID, coordRun)
	put(&ff.db.tx.shardLocks, shardKey, domain.ShardLock{
		ShardKey: shardKey, Epoch: 1, HolderRunID: &coordRun.ID, LeaseExpiresAt: &exp, Buckets: 1, UpdatedAt: ff.clock.at,
	})
	return func(decision domain.CoordinatorDecision) {
		t.Helper()
		res := unwrap(ff.svc.ApplyCoordinatorDecision(t.Context(), ff.nodeAct, ApplyCoordinatorDecisionRequest{RunID: coordRun.ID, LeaseEpoch: 1, Decision: decision}))(t)
		equal(t, "decision applied", res.Applied || res.EscalatedToL3, true)
	}
}

// reworkRounds gives an item real deliveries, rejections by L2 and acceptance failures.
func (ff *fleetFixture) reworkRounds(t *testing.T, d domain.Dossier) (deliver, reject func(), fail func() domain.WaitingOn) {
	ctx := t.Context()
	coordinate := ff.coordinator(t)
	deliveries := 0
	deliver = func() {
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
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *pulled.Run, fmt.Sprint("delivery-", deliveries))))(t)
	}
	reject = func() {
		t.Helper()
		coordinate(domain.CoordinatorDecision{
			DossierID: d.ID, Decision: domain.CoordPatch, Brief: "again", BaseRev: ff.dossier(d.ID).Rev,
			FailureClass: domain.FailureCapability, Hypothesis: "not yet",
		})
	}
	// fail reports the next acceptance failure after the limit.
	fail = func() domain.WaitingOn {
		t.Helper()
		ff.failAcceptance(d.ID)
		return ff.dossier(d.ID).WaitingOn
	}
	return deliver, reject, fail
}

// TestReworkLimitPerGoalRevision: the limit counts the counted attempts of the current goal
// revision, a goal revision allows two more, and the delivery and revision totals keep growing.
func TestReworkLimitPerGoalRevision(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	deliver, reject, fail := ff.reworkRounds(t, d)

	deliver()
	reject()
	deliver()
	reject()
	equal(t, "two counted attempts", domain.ReworkAttempts(ff.dossier(d.ID)), 2)
	equal(t, "two rejections reach the limit", fail(), domain.WaitL3)

	ff.steer(ff.dossier(d.ID), domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal for alice"}})
	ff.clock.at = ff.clock.at.Add(time.Minute)
	equal(t, "a goal revision starts a fresh count", domain.ReworkAttempts(ff.dossier(d.ID)), 0)

	deliver()
	reject()
	deliver()
	reject()
	equal(t, "two more attempts under the revision", domain.ReworkAttempts(ff.dossier(d.ID)), 2)
	equal(t, "the limit holds again", fail(), domain.WaitL3)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	equal(t, "deliveries shown", view.Deliveries, 4)
	equal(t, "goal revisions shown", view.GoalRevisions, 1)
	equal(t, "stored count keeps its meaning", view.Dossier.ReworkCount, 4)
}

func TestSecondReworkDoesNotQueueAuditUntilDelivery(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	svc := ff.svc.(*service)
	svc.cfg.Audit = audit.New(ff.ids)
	svc.cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
	}))(t)
	d := ff.create()
	deliver, reject, _ := ff.reworkRounds(t, d)

	sweepAudits := func() []string {
		t.Helper()
		check(t, svc.Sweep(ctx))
		view := unwrap(svc.DossierView(ctx, d.ID))(t)
		var kinds []string
		for _, run := range view.Runs {
			if run.Role == domain.RunAuditor {
				kinds = append(kinds, run.TriggerKind)
			}
		}
		return kinds
	}

	for round := 1; round <= 2; round++ {
		// Reject each intermediate delivery before the next sweep can audit it.
		deliver()
		reject()
		equal(t, "counted reworks", domain.ReworkAttempts(ff.dossier(d.ID)), round)
		if kinds := sweepAudits(); len(kinds) != 0 {
			t.Fatalf("rework %d queued audits %v, want none", round, kinds)
		}
	}
	deliver()
	equal(t, "state after delivery", ff.dossier(d.ID).State, domain.DossierDelivered)
	kinds := sweepAudits()
	if len(kinds) != 1 || kinds[0] != string(domain.TriggerDelivered) {
		t.Fatalf("final delivery queued audits %v, want [delivered]", kinds)
	}
}
