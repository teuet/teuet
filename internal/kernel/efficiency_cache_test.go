package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestEfficiencyExplicitWindowCountsSubMinuteEnd pins that an explicit time window is used as
// given for every figure: a first confirmation one second before an explicit end inside a minute
// must be counted rather than dropped by minute truncation.
func TestEfficiencyExplicitWindowCountsSubMinuteEnd(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	start := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	f.clock.at = start
	d := f.deliver(f.create())
	f.clock.at = start.Add(23 * time.Second)
	unwrap(f.svc.RecordVerdict(ctx, owner, verdict(d, "confirm-subminute", domain.DecisionApprove)))(t)

	end := start.Add(24 * time.Second)
	f.clock.at = end
	window := domain.TimeRange{From: start, To: end}
	view := unwrap(f.svc.EfficiencyView(ctx, window))(t)
	equal(t, "window", view.Window, window)
	if view.ItemElapsed == nil {
		t.Fatalf("ItemElapsed is nil")
	}
	equal(t, "item elapsed first confirmations", view.ItemElapsed.Current.Confirmed, 1)
	equal(t, "confirmed by basis", view.ConfirmedByBasis[domain.ConfirmHuman], 1)
}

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

// TestEfficiencyLiveWindowHitsMinuteCache pins that live efficiency reads still hit the cache
// inside the same minute: both the open default window (no explicit bounds) and Insights'
// minute-aligned window reuse the cached aggregate across sub-minute clock advances.
func TestEfficiencyLiveWindowHitsMinuteCache(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)

	// Open live window (no explicit bounds): two reads 20s apart hit the cache.
	unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
	before := f.db.tx.allVerdictsCalls
	f.clock.at = f.clock.at.Add(20 * time.Second)
	unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
	if got := f.db.tx.allVerdictsCalls - before; got != 0 {
		t.Fatalf("live default window missed the cache: aggregate re-ran %d time(s), want 0", got)
	}

	// Minute-aligned live window (Insights / teamHeadlineCost): two timestamps inside the same
	// minute align to the same bounds and share one cache entry.
	at := f.clock.at
	unwrap(f.svc.EfficiencyView(ctx, alignWindow(domain.TimeRange{From: at.Add(-time.Hour), To: at})))(t)
	before = f.db.tx.allVerdictsCalls
	later := at.Add(20 * time.Second)
	view := unwrap(f.svc.EfficiencyView(ctx, alignWindow(domain.TimeRange{From: later.Add(-time.Hour), To: later})))(t)
	if got := f.db.tx.allVerdictsCalls - before; got != 0 {
		t.Fatalf("minute-aligned live window missed the cache: aggregate re-ran %d time(s), want 0", got)
	}
	if view.Window.To.Second() != 0 || view.Window.To.Nanosecond() != 0 {
		t.Fatalf("view window end %v is not minute-aligned", view.Window.To)
	}
}

func TestEfficiencyReadsExactResourcesOnce(t *testing.T) {
	f := newFixture(t)
	at := utc(f.clock.at)
	window := domain.TimeRange{From: at.Add(-time.Hour), To: at}
	for i, w := range []domain.TimeRange{window, window, alignWindow(window)} {
		view := unwrap(f.svc.EfficiencyView(t.Context(), w))(t)
		equal(t, "resource window", view.TokenReport.Resources.Window, w)
		equal(t, "resource reads", f.db.tx.resourceReads, 1+i/2)
	}
}

// TestEfficiencyCacheDropsOldWindows pins that storing a new efficiency window evicts entries
// computed longer ago than effRecomputeInterval, while two requests in the same minute compute
// once and an older entry with an unchanged ledger cursor remains a valid hit until evicted.
func TestEfficiencyCacheDropsOldWindows(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)

	s := f.svc.(*service)
	const windowLen = 28 * 24 * time.Hour

	for i := 0; i < 10; i++ {
		before := f.db.tx.allVerdictsCalls
		at := f.clock.at
		unwrap(f.svc.EfficiencyView(ctx, alignWindow(domain.TimeRange{From: at.Add(-windowLen), To: at})))(t)
		afterFirst := f.db.tx.allVerdictsCalls
		if afterFirst == before {
			t.Fatalf("minute %d first request did not compute: calls stayed at %d", i, before)
		}

		later := at.Add(20 * time.Second)
		unwrap(f.svc.EfficiencyView(ctx, alignWindow(domain.TimeRange{From: later.Add(-windowLen), To: later})))(t)
		if got := f.db.tx.allVerdictsCalls; got != afterFirst {
			t.Fatalf("minute %d second request recomputed: calls %d -> %d, want no change", i, afterFirst, got)
		}

		s.effCacheMu.Lock()
		cacheLen := len(s.effCache)
		s.effCacheMu.Unlock()
		if cacheLen > 2 {
			t.Fatalf("minute %d cache holds %d entries, want at most 2", i, cacheLen)
		}

		if i < 9 {
			f.clock.at = f.clock.at.Add(time.Minute)
		}
	}

	// An entry older than effRecomputeInterval with an unchanged ledger cursor is still a valid
	// hit when asked for before another window is stored.
	lastAt := f.clock.at
	f.clock.at = f.clock.at.Add(2 * effRecomputeInterval)
	beforeHit := f.db.tx.allVerdictsCalls
	unwrap(f.svc.EfficiencyView(ctx, alignWindow(domain.TimeRange{From: lastAt.Add(-windowLen), To: lastAt})))(t)
	if got := f.db.tx.allVerdictsCalls; got != beforeHit {
		t.Fatalf("older entry with unchanged cursor missed cache: calls %d -> %d, want no change", beforeHit, got)
	}
}
