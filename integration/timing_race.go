//go:build race

package integration

import "time"

// raceScale lengthens a fixed-wall-clock deadline for drills that wait on a
// background teuet watch/node subprocess. go test -race sets this "race"
// build tag automatically; its instrumentation slows goroutine scheduling by
// roughly 5-10x, which can push a deadline tuned for a plain build past the
// point where an already-correct, already-finished pipeline is observed.
func raceScale(d time.Duration) time.Duration {
	return d * 8
}
