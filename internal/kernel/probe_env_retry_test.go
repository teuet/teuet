package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// An environment-inconclusive probe (the node could not run the command) says nothing about the
// delivery: L0 retries with a fresh verifier after a backoff and holds on the node after three
// rounds. It never wakes L2 or escalates to L3.
func TestEnvironmentInconclusiveProbeRetriesNotEscalates(t *testing.T) {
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
	for round, backoff := range environmentRetryBackoff {
		equal(t, "one verifier per round", verifiers(), round+1)
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "leased role", lease.Run.Role, domain.RunVerifier)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*lease.Run, ff.dossier(d.ID), domain.VerificationInconclusive)))(t)
		got := ff.dossier(d.ID)
		if got.WaitingOn == domain.WaitL2 || got.WaitingOn == domain.WaitL3 {
			t.Fatalf("round %d escalated to %s", round, got.WaitingOn)
		}
		delay := backoff
		if round == len(environmentRetryBackoff)-1 {
			delay = nodeHoldRetry
		}
		wait := unwrap(ff.svc.DossierView(ctx, d.ID))(t).Wait
		if wait == nil || wait.Until == nil || !wait.Until.Equal(ff.clock.at.Truncate(time.Microsecond).Add(delay)) {
			t.Fatalf("round %d retry deadline = %+v, want %s", round, wait, ff.clock.at.Add(delay))
		}
		if delay == nodeHoldRetry {
			break
		}
		equal(t, "no retry before the backoff", verifiers(), round+1)
		ff.clock.at = ff.clock.at.Add(backoff - time.Second)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "still backing off", verifiers(), round+1)
		ff.clock.at = ff.clock.at.Add(time.Second)
		check(t, ff.svc.Sweep(ctx))
	}
	got := ff.dossier(d.ID)
	equal(t, "held on the node after three rounds", got.WaitingOn, domain.WaitNode)
	equal(t, "no fourth verifier", verifiers(), len(environmentRetryBackoff))
	equal(t, "dossier stays delivered", got.State, domain.DossierDelivered)
}
