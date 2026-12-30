package nodeagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/kernel"
)

// RunOnce pulls and executes at most one leased run (SPEC §4.1).
func (a *agent) RunOnce(ctx context.Context) (bool, error) {
	return a.pullAndRun(ctx, nil)
}

func (a *agent) pullAndRun(ctx context.Context, target *dispatch.AcceptanceTarget) (bool, error) {
	if a.client == nil {
		return false, errors.New("kernel client is required")
	}
	// Reap, once, before this node claims its first lease (SPEC §9.11): any adapter
	// process group a prior incarnation of this node left running is this node's own
	// responsibility, and it must not start claiming work while one might still be
	// running unsupervised.
	a.reapOnce.Do(a.reapLeftovers)
	capacity, pull, done, err := a.claimRun(ctx, ctx, "", target)
	if err != nil {
		return false, err
	}
	if !pull.Leased || pull.Run == nil {
		if !capacity.Allowed {
			return false, &RunCapacityError{capacity}
		}
		return false, nil
	}
	defer done()
	sampleCtx, stopSampling := context.WithCancel(ctx)
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		runPeriodic(sampleCtx, memorySampleInterval, a.sampleRunMemory)
	}()
	defer func() {
		stopSampling()
		<-sampled
	}()
	return true, a.runClaimedLease(ctx, pull)
}

// RunUntilLeased polls for a single lease and reports whether it ran one. When the timeout ends
// while the node may start no model run, the error is a *RunCapacityError with the reason.
func (a *agent) RunUntilLeased(ctx context.Context, timeout time.Duration, target *dispatch.AcceptanceTarget) (bool, error) {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(a.cfg.PollInterval)
	defer ticker.Stop()
	for {
		worked, err := a.pullAndRun(ctx, target)
		var full *RunCapacityError
		if worked || err != nil && !errors.As(err, &full) {
			return worked, err
		}
		select {
		case <-deadline.Done():
			return false, cmp.Or(ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

func (a *agent) wakePoll() {
	select {
	case a.workReady <- struct{}{}:
	default:
	}
}

func (a *agent) pollLeases(claimCtx, runCtx context.Context, runs *sync.WaitGroup) {
	a.reapOnce.Do(a.reapLeftovers)
	backoff := time.Second
	for claimCtx.Err() == nil {
		_, pull, done, err := a.claimRun(claimCtx, runCtx, a.instance, nil)
		if err == nil && done != nil {
			if runCtx.Err() != nil && context.Cause(runCtx) != ErrInterrupted {
				done()
				return
			}
			runs.Go(func() {
				defer done()
				_ = a.runClaimedLease(runCtx, pull)
			})
			backoff = time.Second
			continue
		}
		select {
		case <-claimCtx.Done():
			return
		case <-a.workReady:
			backoff = time.Second
		case <-time.After(min(jitter(backoff), dispatch.HeartbeatInterval)):
			backoff = min(2*backoff, dispatch.HeartbeatInterval)
		}
	}
}

// claimRun counts a leased run before advertising capacity again.
func (a *agent) claimRun(claimCtx, runCtx context.Context, instance string, target *dispatch.AcceptanceTarget) (RunCapacity, kernel.PullLeaseResult, func(), error) {
	a.checkAdmission.Lock()
	defer func() {
		a.checkAdmission.Unlock()
		a.mu.Lock()
		a.notifyCheckCapacityLocked()
		a.mu.Unlock()
	}()
	capacity, room := a.capacity()
	if err := claimCtx.Err(); err != nil {
		return capacity, kernel.PullLeaseResult{}, nil, err
	}
	if capacity.memoryStalled {
		return capacity, kernel.PullLeaseResult{}, nil, nil
	}
	if err := a.checkWorktrees(); err != nil {
		return capacity, kernel.PullLeaseResult{}, nil, err
	}
	// A drain waits for the answer because L0 may have granted the lease already.
	a.mu.Lock()
	wantMemory := !a.memoryReady
	a.mu.Unlock()
	req := kernel.PullLeaseRequest{NodeID: a.cfg.NodeID, Instance: instance, Target: target, Capacity: room, WantMemory: wantMemory}
	pull, err := a.pullLease(runCtx, req)
	if wantMemory && err == nil {
		a.mu.Lock()
		a.memoryReady = true
		if pull.Memory != nil {
			a.memoryEstimates = pull.Memory
			capacity, req.Capacity = a.capacityLocked()
		}
		a.mu.Unlock()
		if !pull.Leased && pull.Memory != nil {
			if err := claimCtx.Err(); err != nil {
				return capacity, kernel.PullLeaseResult{}, nil, err
			}
			req.WantMemory = false
			pull, err = a.pullLease(runCtx, req)
		}
	}
	if err != nil || !pull.Leased || pull.Run == nil {
		return capacity, pull, nil, err
	}
	return capacity, pull, a.countRun(*pull.Run), nil
}

// pullLease asks L0 for a lease. An answer it cannot read is logged once per cause and reported on
// the heartbeat until a lease could be read: an answer without a lease does not show that the next
// one is readable (SPEC §8.3).
func (a *agent) pullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	if !req.WantMemory && req.Capacity != nil && a.cfg.ReadNamedResources != nil {
		req.Capacity.NamedResources = a.cfg.ReadNamedResources()
	}
	pull, err := a.client.PullLease(ctx, req)
	if err == nil && !pull.Leased && a.verifier != nil && len(pull.ScopedWatches) != 0 {
		checkCtx, cancel := context.WithTimeout(ctx, dispatch.LeaseTTL/4)
		req.ScopedTips = a.readScopedTips(checkCtx, pull.ScopedWatches)
		cancel()
		if len(req.ScopedTips) != 0 {
			pull, err = a.client.PullLease(ctx, req)
		}
	}
	problem := ""
	if errors.Is(err, kernel.ErrUnreadable) {
		problem = "lease request: " + err.Error()
	} else if err != nil || !pull.Leased || pull.Run == nil {
		return pull, err
	}
	a.mu.Lock()
	changed := problem != a.leaseError
	a.leaseError = problem
	a.mu.Unlock()
	if changed && problem != "" {
		fmt.Fprintf(a.stderr(), "teuet node run: %s\n", problem)
	}
	return pull, err
}
