package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// reworkCapFixtureAsk builds the open product_tradeoff Ask escalateReworkCap opens when a
// dossier runs out its rework budget without a confirmed delivery (SPEC §4.5), inserted directly
// so the test does not need to grind through the rework budget to reproduce it.
func reworkCapFixtureAsk(ff *fleetFixture, d domain.Dossier) domain.Ask {
	return domain.Ask{
		ID: ff.ids.NewID(), Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: reworkCapAskPrefix + string(d.ID),
		Question:     "Rework budget exhausted without a confirmed delivery.",
		Options:      []string{"retry", "cancel"}, Deadline: ff.clock.at.Add(48 * time.Hour),
		TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: ff.clock.at,
	}
}

// TestApproveMergedDeliveryConfirmsReworkingDossier is the SPEC §4.5 escape hatch: a
// delivery that already merged can still get sent back into rework by a stale acceptance
// re-check (simulated here the same way TestSweepReturnsMergedRunningDossierToDelivered
// reproduces the pre-e903de6 bug), run out its rework budget, and park on WaitL3 behind an open
// rework-cap Ask whose only options are a retry that produces no new commit or a cancel that
// hides live work. A human approve of that merged artifact must settle it outright: no rework
// run stays active, the rework-cap Ask closes superseded by the verdict, and the dossier lands
// confirmed through the normal confirm path.
func TestApproveMergedDeliveryConfirmsReworkingDossier(t *testing.T) {
	ff, d, _ := postMergeFixture(t)
	ctx := ff.t.Context()

	stuck := d
	stuck.State, stuck.WaitingOn, stuck.ReworkCount = domain.DossierRunning, domain.WaitL3, 1
	put(&ff.db.tx.dossiers, d.ID, stuck)

	ask := reworkCapFixtureAsk(ff, d)
	put(&ff.db.tx.asks, ask.ID, ask)

	v := unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(stuck, "approve-merged", domain.DecisionApprove)))(t)

	after := ff.dossier(d.ID)
	equal(t, "confirmed outright", after.State, domain.DossierConfirmed)
	equal(t, "no longer waiting", after.WaitingOn, domain.WaitNone)

	closed := unwrap(ff.db.tx.Ask(ctx, ask.ID))(t)
	equal(t, "rework-cap ask superseded", closed.State, domain.AskWithdrawn)
	if closed.AnswerVerdict == nil || *closed.AnswerVerdict != v.ID {
		t.Fatalf("expected the rework-cap ask recorded with the verdict id, got %+v", closed.AnswerVerdict)
	}

	for _, run := range ff.db.tx.runs {
		if run.DossierID != nil && *run.DossierID == d.ID && run.EndedAt == nil {
			t.Fatalf("expected no active run after confirmation, got %+v", run)
		}
	}
}

// An approve naming a delivery that never merged keeps today's behavior unchanged: it is the
// committed merge side effect, not the approve alone, that unlocks the override, so the dossier
// stays running and the rework-cap Ask stays open.
func TestApproveUnmergedDeliveryWhileRunningIsUnchanged(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := ff.t.Context()
	draft := ff.draft()
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "unmerged-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
	d = ff.dossier(d.ID)

	stuck := d
	stuck.State, stuck.WaitingOn, stuck.ReworkCount = domain.DossierRunning, domain.WaitL3, 1
	put(&ff.db.tx.dossiers, d.ID, stuck)

	ask := reworkCapFixtureAsk(ff, d)
	put(&ff.db.tx.asks, ask.ID, ask)

	unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(stuck, "approve-unmerged", domain.DecisionApprove)))(t)

	after := ff.dossier(d.ID)
	equal(t, "still running", after.State, domain.DossierRunning)
	equal(t, "still waiting on l3", after.WaitingOn, domain.WaitL3)

	still := unwrap(ff.db.tx.Ask(ctx, ask.ID))(t)
	equal(t, "rework-cap ask stays open", still.State, domain.AskOpen)
}
