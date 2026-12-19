//go:build !race

package integration

import "time"

// raceScale is the identity outside -race builds; see timing_race.go.
func raceScale(d time.Duration) time.Duration {
	return d
}
