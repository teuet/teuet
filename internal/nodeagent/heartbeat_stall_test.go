package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

type stalledHeartbeatClient struct {
	*fakeKernelClient
	stalled chan struct{}
	resume  <-chan time.Time
}

func (c *stalledHeartbeatClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	if c.stalled != nil {
		stalled := c.stalled
		c.stalled = nil
		close(stalled)
		select {
		case <-ctx.Done():
			return kernel.HeartbeatResult{}, ctx.Err()
		case <-c.resume:
		}
	}
	return c.fakeKernelClient.Heartbeat(ctx, req)
}

func TestShortHeartbeatIntervalAllowsSlowReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &stalledHeartbeatClient{
			fakeKernelClient: &fakeKernelClient{},
			stalled:          make(chan struct{}),
			resume:           time.After(time.Second),
		}
		ag := New(Config{NodeID: "node", HeartbeatInterval: 10 * time.Millisecond},
			client, nil, nil, nil, nil, wallClock{}).(*agent)
		if err := ag.sendHeartbeat(t.Context()); err != nil {
			t.Fatalf("heartbeat with a reply after one second: %v", err)
		}
	})
}

type stalledWorktree struct {
	WorktreeManager
	block func(context.Context) error
}

func (w stalledWorktree) Prepare(ctx context.Context, _ string, _, _ domain.ID, _ bool, _ string) (Worktree, error) {
	return Worktree{}, w.block(ctx)
}

type stalledProbe struct {
	plugin.Runtime
	block func(context.Context) error
}

func (r stalledProbe) Probe(ctx context.Context, _ plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	return plugin.ProbeResponse{}, r.block(ctx)
}

func TestHeartbeatContinuesThroughLocalAndNetworkStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stall := func() (func(context.Context) error, <-chan struct{}) {
			entered := make(chan struct{})
			return func(ctx context.Context) error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}, entered
		}
		worktree, worktreeEntered := stall()
		probe, probeEntered := stall()
		memoryEntered := make(chan struct{})
		heartbeatEntered := make(chan struct{})
		client := &stalledHeartbeatClient{fakeKernelClient: &fakeKernelClient{}, stalled: heartbeatEntered}
		spec := RuntimeSpec{Name: "fake", PoolID: "pool"}
		ag := New(Config{
			NodeID: "node", HeartbeatInterval: 30 * time.Second,
			NodeConfig: NodeConfig{Runtimes: []RuntimeSpec{spec}},
			Machine: func() Machine {
				return Machine{runMemory: func([]string) (map[string]uint64, error) {
					close(memoryEntered)
					<-ctx.Done()
					return nil, ctx.Err()
				}}
			},
		}, client, nil, stalledWorktree{block: worktree}, nil, nil, wallClock{}).(*agent)
		run := domain.Run{ID: leaseA.RunID, LeaseEpoch: leaseA.LeaseEpoch, DossierID: ptr(domain.ID("item")), Role: domain.RunWorker, Runtime: spec.Name}
		defer ag.trackLease(run)() // the lease is granted before its worktree is prepared

		go func() { _ = ag.sampleRunMemory(ctx) }()
		go func() { _, _ = ag.probeSpec(ctx, spec, stalledProbe{Runtime: &fakeRuntime{}, block: probe}, true, nil) }()
		root := t.TempDir()
		go func() {
			pull := kernel.PullLeaseResult{RepoIDs: []domain.ID{"repo"}}
			_, _ = ag.prepareRuntimeWorkspace(ctx, run, &pull, map[domain.ID]string{"repo": root})
		}()
		<-memoryEntered
		<-probeEntered
		<-worktreeEntered
		stop := ag.maybeStartRunHeartbeat(ctx)
		defer stop()
		time.Sleep(30 * time.Second)
		<-heartbeatEntered
		grantedAt := ag.now()
		time.Sleep(3 * time.Minute)
		synctest.Wait()

		check := func() error {
			deadline := grantedAt.Add(dispatch.LeaseTTL)
			beats := client.heartbeatSnapshot()
			for _, hb := range beats {
				if !hb.NodeNow.Before(deadline) || len(hb.Leases) != 1 ||
					hb.Leases[0].RunID != run.ID || hb.Leases[0].LeaseEpoch != run.LeaseEpoch {
					return fmt.Errorf("missed lease renewal before %s: %+v", deadline, hb)
				}
				deadline = hb.NodeNow.Add(dispatch.LeaseTTL)
			}
			if len(beats) != 6 || !ag.now().Before(deadline) {
				return errors.New("expected all six scheduled renewals after the stalled heartbeat")
			}
			return nil
		}
		if err := check(); err != nil {
			t.Fatal(err)
		}
	})
}

// An initial timeout must not postpone the first upgrade check by the full
// upgrade polling interval after a subsequent heartbeat learns the target.
func TestUpgradeCheckAfterFirstHeartbeatTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &stalledHeartbeatClient{
			fakeKernelClient: &fakeKernelClient{heartbeatResult: kernel.HeartbeatResult{TargetVersion: upgradeVersion}},
			stalled:          make(chan struct{}),
		}
		ag := New(Config{
			NodeID: "node", Version: "v0.1.0", UpgradePolicy: UpgradePolicy{Mode: UpgradeModeNotify},
			HeartbeatInterval: time.Second, UpgradeCheckInterval: time.Hour,
			Machine: func() Machine { return Machine{} },
		}, client, nil, nil, nil, nil, wallClock{}).(*agent)
		defer runNode(t, ag)()

		time.Sleep(dispatch.LeaseTTL/4 + 2*time.Second)
		synctest.Wait()
		beat := client.lastHeartbeat()
		if beat.Upgrade == nil || beat.Upgrade.Available != upgradeVersion {
			t.Fatalf("last heartbeat upgrade = %+v, want advertised target %s", beat.Upgrade, upgradeVersion)
		}
	})
}
