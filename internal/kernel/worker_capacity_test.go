package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

func TestWorkerCapacityHoldersInItemAndStallAlert(t *testing.T) {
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
		RemainingUnits: domain.Measured(2, now), LastProbeAt: &now, UpdatedAt: now,
	}
	put(&f.db.tx.pools, pool.ID, pool)
	for _, holder := range []struct {
		id domain.ID
		d  domain.Dossier
	}{{"first", first}, {"continued", continued}} {
		put(&f.db.tx.runs, holder.id, domain.Run{ID: holder.id, DossierID: &holder.d.ID, IntentRev: holder.d.Intent.Rev,
			Role: domain.RunWorker, NodeID: f.node.ID, PoolID: pool.ID, Runtime: pool.Runtime, LeaseEpoch: 1,
			QueuedAt: leased, LeasedAt: &leased, LeaseExpiresAt: new(now.Add(time.Minute))})
	}
	for _, d := range []domain.Dossier{continued, waiting} {
		id := "prior-" + d.ID
		put(&f.db.tx.runs, id, domain.Run{ID: id, DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker,
			LeaseEpoch: 1, QueuedAt: leased.Add(-time.Hour), EndedAt: &leased, Outcome: new(domain.RunFailed)})
	}
	put(&f.db.tx.runs, "waiting", domain.Run{ID: "waiting", DossierID: &waiting.ID, Role: domain.RunWorker,
		IntentRev: waiting.Intent.Rev, QueuedAt: queued, Cause: domain.RunCauseRejected})
	view := unwrap(svc.DossierView(ctx, waiting.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil {
		t.Fatalf("waiting item has no reason: %+v", view.Wait)
	}
	reason := view.Wait.Detail.Token
	check(t, svc.Sweep(ctx))
	alerts := unwrap(f.db.tx.Alerts(ctx, nil))(t)
	i := slices.IndexFunc(alerts, func(a domain.Alert) bool {
		return a.Kind == domain.AlertDispatchStall && slices.Contains(a.DossierIDs, waiting.ID)
	})
	if i < 0 {
		t.Fatalf("no dispatch stall for %s in %+v", waiting.ID, alerts)
	}
	for _, want := range []string{
		"item " + string(first.ID) + ", run first (first round since " + leased.Format(time.RFC3339),
		"item " + string(continued.ID) + ", run continued (continued round since " + leased.Format(time.RFC3339),
	} {
		if !strings.Contains(reason, want) || !strings.Contains(alerts[i].Message, want) {
			t.Errorf("want %q in item wait %q and stall %q", want, reason, alerts[i].Message)
		}
	}
}
