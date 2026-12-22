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
			PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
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
			"example.invalid/m/b: TestDoubleIsTwice", "Adapt the change on the current main"} {
			if !strings.Contains(req.BriefOverride, want) {
				t.Fatalf("round %d brief %q lacks %q", round, req.BriefOverride, want)
			}
		}
	}

	reject(2)
	equal(t, "no third rework", reworks(), 2)
	equal(t, "third rejection holds the dossier", d.State, domain.DossierDelivered)
	equal(t, "held on a human", d.WaitingOn, domain.WaitHuman)
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "one hold ask recorded", len(asks), 1)
	if !strings.HasPrefix(asks[0].RootCauseKey, dispatch.MergeRetryLimit+":") {
		t.Fatalf("ask root cause key = %q, want prefix %q", asks[0].RootCauseKey, dispatch.MergeRetryLimit+":")
	}
}
