package kernel

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Team reads reuse a minute-aligned cost without running the efficiency report.
func TestTeamCostUsesStableWindowCache(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	seedConfirmedCosts(f, 1)

	f.clock.at = time.Date(2030, 1, 15, 12, 10, 20, 500_000_000, time.UTC)
	first := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if f.db.tx.headlineReads != 1 {
		t.Fatalf("first team read ran the hosted usage query %d time(s), want 1", f.db.tx.headlineReads)
	}

	f.clock.at = time.Date(2030, 1, 15, 12, 10, 50, 900_000_000, time.UTC)
	second := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if f.db.tx.headlineReads != 1 {
		t.Fatalf("second team read in the same minute recomputed the cost window: runs = %d, want 1", f.db.tx.headlineReads)
	}
	if !reflect.DeepEqual(first.CostPerConfirmedItem, second.CostPerConfirmedItem) {
		t.Fatalf("cost figure changed inside the cache interval:\nfirst  %+v\nsecond %+v", first.CostPerConfirmedItem, second.CostPerConfirmedItem)
	}
}

// Two team reads within 60s share one cost calculation across minute boundaries.
func TestTeamViewRepeatReadComputesCostOnce(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	seedConfirmedCosts(f, 1)

	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	f.clock.at = f.clock.at.Add(30 * time.Second)
	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if f.db.tx.headlineReads != 1 {
		t.Fatalf("two team reads within 60s ran the hosted usage query %d times, want exactly 1", f.db.tx.headlineReads)
	}
}

// TestTeamHeadlineCostRecomputesAfterInterval checks the other side of the memo: once the
// recompute interval has elapsed, the next team read computes the headline again.
func TestTeamHeadlineCostRecomputesAfterInterval(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	seedConfirmedCosts(f, 1)

	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	f.clock.at = f.clock.at.Add(effRecomputeInterval + time.Second)
	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if f.db.tx.headlineReads != 2 {
		t.Fatalf("team headline ran the aggregate %d time(s) across an elapsed interval, want 2", f.db.tx.headlineReads)
	}
}

func seedConfirmedCosts(f *fixture, n int) {
	at := f.clock.at.Add(-time.Hour)
	for i := range n {
		id := domain.ID(fmt.Sprintf("item-%05d", i))
		put(&f.db.tx.dossiers, id, domain.Dossier{ID: id, KRID: f.kr.ID, Owner: owner.ID, State: domain.DossierConfirmed, ConfirmedAt: &at, CreatedAt: at, LastEventAt: at, ComplexityTier: ptr(domain.ComplexityM)})
		put(&f.db.tx.runs, id, domain.Run{ID: id, DossierID: &id, Role: domain.RunWorker, QueuedAt: at.Add(-time.Minute), LeasedAt: new(at.Add(-time.Minute)), EndedAt: &at, Cost: new(float64(i + 1)), CostBasis: ptr(domain.BasisMeasured)})
	}
}

func TestTeamCostMatchesEfficiency(t *testing.T) {
	f := newFixture(t)
	seedConfirmedCosts(f, 2000)
	ctx := t.Context()
	at := f.clock.at
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	equal(t, "resource reports during team read", f.db.tx.resourceReads, 0)
	if f.db.tx.headlineReads != 1 {
		t.Fatalf("team read %d hosted usage lists", f.db.tx.headlineReads)
	}
	view := unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{From: at.Add(-28 * 24 * time.Hour), To: at}))(t)
	for _, m := range view.Primary {
		if m.Name != "cost_per_confirmed_dossier" {
			continue
		}
		want := m.Reading
		if want.Value == nil || *want.Value != 1000.5 {
			t.Fatalf("cost = %+v", want)
		}
		want.Note = "2000/2000 items priced"
		if !reflect.DeepEqual(team.CostPerConfirmedItem, want) {
			t.Fatalf("team cost %+v, want %+v", team.CostPerConfirmedItem, want)
		}
		return
	}
	t.Fatal("missing cost metric")
}
