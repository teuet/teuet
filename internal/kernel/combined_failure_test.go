package kernel

import (
	"context"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// A merge rejected as a combined failure goes back to a worker like a merge conflict, with
// the same limit and hold, but the brief says the change must be adapted and the rework
// keeps the item's normal tier.
func TestCombinedFailureReturnsToWorker(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var reqs []dispatch.EnqueueRequest
	plain := *ff.dispatch
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		reqs = append(reqs, req)
		return plain.Enqueue(ctx, tx, req)
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	tip := strings.Repeat("c", 40)
	reason := (&merge.CombinedFailure{Tip: tip, Failures: []string{"example.invalid/m/b: TestDoubleIsTwice"}}).Reason()

	reject := func(round int) {
		t.Helper()
		d = ff.dossier(d.ID)
		d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
		put(&ff.db.tx.dossiers, d.ID, d)
		nonce := string(ff.ids.NewID())
		run := domain.Run{
			ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
			LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
			PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at,
		}
		put(&ff.db.tx.runs, run.ID, run)
		opID := domain.Hash(strings.Repeat(string(rune('a'+round)), 64))
		put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: opID, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
			State: domain.SideEffectFenceRejected, ResultRef: tip, Reason: reason,
		}))(t)
		d = ff.dossier(d.ID)
	}
	reworks := func() (n int) {
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
				n++
			}
		}
		return n
	}
	for round := range 2 {
		reject(round)
		equal(t, "reworks scheduled", reworks(), round+1)
		equal(t, "dossier back with a worker", d.State, domain.DossierRunning)
		req := reqs[len(reqs)-1]
		if req.LowestEffort {
			t.Fatal("a combined failure must keep the item's normal tier")
		}
		for _, want := range []string{"not a mechanical rebase", "passed its checks alone", "fails together with main at " + tip,
			"example.invalid/m/b: TestDoubleIsTwice", "Rebase onto " + tip + " first, then repair.", "Adapt the change on the current main"} {
			if !strings.Contains(req.BriefOverride, want) {
				t.Fatalf("round %d brief %q lacks %q", round, req.BriefOverride, want)
			}
		}
	}

	reject(2)
	equal(t, "no third rework", reworks(), 2)
	equal(t, "third rejection holds the dossier", d.State, domain.DossierDelivered)
	equal(t, "held for the supervisor", d.WaitingOn, domain.WaitL3)
	equal(t, "told once", len(openNotices(t, ff.fixture, dispatch.MergeRetryLimit)), 1)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "a sweep keeps the hold", ff.dossier(d.ID).WaitingOn, domain.WaitL3)
	equal(t, "a sweep keeps the notice", len(openNotices(t, ff.fixture, dispatch.MergeRetryLimit)), 1)
}

// The approach of the round before is settled once its delivery went on to the merge. The brief of
// the correction holds the correction, once, and nothing that sends the worker back to old findings.
func TestCorrectionReplacesTheSettledApproach(t *testing.T) {
	tip, settled := strings.Repeat("c", 40), "Reviewer requested changes:\nrename alice to bob"
	for name, reason := range map[string]string{
		"combined failure": (&merge.CombinedFailure{Tip: tip, Failures: []string{"example.invalid/m/b: TestDoubleIsTwice"}}).Reason(),
		"conflict":         merge.ReasonRebaseConflict,
	} {
		t.Run(name, func(t *testing.T) {
			f := newL2Fixture(t)
			f.steer(owner, domain.SteerApproach, domain.SteerPayload{Approach: &settled})
			f.write(t, func(c command) error {
				d, err := c.tx.Dossier(c.ctx, f.d.ID)
				if err != nil {
					return err
				}
				_, err = c.sendBack(d, domain.SideEffect{ResultRef: tip, Reason: reason}, nil)
				return err
			})
			check(t, f.svc.Sweep(f.ctx))
			pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
			equal(t, "tip named by one correction", strings.Count(pull.Brief, "The previous delivery commit")+strings.Count(pull.Brief, "Rebase-only rework"), 1)
			if strings.Contains(pull.Brief, "rename alice") {
				t.Errorf("the brief repeats the settled approach:\n%s", pull.Brief)
			}
			if approach := f.item().Approach; !strings.Contains(approach, tip) {
				t.Errorf("the item still shows the approach %q", approach)
			}
		})
	}
}
