package nodeagent

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func wallRun(t *testing.T, wall *time.Duration, handler func(context.Context, plugin.StartRequest, func(plugin.Event) error) error) (*fakeKernelClient, *agent, chan error) {
	t.Helper()
	return wallRunWithRuntime(t, wall, &fakeRuntime{startHandler: handler})
}

func wallRunWithRuntime(t *testing.T, wall *time.Duration, rt *fakeRuntime) (*fakeKernelClient, *agent, chan error) {
	t.Helper()
	run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake"}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}, Brief: "work", WallCap: wall}}}
	ag := &agent{
		cfg:          Config{HeartbeatInterval: 5 * time.Millisecond},
		client:       client,
		runtimes:     map[string]plugin.Runtime{"fake": rt},
		activeLeases: make(map[domain.ID]int64),
	}
	done := make(chan error, 1)
	go func() { _, err := ag.RunOnce(t.Context()); done <- err }()
	return client, ag, done
}

func requireWallFailure(t *testing.T, client *fakeKernelClient) {
	t.Helper()
	if len(client.receipts) != 1 {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	r := client.receipts[0]
	if r.Outcome != domain.RunFailed || !strings.Contains(r.ErrorMessage, "run_wall_exceeded") {
		t.Fatalf("receipt = %+v, want a run_wall_exceeded failure", r)
	}
}

type blockingWorkerStartClient struct {
	*fakeKernelClient
}

func (c *blockingWorkerStartClient) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	if req.Start == nil {
		return c.fakeKernelClient.LiveMessages(ctx, req)
	}
	<-ctx.Done()
	return kernel.LiveMessagesResult{}, ctx.Err()
}

func TestRunWallExpiresDuringWorkerStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wall := 10 * time.Millisecond
		run := domain.Run{
			ID: "run", LeaseEpoch: 1, DossierID: ptr(domain.ID("item")),
			Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice",
		}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{
			{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}, Brief: "work", WallCap: &wall},
		}}
		rt := &fakeRuntime{}
		ag := aliceNode(t, Config{}, &blockingWorkerStartClient{client}, rt)
		if _, err := ag.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		requireWallFailure(t, client)
		if len(rt.startReqs) != 0 || len(rt.resumeReqs) != 0 {
			t.Fatal("runtime started after the wall cap expired")
		}
	})
}

// A runtime that honors cancellation is terminated at the dossier wall cap and the run
// fails with a clear reason; heartbeats stop carrying the lease once the budget is spent.
func TestRunWallTerminatesSlowRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wall := 60 * time.Millisecond
		var terminated bool
		client, ag, done := wallRun(t, &wall, func(ctx context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
			<-ctx.Done()
			terminated = true
			return ctx.Err()
		})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !terminated {
			t.Fatal("runtime was not cancelled")
		}
		requireWallFailure(t, client)
		if len(ag.snapshotLeases()) != 0 {
			t.Fatal("lease still tracked after the run ended")
		}
	})
}

// A wedged runtime that ignores cancellation must not be heartbeated past the budget.
func TestRunWallStopsHeartbeatingWedgedRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wall := 40 * time.Millisecond
		release := make(chan struct{})
		defer close(release)
		client, _, done := wallRun(t, &wall, func(_ context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
			<-release
			return nil
		})
		// The fake clock drives a heartbeat on either side of the wall deadline.
		synctest.Wait()
		time.Sleep(wall + 2*5*time.Millisecond)
		synctest.Wait()
		sawLease, dropped := false, false
		client.mu.Lock()
		for _, hb := range client.heartbeats {
			if len(hb.Leases) > 0 {
				sawLease = true
			} else if sawLease {
				dropped = true
			}
		}
		client.mu.Unlock()
		if !dropped {
			t.Error("heartbeats did not drop the wedged run after the wall budget")
		}
		release <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		requireWallFailure(t, client)
	})
}

func TestRunWallDefaultAppliesWithoutDossierCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := defaultRunWall
		defaultRunWall = 40 * time.Millisecond
		t.Cleanup(func() { defaultRunWall = old })
		client, _, done := wallRun(t, nil, func(ctx context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
			<-ctx.Done()
			return ctx.Err()
		})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		requireWallFailure(t, client)
	})
}
