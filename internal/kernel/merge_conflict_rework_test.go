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

// A delivery whose merge is rejected as a content conflict goes back to a worker with the
// new base and its paths. Repeated conflicts alone do not open a loop alert.
func TestMergeConflictSchedulesRebaseRework(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var briefs []string
	plain := *ff.dispatch
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		briefs = append(briefs, req.BriefOverride)
		return plain.Enqueue(ctx, tx, req)
	}
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
	}))(t)
	draft := ff.repoDraft()
	draft.RepoTargets[0].PathsHint = []string{"internal/kernel/board.go"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	base := strings.Repeat("c", 40)

	// conflict records a rebase conflict for a fresh merge run of the delivered dossier.
	conflict := func(round int) {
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
			State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonRebaseConflict,
		}))(t)
		d = ff.dossier(d.ID)
	}
	reworkRuns := func() (n int) {
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
				n++
			}
		}
		return n
	}
	conflict(0)
	equal(t, "conflict reworks scheduled", reworkRuns(), 1)
	equal(t, "dossier back with a worker", d.State, domain.DossierRunning)
	equal(t, "worker not waiting", d.WaitingOn, domain.WaitNone)
	brief := briefs[len(briefs)-1]
	for _, want := range []string{"cherry-pick", "onto " + base, `Git reported no conflicting file; the item declared "internal/kernel/board.go"`, "keeping both sides' intent"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("brief %q lacks %q", brief, want)
		}
	}

	conflict(1)
	equal(t, "second conflict goes back to worker", reworkRuns(), 2)
	equal(t, "second conflict returns to running", d.State, domain.DossierRunning)
	equal(t, "second conflict does not stop", d.WaitingOn, domain.WaitNone)
	equal(t, "no wake on second conflict", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
	equal(t, "no question on second conflict", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
	check(t, ff.svc.Sweep(ctx))
	for _, alert := range unwrap(ff.db.tx.Alerts(ctx, nil))(t) {
		if alert.Kind == domain.AlertLoop {
			t.Fatalf("replay conflicts opened a loop alert: %s", alert.Message)
		}
	}

	conflict(2)
	equal(t, "third conflict hits general rework limit", reworkRuns(), 2)
	equal(t, "held on L3 at rework limit", d.WaitingOn, domain.WaitL3)
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "one rework_cap question", len(asks), 1)
	if !strings.HasPrefix(asks[0].RootCauseKey, domain.ReworkCapAskPrefix) {
		t.Fatalf("ask root cause key = %q, want prefix %q", asks[0].RootCauseKey, domain.ReworkCapAskPrefix)
	}
}

// A delivery that fails together with main keeps its limit of two reworks and then asks.
func TestCombinedFailureLimitAsks(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.repoDraft()
	draft.RepoTargets[0].PathsHint = []string{"internal/kernel/board.go"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	base := strings.Repeat("c", 40)
	combined := (&merge.CombinedFailure{Tip: base, Failures: []string{"example.invalid/pkg: TestWork"}}).Reason()

	conflict := func(round int) {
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
			State: domain.SideEffectFenceRejected, ResultRef: base, Reason: combined,
		}))(t)
		d = ff.dossier(d.ID)
	}

	for round := range 2 {
		conflict(round)
	}
	conflict(2)

	equal(t, "held on a human", d.WaitingOn, domain.WaitHuman)
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "one question is open", len(asks), 1)
	equal(t, "question state is open", asks[0].State, domain.AskOpen)
	equal(t, "addressed to item owner", asks[0].Addressee, d.Owner)
	if !strings.HasPrefix(asks[0].RootCauseKey, dispatch.MergeRetryLimit+":") {
		t.Fatalf("ask root cause key = %q, want prefix %q", asks[0].RootCauseKey, dispatch.MergeRetryLimit+":")
	}

	check(t, ff.svc.Sweep(ctx))
	d = ff.dossier(d.ID)
	equal(t, "sweep keeps the wait", d.WaitingOn, domain.WaitHuman)

	conflict(3)
	asks = unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "second conflict opens no second question", len(asks), 1)
}
