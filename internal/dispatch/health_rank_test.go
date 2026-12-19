package dispatch

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestRankArmsPrefersHealthyPoolBeforeFailure(t *testing.T) {
	frac := 0.05
	low := armCandidate{pool: domain.PoolSnapshot{ID: "pool-a", RemainingFraction: domain.Reading[float64]{Value: &frac}}}
	ok := armCandidate{pool: domain.PoolSnapshot{ID: "pool-b"}}
	got := rankArms([]armCandidate{low, ok}, armPreferences{}, false, "")
	if got[0].pool.ID != "pool-b" {
		t.Fatalf("first = %s, want healthy pool-b", got[0].pool.ID)
	}
}
