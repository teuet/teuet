package broker

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestAdmitPrefersHealthyPoolBeforeAnyFailure(t *testing.T) {
	at := domain.UTC(testNow)
	low := freshPool("pool-a", 500, at) // most units, but near its quota floor
	low.RemainingFraction = domain.Measured(0.05, at)
	healthy := freshPool("pool-b", 100, at)
	got := New(nil).Admit(AdmitRequest{CandidatePools: []domain.PoolSnapshot{low, healthy}, BatchSize: 1, Now: at})
	if !got.Admitted || got.PoolID != "pool-b" {
		t.Fatalf("admit = %+v, want healthy pool-b", got)
	}
}

func TestCapacityWaitNeedsEveryPoolInAcceptedBackoff(t *testing.T) {
	at := domain.UTC(testNow)
	retry := at.Add(time.Minute)
	down := freshPool("pool-a", 0, at)
	down.Runtime, down.Circuit, down.RetryAt = "codex", domain.CircuitOpen, &retry
	if until, ok := CapacityWait([]domain.PoolSnapshot{down}, "codex", at); !ok || !until.Equal(retry) {
		t.Fatalf("capacity wait = %v %v", until, ok)
	}
	up := freshPool("pool-b", 5, at)
	up.Runtime = "codex"
	if _, ok := CapacityWait([]domain.PoolSnapshot{down, up}, "codex", at); ok {
		t.Fatal("a healthy sibling pool means the run is not waiting on capacity")
	}
	if _, ok := CapacityWait([]domain.PoolSnapshot{down}, "claude", at); ok {
		t.Fatal("no pool serves the runtime")
	}
}
