package kernel

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

// countingReporter counts the efficiency aggregate runs (the metrics computation behind
// cachedEfficiencyView), separately from the team view's own ledger scans.
type countingReporter struct {
	metrics.Reporter
	runs int
}

func (c *countingReporter) Efficiency(ctx context.Context, window domain.TimeRange) (domain.EfficiencyView, error) {
	c.runs++
	return c.Reporter.Efficiency(ctx, window)
}

func countEfficiencyRuns(f *fixture) *countingReporter {
	cr := &countingReporter{Reporter: metrics.New(f.db, f.clock, time.Minute)}
	f.svc.(*service).cfg.Metrics = cr
	return cr
}

// TestTeamCostUsesStableWindowCache pins the team headline cost (CostPerConfirmedItem) to the
// shared efficiency cache with a stable window key: two reads a few seconds apart in the same
// minute name the same minute-aligned 28-day window, so the second read is served from the
// cache with the first read's figure and as_of, and nothing is recomputed.
func TestTeamCostUsesStableWindowCache(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	runs := countEfficiencyRuns(f)

	f.clock.at = time.Date(2030, 1, 15, 12, 10, 20, 500_000_000, time.UTC)
	first := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if runs.runs != 1 {
		t.Fatalf("first team read ran the efficiency aggregate %d time(s), want 1", runs.runs)
	}

	f.clock.at = time.Date(2030, 1, 15, 12, 10, 50, 900_000_000, time.UTC)
	second := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if runs.runs != 1 {
		t.Fatalf("second team read in the same minute recomputed the cost window: runs = %d, want 1", runs.runs)
	}
	if !reflect.DeepEqual(first.CostPerConfirmedItem, second.CostPerConfirmedItem) {
		t.Fatalf("cost figure changed inside the cache interval:\nfirst  %+v\nsecond %+v", first.CostPerConfirmedItem, second.CostPerConfirmedItem)
	}
}

// TestTeamViewRepeatReadComputesCostOnce pins requirement 2: two team reads within 60s run the
// efficiency aggregate exactly once, even when the reads land in different minutes.
func TestTeamViewRepeatReadComputesCostOnce(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	runs := countEfficiencyRuns(f)

	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	f.clock.at = f.clock.at.Add(30 * time.Second)
	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if runs.runs != 1 {
		t.Fatalf("two team reads within 60s ran the efficiency aggregate %d times, want exactly 1", runs.runs)
	}
}

// TestTeamHeadlineCostRecomputesAfterInterval checks the other side of the memo: once the
// recompute interval has elapsed, the next team read computes the headline again.
func TestTeamHeadlineCostRecomputesAfterInterval(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	runs := countEfficiencyRuns(f)

	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	f.clock.at = f.clock.at.Add(effRecomputeInterval + time.Second)
	unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if runs.runs != 2 {
		t.Fatalf("team headline ran the aggregate %d time(s) across an elapsed interval, want 2", runs.runs)
	}
}
