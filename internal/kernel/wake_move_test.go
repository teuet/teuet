package kernel

import (
	"context"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// wakeFixture is the plain fixture with its coordinator at hand.
type wakeFixture struct {
	*fixture
	coord coord.Waker
}

func newWakeFixture(t *testing.T) *wakeFixture {
	t.Helper()
	f := newFixture(t)
	f.online()
	return &wakeFixture{f, f.svc.(*service).cfg.Coord}
}

func (f *wakeFixture) update(fn func(ctx context.Context, tx store.Tx) error) {
	f.t.Helper()
	check(f.t, f.backingStore().Update(f.t.Context(), func(tx store.Tx) error { return fn(f.t.Context(), tx) }))
}

func (f *wakeFixture) wake(d domain.Dossier) {
	f.t.Helper()
	f.update(func(ctx context.Context, tx store.Tx) error {
		_, err := f.coord.NoteTrigger(ctx, tx, coord.TriggerRequest{DossierID: d.ID, Cause: domain.WakeCoordination, Now: f.clock.at})
		return err
	})
}

// staleWake writes a trigger that names shard directly, as a ledger from before the move rule holds.
func (f *wakeFixture) staleWake(d domain.Dossier, shard string) {
	f.t.Helper()
	f.update(func(ctx context.Context, tx store.Tx) error {
		trigger := domain.WakeTrigger{ID: f.ids.NewID(), ShardKey: shard, DossierID: d.ID, IntentRev: d.Intent.Rev,
			Cause: domain.WakeCoordination, CreatedAt: f.clock.at}
		ev := processorEvent(f.ids, domain.EventL2WakeRequested, domain.EntityWakeTrigger, trigger.ID, &d.ID, f.clock.at)
		return tx.InsertWakeTrigger(ctx, trigger, ev)
	})
}

// sweep closes the coalescing window on the manual clock, then runs one sweep.
func (f *wakeFixture) sweep() {
	f.t.Helper()
	f.clock.at = f.clock.at.Add(coord.CoalesceWindow)
	unwrap(f.svc.Heartbeat(f.t.Context(), domain.Principal{ID: "node", Kind: domain.PrincipalNode}, HeartbeatRequest{NodeID: "node"}))(f.t)
	check(f.t, f.svc.Sweep(f.t.Context()))
}

// coordinatorRuns lists the coordinator runs, optionally only those still queued.
func (f *wakeFixture) coordinatorRuns() (all []domain.Run) {
	f.t.Helper()
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) error {
		runs, err := r.Runs(f.t.Context(), nil)
		for _, run := range runs {
			if run.Role == domain.RunCoordinator {
				all = append(all, run)
			}
		}
		return err
	}))
	return all
}

func (f *wakeFixture) triggers() (all []domain.WakeTrigger) {
	f.t.Helper()
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) (err error) {
		all, err = r.WakeTriggers(f.t.Context(), "", false)
		return err
	}))
	return all
}

func (f *wakeFixture) pendingOn(shard string, d domain.Dossier) int {
	n := 0
	for _, trigger := range f.triggers() {
		if trigger.ConsumedByRunID == nil && trigger.ShardKey == shard && trigger.DossierID == d.ID {
			n++
		}
	}
	return n
}

func (f *wakeFixture) queuedOn(shard string) (n int) {
	for _, run := range f.coordinatorRuns() {
		if run.ShardKey == shard && run.EndedAt == nil {
			n++
		}
	}
	return n
}

func (f *wakeFixture) cancelled() (n int) {
	for _, run := range f.coordinatorRuns() {
		if run.Outcome != nil && *run.Outcome == domain.RunCancelled {
			n++
		}
	}
	return n
}

func (f *wakeFixture) journalLen() int {
	f.t.Helper()
	var n int
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) error {
		rows, err := r.Audit(f.t.Context(), store.AuditFilter{})
		n = len(rows)
		return err
	}))
	return n
}

func TestWakeFollowsMovedItem(t *testing.T) {
	t.Run("move carries pending and stale triggers, drops cancelled items", func(t *testing.T) {
		f := newWakeFixture(t)
		ctx := t.Context()
		o2 := unwrap(f.svc.CreateObjective(ctx, owner, "Second", 5))(t)
		kr2 := unwrap(f.svc.CreateKeyResult(ctx, owner, o2.ID, "Second result"))(t)
		oldShard, newShard := "KR:"+string(f.kr.ID), "KR:"+string(kr2.ID)

		alice, bob, carol := f.create(), f.create(), f.create()
		f.wake(alice)
		moved := unwrap(f.svc.MoveDossier(ctx, owner, alice.ID, alice.Rev, kr2.ID))(t)
		equal(t, "pending trigger moved", f.pendingOn(newShard, moved), 1)
		equal(t, "nothing left behind", f.pendingOn(oldShard, moved), 0)

		// A trigger raised before this rule still names the former key result.
		bob = unwrap(f.svc.MoveDossier(ctx, owner, bob.ID, bob.Rev, kr2.ID))(t)
		f.staleWake(bob, oldShard)
		// A cancelled item keeps no wake.
		f.steer(carol, domain.SteerCancel, domain.SteerPayload{})
		f.staleWake(carol, oldShard)

		f.sweep()
		equal(t, "stale trigger followed its item", f.pendingOn(oldShard, bob), 0)
		equal(t, "no run for the former key result", f.queuedOn(oldShard), 0)
		equal(t, "one run for the current key result", f.queuedOn(newShard), 1)
		for _, trigger := range f.triggers() {
			if trigger.DossierID == carol.ID && trigger.ConsumedByRunID == nil {
				t.Fatalf("cancelled item keeps pending trigger %s", trigger.ID)
			}
		}
	})

	t.Run("stranded run of a closed objective is cancelled once", func(t *testing.T) {
		f := newWakeFixture(t)
		ctx := t.Context()
		o2 := unwrap(f.svc.CreateObjective(ctx, owner, "Second", 5))(t)
		kr2 := unwrap(f.svc.CreateKeyResult(ctx, owner, o2.ID, "Second result"))(t)
		oldShard, newShard := "KR:"+string(f.kr.ID), "KR:"+string(kr2.ID)

		alice := f.create()
		f.wake(alice)
		f.sweep()
		equal(t, "run queued on the first key result", f.queuedOn(oldShard), 1)

		// Moving the item leaves the consumed trigger with its run; closing the objective strands it.
		unwrap(f.svc.MoveDossier(ctx, owner, alice.ID, alice.Rev, kr2.ID))(t)
		check(t, f.svc.SetObjectiveClosed(ctx, owner, f.kr.ObjectiveID, true))
		f.sweep()
		equal(t, "stranded run cancelled", f.cancelled(), 1)
		equal(t, "former shard has no run", f.queuedOn(oldShard), 0)
		equal(t, "item woken in the new shard", f.pendingOn(newShard, alice)+f.queuedOn(newShard), 1)

		f.sweep()
		f.sweep()
		equal(t, "cancelled exactly once", f.cancelled(), 1)
		equal(t, "one run in the new shard", f.queuedOn(newShard), 1)
	})

	t.Run("parked item in a closed objective is not woken", func(t *testing.T) {
		f := newWakeFixture(t)
		ctx := t.Context()
		alice := f.create()
		f.wake(alice)
		f.sweep()
		equal(t, "run queued", f.queuedOn("KR:"+string(f.kr.ID)), 1)

		f.steer(alice, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "waiting for bob"}})
		check(t, f.svc.SetObjectiveClosed(ctx, owner, f.kr.ObjectiveID, true))
		f.sweep()
		equal(t, "stranded run cancelled", f.cancelled(), 1)
		runs, journal := len(f.coordinatorRuns()), f.journalLen()

		for range 3 {
			f.sweep()
		}
		equal(t, "cancelled once across sweeps", f.cancelled(), 1)
		equal(t, "no run on the closed shard", f.queuedOn("KR:"+string(f.kr.ID)), 0)
		equal(t, "runs stay flat", len(f.coordinatorRuns()), runs)
		equal(t, "journal stays flat", f.journalLen(), journal)
	})
}

func TestMixedRuntimeExclusionsDoNotStrandCoordinatorShard(t *testing.T) {
	f := newWakeFixture(t)
	ctx := t.Context()
	other := unwrap(f.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "second", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte(t.Name())), Runtimes: []string{"other"},
	}))(t)
	second := domain.Principal{ID: other.ID, Kind: domain.PrincipalNode}
	unwrap(f.svc.ReportProbe(ctx, second, ReportProbeRequest{
		NodeID: other.ID, PoolID: "second-pool", Runtime: "other", OK: true, Models: []string{"model"},
	}))(t)
	reserved := unwrap(f.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "reserved", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("reserved")), Runtimes: []string{"reserve"},
	}))(t)
	unwrap(f.svc.ReportProbe(ctx, domain.Principal{ID: reserved.ID, Kind: domain.PrincipalNode}, ReportProbeRequest{
		NodeID: reserved.ID, PoolID: "reserved-pool", Runtime: "reserve", OK: true, Models: []string{"model"},
		RemainingPercent: new(0.0), QuotaWindow: domain.QuotaWindow{ReservePercent: new(100.0)},
	}))(t)
	queue := func(exclusion string) domain.Dossier {
		t.Helper()
		draft := f.draft()
		draft.RequiredCapabilities = []string{exclusion}
		d := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
		f.wake(d)
		return d
	}
	a := queue("not:fake")
	b := queue("not:other")
	f.sweep()

	first := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	for _, tc := range []struct {
		node domain.Principal
		item domain.Dossier
	}{{first, b}, {second, a}} {
		node := tc.node
		lease := unwrap(f.svc.PullLease(ctx, node, PullLeaseRequest{NodeID: node.ID}))(t)
		if !lease.Leased || lease.Run.Role != domain.RunCoordinator {
			t.Fatalf("node %s did not lease a coordinator for %s", node.ID, tc.item.ID)
		}
		decision := unwrap(f.svc.ApplyCoordinatorDecision(ctx, node, ApplyCoordinatorDecisionRequest{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{
				DossierID: tc.item.ID, BaseRev: f.dossier(tc.item.ID).Rev,
				Decision: domain.CoordNoAction, Brief: "No change needed.",
			},
		}))(t)
		equal(t, "coordinator applied a decision for its item", decision.Applied, true)
		unwrap(f.svc.RecordReceipt(ctx, node, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}))(t)
	}

	c := f.create()
	f.wake(c)
	f.sweep()
	equal(t, "later wake is queued", f.queuedOn("KR:"+string(f.kr.ID)), 1)
	equal(t, "later wake consumed", f.pendingOn("KR:"+string(f.kr.ID), c), 0)
}

func TestQueuedCoordinatorEndsWhenOnlyPoolIsFullyReserved(t *testing.T) {
	f := newWakeFixture(t)
	ctx := t.Context()
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	f.wake(f.create())
	f.sweep()
	runs := f.coordinatorRuns()
	equal(t, "initial coordinator count", len(runs), 1)
	id := runs[0].ID

	reportEmpty := func(reserve float64) {
		t.Helper()
		unwrap(f.svc.ReportProbe(ctx, node, ReportProbeRequest{
			NodeID: node.ID, PoolID: "pool", Runtime: "fake", OK: true, Models: []string{"strong"},
			RemainingPercent: new(0.0), QuotaWindow: domain.QuotaWindow{ReservePercent: &reserve},
		}))(t)
		f.sweep()
	}
	reportEmpty(10)
	equal(t, "coordinator waits for quota", f.queuedOn(runs[0].ShardKey), 1)
	reportEmpty(100)
	equal(t, "fully reserved coordinator cancelled", f.cancelled(), 1)
	cancelled := f.coordinatorRuns()[0]
	equal(t, "same run settled", cancelled.ID, id)
	equal(t, "run was never leased", cancelled.LeaseEpoch, int64(0))
	events := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunRevoked}}))(t)
	for _, event := range events {
		if event.EntityID == id && event.Detail.ReasonCode == coordinatorUnavailable {
			return
		}
	}
	t.Fatal("missing coordinator cancellation reason")
}

func TestQueuedCoordinatorReleasesShardWhenRoutingExcludesItsPool(t *testing.T) {
	f := newWakeFixture(t)
	ctx := t.Context()
	blocked := f.create()
	check(t, f.svc.(*service).update(ctx, l0, func(c command) error {
		return c.noteWakeTrigger(blocked, domain.WakeAcceptanceFailure, "acceptance failed")
	}))
	f.sweep()
	shard := "KR:" + string(f.kr.ID)
	equal(t, "initial coordinator queued", f.queuedOn(shard), 1)

	res := f.steer(f.dossier(blocked.ID), domain.SteerGoalAcceptance, domain.SteerPayload{
		RequiredCapabilities: ptr([]string{"not:fake"}),
	})
	equal(t, "routing change applied", res.Outcome, steer.Applied)
	f.sweep()
	equal(t, "blocked coordinator cancelled", f.cancelled(), 1)
	events := unwrap(f.svc.Audit(ctx, store.AuditFilter{
		DossierID: &blocked.ID, Kinds: []domain.EventKind{domain.EventL3Escalated},
	}))(t)
	equal(t, "blocked item handed to L3", len(events), 1)

	later := f.create()
	f.wake(later)
	f.sweep()
	equal(t, "later coordinator queued", f.queuedOn(shard), 1)
	equal(t, "later wake consumed", f.pendingOn(shard, later), 0)
}
