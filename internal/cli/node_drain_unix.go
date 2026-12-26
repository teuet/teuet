//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// nodeDrainContexts gives the node's steady-state Run loop its claim and run
// lifetimes (SPEC §8.1): the first SIGINT/SIGTERM cancels claimCtx so the node stops
// leasing new runs immediately but keeps heartbeating and lets runs already leased finish
// normally, bounded by Config.DrainTimeout; a second signal cancels runCtx too, cancelling
// any run still in flight exactly like a lost lease. cmd/teuet/main.go leaves ctx itself
// uncancelled by signals for `node run` so those two stages are independent of its
// single-stage signal.NotifyContext.
func nodeDrainContexts(ctx context.Context, _ string) (claimCtx, runCtx context.Context, stop func(), err error) {
	claimCtx, cancelClaim := context.WithCancel(ctx)
	runCtx, cancelRun := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		first, stopFirst := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		select {
		case <-first.Done():
		case <-done:
			stopFirst()
			return
		}
		stopFirst()
		cancelClaim()

		second, stopSecond := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stopSecond()
		select {
		case <-second.Done():
			cancelRun()
		case <-done:
		}
	}()
	return claimCtx, runCtx, func() {
		close(done)
		cancelClaim()
		cancelRun()
	}, nil
}

func nodeRunLifecycle(ctx context.Context, home string, foreground context.Context, run func(context.Context, context.Context) error) error {
	return run(ctx, foreground)
}
