package evolution

import (
	"math"
	"testing"
	"time"
)

// TestDetectableDifferenceByEnumeration counts every outcome of both halves and checks that the
// reported difference is found with probability 0.8 and one percentage point less is not.
func TestDetectableDifferenceByEnumeration(t *testing.T) {
	binomial := func(n, k int, rate float64) float64 {
		p := 1.0
		for i := range k {
			p *= float64(n-i) / float64(i+1)
		}
		return p * math.Pow(rate, float64(k)) * math.Pow(1-rate, float64(n-k))
	}
	power := func(pairs int, diff float64) float64 {
		var sum float64
		for a := range pairs + 1 {
			for b := range pairs + 1 {
				gap, evidence := float64(a-b)/float64(pairs), 0.0
				for _, effect := range []float64{0.05, 0.1, 0.25, 0.5, 0.9} {
					evidence += math.Exp(2*float64(pairs)*(effect*gap-effect*effect/2)) / 5
				}
				if evidence >= 40 {
					sum += binomial(pairs, a, (1+diff)/2) * binomial(pairs, b, (1-diff)/2)
				}
			}
		}
		return sum
	}
	for _, pairs := range []int{8, 20} {
		got := detectableDifference(pairs, time.Time{})
		if got.Value == nil {
			t.Fatalf("%d pairs: %+v", pairs, got)
		}
		t.Logf("%d pairs: %.2f, power %.4f", pairs, *got.Value, power(pairs, *got.Value))
		if at, below := power(pairs, *got.Value), power(pairs, *got.Value-0.01); at < 0.8 || below >= 0.8 {
			t.Errorf("%d pairs: difference %v has power %v, one point less has %v", pairs, *got.Value, at, below)
		}
	}
}
