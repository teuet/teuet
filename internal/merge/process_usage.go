package merge

import (
	"context"
	"os"
)

type processUsageKey struct{}

// WithProcessUsage observes the wait result of each command started for a run.
func WithProcessUsage(ctx context.Context, observe func(*os.ProcessState, bool)) context.Context {
	return context.WithValue(ctx, processUsageKey{}, observe)
}

// ObserveProcess reports a reaped command. Incomplete means some descendants
// could have escaped the command's own wait accounting.
func ObserveProcess(ctx context.Context, state *os.ProcessState, incomplete bool) {
	if observe, ok := ctx.Value(processUsageKey{}).(func(*os.ProcessState, bool)); ok {
		observe(state, incomplete)
	}
}

type processStartKey struct{}

// WithProcessStart is told when a command of a run has started and is still running.
func WithProcessStart(ctx context.Context, started func()) context.Context {
	return context.WithValue(ctx, processStartKey{}, started)
}
