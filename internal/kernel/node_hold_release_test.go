package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// A dossier held on its node by environment-inconclusive probes must release itself: a fresh
// verifier runs when a node reports a new build, every 30 minutes otherwise, and on reactivate.
func TestNodeHoldReleasesOnNewBuildAndOnReactivate(t *testing.T) {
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
	verifiers := func() int {
		n := 0
		for _, run := range unwrap(ff.svc.DossierView(ctx, d.ID))(t).Runs {
			if run.Role == domain.RunVerifier {
				n++
			}
		}
		return n
	}
	inconclusive := func() {
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "leased role", lease.Run.Role, domain.RunVerifier)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*lease.Run, ff.dossier(d.ID), domain.VerificationInconclusive)))(t)
	}
	heartbeat := func(build string) {
		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Build: build}))(t)
	}
	advance := func(by time.Duration) {
		ff.clock.at = ff.clock.at.Add(by)
		check(t, ff.svc.Sweep(ctx))
	}

	heartbeat("old")
	for round, backoff := range environmentRetryBackoff {
		inconclusive()
		if round < len(environmentRetryBackoff)-1 {
			advance(backoff)
		}
	}
	equal(t, "held on the node", ff.dossier(d.ID).WaitingOn, domain.WaitNode)
	equal(t, "three verifiers", verifiers(), 3)

	// The same build neither releases nor retries before the interval.
	heartbeat("old")
	advance(nodeHoldRetry - time.Minute)
	equal(t, "still held", verifiers(), 3)

	// A new build releases the hold at once.
	heartbeat("new")
	check(t, ff.svc.Sweep(ctx))
	equal(t, "verifier after new build", verifiers(), 4)
	if ff.dossier(d.ID).WaitingOn == domain.WaitNode {
		t.Fatal("hold not cleared when the verifier was queued")
	}
	inconclusive()
	equal(t, "held again", ff.dossier(d.ID).WaitingOn, domain.WaitNode)

	// Otherwise the hold retries every 30 minutes.
	advance(nodeHoldRetry - time.Second)
	equal(t, "not yet due", verifiers(), 4)
	advance(time.Second)
	equal(t, "verifier after interval", verifiers(), 5)
	inconclusive()

	// Reactivating the delivered dossier always schedules a fresh verifier.
	got := ff.dossier(d.ID)
	unwrap(ff.svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &got.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerReactivate,
	}))(t)
	equal(t, "verifier after reactivate", verifiers(), 6)
	equal(t, "still delivered", ff.dossier(d.ID).State, domain.DossierDelivered)
}
