package broker

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestRecoveryCapacityTrustsOnlyFreshUnits(t *testing.T) {
	at := domain.UTC(testNow)
	unmeasured := freshPool("pool-a", 5, at)
	unmeasured.RemainingUnits = domain.Unavailable[int]("probe_omitted_units", at)
	for name, tc := range map[string]struct {
		pool domain.PoolSnapshot
		want int
	}{
		"fresh units": {freshPool("pool-a", 5, at), 5},
		"exhausted":   {freshPool("pool-a", 0, at), 0},
		"old probe":   {freshPool("pool-a", 5, at.Add(-ProbeInterval)), 1},
		"unmeasured":  {unmeasured, 1},
	} {
		if got := RecoveryCapacity(tc.pool, at); got != tc.want {
			t.Errorf("%s: capacity = %d, want %d", name, got, tc.want)
		}
	}
}
