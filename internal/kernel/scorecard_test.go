package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func scorecardRun(id, dossierID domain.ID, runtime, model, effort string, outcome domain.RunOutcome, started time.Time) domain.Run {
	m := model
	ended := started.Add(time.Minute)
	measured := domain.BasisMeasured
	cost := 1.5
	return domain.Run{
		ID: id, DossierID: &dossierID, Role: domain.RunWorker, Runtime: runtime, Model: &m, Effort: effort,
		QueuedAt: started, EndedAt: &ended, Outcome: &outcome, CostBasis: &measured, Cost: &cost,
	}
}

// One run that cannot be priced used to remove the median cost of its whole work type.
func TestScorecardCostCoversCountedRuns(t *testing.T) {
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	mixed := domain.Measured(5.0, at)
	mixed.Coverage = &domain.Coverage{Counted: 1, Estimated: 1, Of: 1}
	unpriced := scorecardSample{cost: domain.Unavailable[float64]("no price declared for local/example-model", at)}
	samples := []scorecardSample{{cost: domain.Measured(1.0, at)}, {cost: domain.Measured(3.0, at)}, {cost: mixed}, unpriced, {}}

	cost := buildScorecardRow("bugfix", samples, at).Cost
	if cost.Value == nil || *cost.Value != 3 || cost.Coverage == nil || *cost.Coverage != (domain.Coverage{Counted: 3, Estimated: 1, Of: 5}) {
		t.Fatalf("cost = %+v (coverage %+v), want the median 3 of 3 of 5 runs, 1 estimated", cost, cost.Coverage)
	}
	if complete := buildScorecardRow("bugfix", samples[:2], at).Cost; complete.Value == nil || complete.Coverage != nil {
		t.Errorf("complete cost = %+v, want a value without coverage", complete)
	}
	if none := buildScorecardRow("bugfix", samples[3:], at).Cost; none.Value != nil || none.Unavailable != unpriced.cost.Unavailable {
		t.Errorf("cost without a counted run = %+v, want unavailable with the reason", none)
	}
}
