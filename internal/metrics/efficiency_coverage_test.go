package metrics

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func covRun(id domain.ID, tokens *int64, cost *float64) domain.Run {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end, basis := start.Add(time.Minute), domain.BasisMeasured
	return domain.Run{ID: id, Role: domain.RunWorker, QueuedAt: start, EndedAt: &end, Tokens: tokens, Cost: cost, CostBasis: &basis}
}

func TestCoverageTokensCountRunsThatHaveThem(t *testing.T) {
	tokens, zero := int64(1200), int64(0)
	_, _, total, ok := dossierExecutionTotals([]domain.Run{covRun("worker", &tokens, nil), covRun("verifier", &zero, nil)})
	if !ok || total != 1200 {
		t.Fatalf("tokens = %v, %v; want 1200, true", total, ok)
	}
	_, _, total, ok = dossierExecutionTotals([]domain.Run{covRun("worker", &tokens, nil), covRun("verifier", nil, nil)})
	if !ok || total != 1200 {
		t.Fatalf("partial tokens = %v, %v; want 1200, true", total, ok)
	}
	if _, _, _, ok = dossierExecutionTotals([]domain.Run{covRun("a", nil, nil)}); ok {
		t.Fatal("no run has tokens, want unavailable")
	}
}

func costWindow() domain.TimeRange {
	return domain.TimeRange{From: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}
}

func TestCoveragePartialCostSumsKnownRuns(t *testing.T) {
	two, three := 2.0, 3.0
	runs := []domain.Run{covRun("a", nil, &two), covRun("b", nil, &three), covRun("c", nil, nil)}
	confirmed := cohort{count: 1, dossiers: []domain.ID{"d1"}}
	runs[0].DossierID = &confirmed.dossiers[0]
	cost, _, _, _ := costMetrics(runs, nil, nil, confirmed, evidenceIndex{}, costWindow(), time.Now())
	if cost.Reading.Value == nil || *cost.Reading.Value != 5 {
		t.Fatalf("cost = %+v, want 5", cost.Reading)
	}
	if cost.Ratio == nil || cost.Ratio.Numerator != 1 || cost.Ratio.Denominator != 1 {
		t.Fatalf("coverage = %+v, want 1/1", cost.Ratio)
	}
	rows := dossierCosts([]domain.Dossier{}, withDossier(runs), nil, costWindow(), time.Now())
	if len(rows) != 1 || rows[0].CostUSD.Value == nil || *rows[0].CostUSD.Value != 5 {
		t.Fatalf("dossier cost rows = %+v, want 5", rows)
	}
}

func TestCoverageAllCostMissingIsUnavailable(t *testing.T) {
	runs := []domain.Run{covRun("a", nil, nil), covRun("b", nil, nil)}
	cost, share, _, _ := costMetrics(withDossier(runs), nil, nil, cohort{count: 1, dossiers: []domain.ID{"d1"}}, evidenceIndex{}, costWindow(), time.Now())
	for _, m := range []Measurement{cost, share} {
		if m.Reading.Value != nil || m.Reading.Unavailable == "" {
			t.Fatalf("%s = %+v, want unavailable with a reason", m.Name, m.Reading)
		}
	}
}

func withDossier(runs []domain.Run) []domain.Run {
	id := domain.ID("d1")
	for i := range runs {
		runs[i].DossierID = &id
	}
	return runs
}

// One run without a price and one without a breakdown used to remove the whole figure.
func TestPartialCostCarriesCoverage(t *testing.T) {
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	item := domain.ID("item")
	run := func(id domain.ID, model string, tokens int64, parts domain.TokenParts) domain.Run {
		return domain.Run{ID: id, DossierID: &item, Runtime: "local", Model: &model, Role: domain.RunWorker, EndedAt: &at, Tokens: &tokens, TokenParts: parts}
	}
	runs := domain.EstimateTokenParts([]domain.Run{
		run("counted", "example-model", 4_000_000, domain.TokenParts{Input: new(int64(1_000_000)), CacheRead: new(int64(2_000_000)), Output: new(int64(1_000_000))}),
		run("total-only", "example-model", 2_000_000, domain.TokenParts{}),
		run("other-total-only", "other-model", 2_000_000, domain.TokenParts{}),
		run("no-price", "unpriced-model", 3, domain.TokenParts{Input: new(int64(1)), CacheRead: new(int64(1)), Output: new(int64(1))}),
	})
	if got := runs[1]; !got.PartsEstimated || *got.Input != 500_000 || *got.CacheRead != 1_000_000 || *got.Output != 500_000 || got.CacheWrite != nil {
		t.Fatalf("total-only run = %+v, want the 1:2:1 mix of its runtime and model, marked", got.TokenParts)
	}
	if runs[2].PartsEstimated || runs[2].Input != nil {
		t.Fatalf("run of a model without a counted run = %+v, want it left as not measured", runs[2].TokenParts)
	}
	price := &domain.ModelPrice{Input: 2, CacheRead: 1, Output: 10}
	prices := ModelPrices([]domain.PoolSnapshot{{Runtime: "local", ModelCapabilities: []domain.ModelCapability{
		{Name: "example-model", Price: price}, {Name: "other-model", Price: price},
	}}})
	cost := prices.DossierCost(runs, at)
	if cost.Value == nil || *cost.Value != 14+7 || cost.Coverage == nil || *cost.Coverage != (domain.Coverage{Counted: 2, Estimated: 1, Of: 4}) {
		t.Fatalf("item cost = %+v (coverage %+v), want $21 from 2 of 4 runs, 1 estimated", cost, cost.Coverage)
	}
	if complete := prices.DossierCost(runs[:1], at); complete.Coverage != nil {
		t.Errorf("complete cost carries coverage %+v, want none", complete.Coverage)
	}
	if none := prices.DossierCost([]domain.Run{runs[2], run("other-total-only-2", "other-model", 1_000_000, domain.TokenParts{}), runs[3]}, at); none.Value != nil || none.Unavailable != "missing token breakdown (2), no price declared (1)" {
		t.Errorf("cost without a counted run = %+v, want cause counts without run IDs", none)
	}
	if missing := prices.DossierCost([]domain.Run{covRun("a", nil, nil), covRun("b", nil, nil)}, at); missing.Value != nil || missing.Unavailable != "missing run cost (2)" {
		t.Errorf("cost with missing run costs = %+v, want cause count without run IDs", missing)
	}

	// A figure below 80% complete in either window is not compared.
	view := domain.EfficiencyView{Primary: []domain.MetricReading{{Name: "cost", Reading: cost}, {Name: "full", Reading: domain.Measured(1.0, at)}}}
	applyPrior(&view, domain.EfficiencyView{Primary: []domain.MetricReading{{Name: "cost", Reading: domain.Measured(2.0, at)}, {Name: "full", Reading: domain.Measured(2.0, at)}}})
	if view.Primary[0].Prior.Value != nil || view.Primary[1].Prior.Value == nil {
		t.Errorf("priors = %+v and %+v, want none for the partial figure only", view.Primary[0].Prior, view.Primary[1].Prior)
	}
}
