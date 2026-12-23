package nodeagent

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/kernel"
)

func durationWithinJitter(t *testing.T, got, base time.Duration) {
	t.Helper()
	lo, hi := base-base/5, base+base/5
	if hi > dispatch.IdlePullMax {
		hi = dispatch.IdlePullMax
	}
	if got < lo || got > hi {
		t.Fatalf("got %v, want within [%v, %v] (base %v +/-20%%, capped at %v)", got, lo, hi, base, dispatch.IdlePullMax)
	}
}

// TestIdleSlotsBackOffAndCoalescePolls is the dossier's required test for both idle
// backoff and poll coalescing (SPEC §4.1, §8.3).
//
// At the idlePoll unit level: a round that finds nothing queued doubles the shared
// backoff on every subsequent round, capped at 30s, and every returned wait stays
// within its step's jitter band.
//
// At the agent level: Concurrency idle slots that all go to poll at once -- the
// node's defaultPollInterval scenario, ten idle slots each polling once a second --
// must coalesce into a single PullLease call, not one per slot.
func TestIdleSlotsBackOffAndCoalescePolls(t *testing.T) {
	t.Run("backoff doubles and caps with jitter", func(t *testing.T) {
		p := newIdlePoll()
		want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
		for _, base := range want {
			durationWithinJitter(t, p.next(false), base)
		}
	})

	t.Run("one poll in flight per round", func(t *testing.T) {
		p := newIdlePoll()
		const slots = 10
		var calls atomic.Int32
		fn := func(ctx context.Context) (bool, error) {
			calls.Add(1)
			time.Sleep(20 * time.Millisecond) // long enough for every slot to arrive concurrently
			return false, nil
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		leasedResults := make([]bool, slots)
		for i := range slots {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				leased, err := p.poll(context.Background(), fn)
				if err != nil {
					t.Errorf("poll: %v", err)
				}
				leasedResults[i] = leased
			}(i)
		}
		close(start)
		wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("PullLease-equivalent invoked %d times for %d concurrently-idle slots, want 1 (coalesced)", got, slots)
		}
		for i, leased := range leasedResults {
			if leased {
				t.Fatalf("slot %d reported leased=true though the round found nothing", i)
			}
		}
	})

	t.Run("agent's idle slots coalesce their PullLease calls", func(t *testing.T) {
		// A delay on PullLease, long enough that ten slots starting at once are all
		// still waiting on the first call when it returns, stands in for real network
		// latency: without it, ten fake calls would simply run back-to-back in an
		// instant and never actually overlap, proving nothing about coalescing.
		client := &delayedPullClient{countingPullClient: &countingPullClient{fakeKernelClient: &fakeKernelClient{}}, delay: 30 * time.Millisecond}
		ag := New(Config{
			NodeID: "node-1", Concurrency: 10, HeartbeatInterval: time.Hour,
		}, client, nil, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)

		claimCtx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(claimCtx, claimCtx) }()

		// Give every slot a chance to reach the idle poll at once, well inside the 1s
		// minimum backoff so a second, legitimate round cannot yet have started.
		time.Sleep(100 * time.Millisecond)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run = %v", err)
		}
		if got := client.pulls.Load(); got != 2 {
			t.Fatalf("PullLease called %d times across 10 ordinary and verifier idle slots in one round, want 2 (one per slot class)", got)
		}
	})
}

// delayedPullClient adds a fixed delay before PullLease delegates, long enough that
// concurrently-idle slots are still waiting on the in-flight call when it returns --
// standing in for real network latency, since an instant fake call would never give
// concurrent callers a window to actually overlap.
type delayedPullClient struct {
	*countingPullClient
	delay time.Duration
}

func (c *delayedPullClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	time.Sleep(c.delay)
	return c.countingPullClient.PullLease(ctx, req)
}

// TestLeaseResetsSlotBackoff is the dossier's required test for the reset trigger
// (SPEC §4.1, §8.3): a lease granted on the node (or, equivalently, a run ending)
// must return every slot's wait to the minimum, and wake any slot already sleeping
// in a longer backoff rather than leaving it to sleep that out.
func TestLeaseResetsSlotBackoff(t *testing.T) {
	p := newIdlePoll()
	// Advance well past the minimum, as several consecutive empty rounds would.
	for range 5 {
		p.next(false)
	}
	if p.backoff <= minPollBackoff {
		t.Fatalf("backoff = %v after 5 empty rounds, want > %v", p.backoff, minPollBackoff)
	}

	wake := p.waitChan()
	woke := make(chan struct{})
	go func() {
		<-wake
		close(woke)
	}()

	p.reset()

	select {
	case <-woke:
	case <-time.After(time.Second):
		t.Fatal("reset did not wake a slot already sleeping on waitChan")
	}
	durationWithinJitter(t, p.next(false), minPollBackoff)

	// A lease granted on the node has the same effect via next(true) directly.
	for range 5 {
		p.next(false)
	}
	p.next(true)
	durationWithinJitter(t, p.next(false), minPollBackoff)
}

type blockingPollClient struct {
	*fakeKernelClient
	requests chan kernel.PullLeaseRequest
}

func (c *blockingPollClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	c.requests <- req
	<-ctx.Done()
	return kernel.PullLeaseResult{}, ctx.Err()
}

// An empty merge queue says nothing about queued verifier work. Conversely,
// a dedicated merge slot must be able to pull while a worker is polling.
func TestMergeAndWorkerPollIndependently(t *testing.T) {
	for _, mergeFirst := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &blockingPollClient{&fakeKernelClient{}, make(chan kernel.PullLeaseRequest, 2)}
			a := New(Config{NodeID: "node-1", NodeConfig: NodeConfig{Concurrency: 1}, MergeConcurrency: 1}, client, nil, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
			var runs sync.WaitGroup
			first, second := a.pollWorkerLeases, a.pollMergeLeases
			if mergeFirst {
				first, second = second, first
			}
			go first(ctx, ctx, &runs)
			start := <-client.requests
			go second(ctx, ctx, &runs)
			synctest.Wait()
			select {
			case other := <-client.requests:
				if (len(start.OnlyRoles) > 0) != mergeFirst || (len(other.OnlyRoles) > 0) == mergeFirst {
					t.Fatalf("unexpected role filters: %v then %v", start.OnlyRoles, other.OnlyRoles)
				}
			default:
				t.Fatalf("poll with role filter %v suppressed a different lease request", start.OnlyRoles)
			}
		})
	}
}
