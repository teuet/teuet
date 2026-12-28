package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// A held dossier gets one verifier retry on a new build or when the owner reactivates it.
func TestNodeHoldReleasesOnNewBuildAndOnReactivate(t *testing.T) {
	for _, trigger := range []string{"new build", "reactivate"} {
		t.Run(trigger, func(t *testing.T) {
			testNodeHoldRelease(t, trigger)
		})
	}
}

func testNodeHoldRelease(t *testing.T, trigger string) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.draft()
	draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *worker.Run, "work")))(t)
	ff.passReview()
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

	if trigger == "new build" {
		heartbeat("new")
		check(t, ff.svc.Sweep(ctx))
	} else {
		got := ff.dossier(d.ID)
		unwrap(ff.svc.ApplySteer(ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &got.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerReactivate,
		}))(t)
	}
	equal(t, "one verifier after release", verifiers(), 4)
	if ff.dossier(d.ID).WaitingOn == domain.WaitNode {
		t.Fatal("hold did not clear when the verifier was queued")
	}
	inconclusive()
	equal(t, "still delivered", ff.dossier(d.ID).State, domain.DossierDelivered)
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "one question after the hold retry", len(asks), 1)
}
