package kernel

import (
	"context"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// wakeFixture is the plain fixture with the real coordinator wired in.
type wakeFixture struct {
	*fixture
	coord coord.Waker
}

func newWakeFixture(t *testing.T) *wakeFixture {
	t.Helper()
	f := newFixture(t)
	w := coord.New(f.ids)
	f.svc = New(f.db, f.clock, f.ids, Config{Coord: w, LocalExecutor: &LocalExecutor{NodeID: "node", Runtime: "local", CostCap: 20}},
		testSteer{ids: f.ids}, nil)
	return &wakeFixture{f, w}
}

func (f *wakeFixture) update(fn func(ctx context.Context, tx store.Tx) error) {
	f.t.Helper()
	check(f.t, f.db.Update(f.t.Context(), func(tx store.Tx) error { return fn(f.t.Context(), tx) }))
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
