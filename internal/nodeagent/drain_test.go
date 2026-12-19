package nodeagent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// countingPullClient counts PullLease calls so a test can assert the node stopped
// claiming new leases, on top of a fakeKernelClient's existing behavior.
type countingPullClient struct {
	*fakeKernelClient
	pulls atomic.Int64
}

func (c *countingPullClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	c.pulls.Add(1)
	return c.fakeKernelClient.PullLease(ctx, req)
}

// TestNodeDrainFinishesInFlightRunAndStopsClaiming is the dossier's required test
// for node draining (SPEC §8.1): the first cancellation of the node's claim
// context must stop new leases immediately, while a run already leased keeps
// running on the separate run context, reports succeeded normally, and Run
// returns nil once draining completes.
func TestNodeDrainFinishesInFlightRunAndStopsClaiming(t *testing.T) {
	run := domain.Run{ID: "run-1", Role: domain.RunReviewer, Runtime: "fake", WorktreePath: t.TempDir(), LeaseEpoch: 1}
	client := &countingPullClient{fakeKernelClient: &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run}},
	}}

	started := make(chan struct{})
	release := make(chan struct{})
	rt := &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}

	ag := New(Config{
		NodeID: "node-1", Concurrency: 1, HeartbeatInterval: 5 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}},
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	claimCtx, cancelClaim := context.WithCancel(t.Context())
	runCtx, cancelRun := context.WithCancel(t.Context())
	t.Cleanup(cancelRun)
	done := make(chan error, 1)
	go func() { done <- ag.Run(claimCtx, runCtx) }()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the run to start")
	}

	// First signal: drain. Claiming must stop immediately; the in-flight run must not.
	cancelClaim()

	pullsAtDrain := client.pulls.Load()
	time.Sleep(50 * time.Millisecond) // several poll intervals
	if got := client.pulls.Load(); got != pullsAtDrain {
		t.Fatalf("PullLease called again after drain started: %d -> %d", pullsAtDrain, got)
	}

	select {
	case <-done:
		t.Fatal("Run returned before its in-flight run finished")
	default:
	}

	close(release) // let the in-flight run finish

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil after a clean drain", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run to return after the in-flight run finished")
	}

	client.mu.Lock()
	receipts := client.receipts
	client.mu.Unlock()
	if len(receipts) != 1 || receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v, want one succeeded receipt for the in-flight run", receipts)
	}
	if got := client.pulls.Load(); got != pullsAtDrain {
		t.Fatalf("PullLease called again during shutdown: %d -> %d", pullsAtDrain, got)
	}
}
