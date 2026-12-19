package kernel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/store"
)

type testLeaderLease struct {
	lost     chan struct{}
	released chan struct{}
}

func (l testLeaderLease) Lost() <-chan struct{} { return l.lost }

func (l testLeaderLease) Release(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	close(l.released)
	return nil
}

type testElector func(context.Context) (store.LeaderLease, bool, error)

func (e testElector) TryAcquire(ctx context.Context) (store.LeaderLease, bool, error) {
	return e(ctx)
}

type testSweeper struct {
	Service
	sweep func(context.Context) error
}

func (s testSweeper) Sweep(ctx context.Context) error { return s.sweep(ctx) }

func receive[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for leader loop")
		var zero T
		return zero
	}
}

func TestKernelLeaderCancelsSweepOnLossAndReacquires(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := testLeaderLease{lost: make(chan struct{}), released: make(chan struct{})}
	second := testLeaderLease{lost: make(chan struct{}), released: make(chan struct{})}
	leases := make(chan testLeaderLease, 2)
	changes := make(chan bool, 4)
	sweeps := make(chan context.Context, 2)
	errorsSeen := make(chan error, 2)
	done := make(chan error, 1)
	initialError := errors.New("temporary database connection failure")
	attempts := 0
	go func() {
		done <- RunLeaderLoop(ctx, testSweeper{sweep: func(sweepCtx context.Context) error {
			sweeps <- sweepCtx
			<-sweepCtx.Done()
			return sweepCtx.Err()
		}}, LeaderConfig{
			Elector: testElector(func(ctx context.Context) (store.LeaderLease, bool, error) {
				attempts++
				if attempts == 1 {
					return nil, false, initialError
				}
				select {
				case <-ctx.Done():
					return nil, false, ctx.Err()
				case lease := <-leases:
					return lease, true, nil
				}
			}),
			RetryInterval: time.Millisecond, SweepInterval: time.Hour,
			OnLeaderChange: func(leader bool) { changes <- leader },
			OnSweepError:   func(err error) { errorsSeen <- err },
		})
	}()
	equal(t, "transient election error", receive(t, errorsSeen), initialError)
	leases <- first
	equal(t, "first leadership term", receive(t, changes), true)
	sweep := receive(t, sweeps)
	close(first.lost)
	receive(t, sweep.Done())
	equal(t, "lost leadership", receive(t, changes), false)
	receive(t, first.released)
	leases <- second
	equal(t, "new leadership term", receive(t, changes), true)
	receive(t, sweeps)
	cancel()
	equal(t, "shutdown loses leadership", receive(t, changes), false)
	receive(t, second.released)
	check(t, receive(t, done))
}
