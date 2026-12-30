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
