package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestEfficiencyViewCachedAggregates pins the Efficiency window-aggregate cache (see
// cachedEfficiencyView in queries.go): a second read of the same window, with nothing new on the
// ledger, must reuse the memoized aggregate instead of recomputing it. A ledger mutation that
// lands inside the same effRecomputeInterval must still be served from the memo, marked Stale
// (live-budget requirement 5); only once that interval has passed does the next read recompute.
func TestEfficiencyViewCachedAggregates(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	window := domain.TimeRange{From: f.clock.at.Add(-time.Hour), To: f.clock.at.Add(time.Hour)}

	before := f.db.tx.allVerdictsCalls
	first := unwrap(f.svc.EfficiencyView(ctx, window))(t)
	afterFirst := f.db.tx.allVerdictsCalls
	if afterFirst == before {
		t.Fatalf("first call for a window never read the ledger: calls stayed at %d", before)
	}
	if first.Stale {
		t.Fatalf("freshly computed view reported Stale")
	}

	second := unwrap(f.svc.EfficiencyView(ctx, window))(t)
	afterSecond := f.db.tx.allVerdictsCalls
	if afterSecond != afterFirst {
		t.Fatalf("second call for the same window, same ledger, recomputed: calls %d -> %d, want no change", afterFirst, afterSecond)
	}
	if second.Stale {
		t.Fatalf("unchanged ledger served as Stale")
	}

	// A ledger mutation inside the recompute interval must not force a recompute: the view is
	// served from the memo, marked Stale, rather than recomputed on every event.
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	soonAfterMutation := unwrap(f.svc.EfficiencyView(ctx, window))(t)
	afterSoonMutation := f.db.tx.allVerdictsCalls
	if afterSoonMutation != afterSecond {
		t.Fatalf("efficiency view recomputed within the recompute interval: calls %d -> %d", afterSecond, afterSoonMutation)
	}
	if !soonAfterMutation.Stale {
		t.Fatalf("view served from the memo after a mutation did not report Stale")
	}

	// Once the recompute interval has elapsed, the next read recomputes and is no longer Stale.
	f.clock.at = f.clock.at.Add(effRecomputeInterval + time.Second)
	fresh := unwrap(f.svc.EfficiencyView(ctx, window))(t)
	afterRecompute := f.db.tx.allVerdictsCalls
	if afterRecompute == afterSoonMutation {
		t.Fatalf("efficiency view did not recompute once the recompute interval elapsed: calls stayed at %d", afterSoonMutation)
	}
	if fresh.Stale {
		t.Fatalf("freshly recomputed view reported Stale")
	}
}

// TestEfficiencyCacheKeyIgnoresSubMinuteTo pins the minute-aligned window key (live-budget
// requirement 5): Insights sends to=<now> with millisecond precision, so two requests inside the
// same minute name different instants but the same aligned window and must share one cache entry.
func TestEfficiencyCacheKeyIgnoresSubMinuteTo(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)

	at := f.clock.at
	unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{From: at.Add(-time.Hour), To: at}))(t)
	before := f.db.tx.allVerdictsCalls
	later := at.Add(20 * time.Second)
	view := unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{From: later.Add(-time.Hour), To: later}))(t)
	if got := f.db.tx.allVerdictsCalls - before; got != 0 {
		t.Fatalf("sub-minute to=<now> missed the cache: aggregate re-ran %d time(s), want 0", got)
	}
	if view.Window.To.Second() != 0 || view.Window.To.Nanosecond() != 0 {
		t.Fatalf("view window end %v is not minute-aligned", view.Window.To)
	}
}
