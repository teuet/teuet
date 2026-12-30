package testcmd

import (
	"context"
	"time"
)

// WaitTimeout bounds fixture waits on real processes and I/O.
const WaitTimeout = 2 * time.Minute

// WaitFor waits for an observable fixture state or for ctx to end.
func WaitFor(ctx context.Context, ready func() bool) error {
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}
