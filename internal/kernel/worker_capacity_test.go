package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestWorkerCapacityHoldersInItemWithoutStallAlert(t *testing.T) {
	f := newFleetFixture(t)
	ctx := t.Context()
	svc := f.svc.(*service)
	svc.cfg.Dispatch = dispatch.New(f.ids)
	first, continued, waiting := f.create(), f.create(), f.create()
	now := f.clock.at
	leased := now.Add(-25 * time.Minute)
	queued := now.Add(-20 * time.Minute)
	pool := domain.PoolSnapshot{
		ID: "pool-1", NodeID: f.node.ID, Runtime: "fake",
		Models: []string{"fake-model"}, Circuit: domain.CircuitClosed,
		RemainingUnits: domain.Measured(4, now), LastProbeAt: &now, UpdatedAt: now,
	}
	put(&f.db.tx.pools, pool.ID, pool)
	for _, holder := range []struct {
		id domain.ID
		d  domain.Dossier
	}{{"first", first}, {"continued", continued}} {
		put(&f.db.tx.runs, holder.id, domain.Run{ID: holder.id, DossierID: &holder.d.ID, IntentRev: holder.d.Intent.Rev,
			Role: domain.RunWorker, NodeID: f.node.ID, PoolID: pool.ID, Runtime: pool.Runtime, LeaseEpoch: 1,
			QueuedAt: leased, LeasedAt: &leased, LeaseExpiresAt: new(now.Add(5 * time.Minute))})
	}
	for _, d := range []domain.Dossier{continued, waiting} {
		id := "prior-" + d.ID
		put(&f.db.tx.runs, id, domain.Run{ID: id, DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker,
			LeaseEpoch: 1, QueuedAt: leased.Add(-time.Hour), EndedAt: &leased, Outcome: new(domain.RunFailed)})
	}
	put(&f.db.tx.runs, "waiting", domain.Run{ID: "waiting", DossierID: &waiting.ID, Role: domain.RunWorker,
		IntentRev: waiting.Intent.Rev, QueuedAt: queued, Cause: domain.RunCauseRejected})
	beat := func(capacity domain.NodeCapacity) {
		t.Helper()
		check(t, f.db.Update(ctx, func(tx store.Tx) error {
			return tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{
				NodeID: f.node.ID, LastSeenAt: f.clock.at, Capacity: &capacity,
			}, time.Time{}, nil, false)
		}))
	}
	beat(domain.NodeCapacity{Active: 2, Reason: "given limit"})
	view := unwrap(svc.DossierView(ctx, waiting.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil {
		t.Fatalf("waiting item has no reason: %+v", view.Wait)
	}
	reason := view.Wait.Detail.Token
	for _, want := range []string{
		"item " + string(first.ID) + ", run first (first round since " + leased.Format(time.RFC3339),
		"item " + string(continued.ID) + ", run continued (continued round since " + leased.Format(time.RFC3339),
	} {
		if !strings.Contains(reason, want) {
			t.Errorf("want %q in item wait %q", want, reason)
		}
	}
	stalled := func(state *domain.AlertState) bool {
		t.Helper()
		check(t, svc.Sweep(ctx))
		alerts := unwrap(f.db.tx.Alerts(ctx, state))(t)
		return slices.ContainsFunc(alerts, func(a domain.Alert) bool {
			return a.Kind == domain.AlertDispatchStall && slices.Contains(a.DossierIDs, waiting.ID)
		})
	}
	const pressure = "CPU pressure (58.00% some stalls over one minute)"
	for _, reading := range []struct {
		reason, cause string
	}{
		{"given limit", domain.WaitLimit},
		{pressure, domain.WaitPressure},
		{"given limit", domain.WaitLimit},
	} {
		beat(domain.NodeCapacity{Active: 2, Reason: reading.reason})
		view := unwrap(svc.DossierView(ctx, waiting.ID))(t)
		equal(t, "visible wait cause", view.Wait.ResourceCause(), reading.cause)
		if view.Wait.Until != nil || view.Wait.UntilUnavailable != "waiting_for_live_runs" {
			t.Errorf("wait for %s behind live runs has a deadline: %+v", reading.reason, view.Wait)
		}
		if stalled(nil) {
			t.Errorf("wait for %s behind live runs created a stall alert", reading.reason)
		}
		f.clock.at = f.clock.at.Add(time.Minute)
	}
	equal(t, "recorded minutes of pressure", f.db.tx.runs["waiting"].Resources.Wait.ByCause[domain.WaitPressure], 1)
	for _, id := range []domain.ID{"first", "continued"} {
		run := f.db.tx.runs[id]
		run.EndedAt, run.Outcome = &now, new(domain.RunSucceeded)
		put(&f.db.tx.runs, id, run)
	}
	beat(domain.NodeCapacity{Reason: pressure})
	if !stalled(new(domain.AlertOpen)) {
		t.Error("the queued worker did not raise a stall after the machine emptied")
	}
	run := f.db.tx.runs["first"]
	run.ID = "next"
	run.EndedAt, run.Outcome = nil, nil
	put(&f.db.tx.runs, run.ID, run)
	beat(domain.NodeCapacity{Active: 1, Reason: "memory"})
	if stalled(new(domain.AlertOpen)) {
		t.Error("the open stall did not close when the worker was behind a live run")
	}
}
