package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// A human reject answers the wait the dossier was holding on L3: the wait clears in the same
// transaction and the rework worker is leasable without parking and reactivating.
func TestRejectClearsStaleHumanWaitAndSchedulesRework(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.draft()
	draft.Weight = domain.WeightLight
	draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, artifact(domain.ArtifactCommit, "work"))))(t)
	for _, ask := range unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) {
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "acknowledge"}))(t)
	}
	d = ff.dossier(d.ID)
	equal(t, "delivered", d.State, domain.DossierDelivered)
	d.WaitingOn = domain.WaitL3 // an inconclusive probe escalated
	put(&ff.db.tx.dossiers, d.ID, d)

	unwrap(ff.svc.RecordVerdict(ctx, owner, VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
		Decision: domain.DecisionReject, Reason: "not what I asked", Provenance: domain.VerdictHuman, IdempotencyKey: "reject-1",
	}))(t)
	got := ff.dossier(d.ID)
	equal(t, "running", got.State, domain.DossierRunning)
	equal(t, "wait cleared", got.WaitingOn, domain.WaitNone)
	check(t, ff.svc.Sweep(ctx))
	lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "rework worker leased", lease.Run.Role, domain.RunWorker)
}
