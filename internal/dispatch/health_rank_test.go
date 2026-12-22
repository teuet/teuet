package dispatch

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestRankArmsPrefersHealthyPoolAfterFailedProbe(t *testing.T) {
	failed := armCandidate{pool: domain.PoolSnapshot{ID: "pool-alice", ProbeOK: new(false)}}
	ok := armCandidate{pool: domain.PoolSnapshot{ID: "pool-bob"}}
	got := rankArms([]armCandidate{failed, ok}, armPreferences{}, false)
	if got[0].pool.ID != "pool-bob" {
		t.Fatalf("first = %s, want healthy pool-bob", got[0].pool.ID)
	}
}
