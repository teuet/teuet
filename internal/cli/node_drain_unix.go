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
// normally, bounded by the drain limit; a second signal cancels runCtx too, cancelling
// any run still in flight exactly like a lost lease. cmd/teuet/main.go leaves ctx itself
// uncancelled by signals for `node run` so those two stages are independent of its
// single-stage signal.NotifyContext.
func nodeDrainContexts(ctx context.Context, _ string) (claimCtx, runCtx context.Context, stop func(), err error) {
	claimCtx, cancelClaim := context.WithCancel(ctx)
	runCtx, cancelRun := context.WithCancel(ctx)
	done := make(chan struct{})
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-signals:
			cancelClaim()
		case <-done:
			return
		}
		select {
		case <-signals:
			cancelRun()
		case <-done:
		}
	}()
	return claimCtx, runCtx, func() {
		signal.Stop(signals)
		close(done)
		cancelClaim()
		cancelRun()
	}, nil
}

func nodeRunLifecycle(ctx context.Context, home string, foreground context.Context, run func(context.Context, context.Context) error) error {
	return run(ctx, foreground)
}
