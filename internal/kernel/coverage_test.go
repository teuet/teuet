package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestCoverageGaps(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	fresh := domain.NowView{
		Budget: domain.Measured(1.0, at), Quota: domain.Measured(0.5, at),
		NodeHealth: domain.Measured(1, at), DetectorAlerts: domain.Measured(0, at),
		Repositories: domain.Measured([]domain.RepositoryStatus{{RepoID: "r1", LastSuccess: domain.Measured(at, at)}}, at),
	}
	equal(t, "measured and fresh is empty", len(coverageGaps(fresh)), 0)

	stale := domain.Measured(at, at)
	stale.Stale = true
	fresh.Budget = domain.Unavailable[float64]("no spend cap", at)
	fresh.Repositories = domain.Measured([]domain.RepositoryStatus{{RepoID: "r1", LastSuccess: stale}}, at)
	got := coverageGaps(fresh)
	want := []domain.CoverageGap{
		{Area: "cost", Item: "budget_remaining_usd", Reason: "no spend cap"},
		{Area: "repositories", Item: "last_scan", Where: "r1", Stale: true},
	}
	equal(t, "unavailable with reason, then stale", len(got), len(want))
	for i := range want {
		equal(t, "gap", got[i], want[i])
	}
}

func TestNowCarriesCoverage(t *testing.T) {
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	v := unwrap(New(&testStore{}, clock, &sequentialIDs{}, Config{}, nil, nil).Now(t.Context(), owner.ID))(t)
	equal(t, "budget gap is reported", v.Coverage[0].Area, "cost")
}
