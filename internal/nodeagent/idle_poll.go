package nodeagent

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
)

// minPollBackoff and dispatch.IdlePullMax bound an idle slot's wait between PullLease
// attempts once nothing is queued: 1s to start, doubling up to a 30s ceiling (SPEC
// §4.1, §8.3). L0's own profile showed every idle node slot polling once a second
// regardless of how long the queue has been empty; backing off keeps a quiet node
// cheap without slowing a busy one.
const minPollBackoff = 1 * time.Second

// idlePoll coordinates slots of one class so that, while idle, at most one of
// them calls PullLease per round -- the others wait on that call's result instead of
// each hitting the network on their own timer (SPEC §4.1, §8.3: ten idle slots must
// not mean ten pulls a second). Slots of this class share an exponentially
// growing interval after a round finds nothing queued; a lease granted on the node or
// a run ending resets it, and every slot already sleeping, back to the minimum
// immediately, since the queue just changed.
type idlePoll struct {
	mu       sync.Mutex
	backoff  time.Duration
	inFlight *pollRound
	wake     chan struct{}
}

// pollRound is one coalesced PullLease attempt: every slot that arrives while it is
// running waits on done and reads leased/err instead of calling fn itself.
type pollRound struct {
	done   chan struct{}
	leased bool
	err    error
}

func newIdlePoll() *idlePoll {
	return &idlePoll{backoff: minPollBackoff, wake: make(chan struct{})}
}

// poll runs fn -- the slot's own PullLease attempt -- for at most one slot per round.
// A slot that arrives while another's round is already in flight waits for that
// result instead of calling fn itself; it never sees the lease that call's own caller
// claimed; it only learns whether the round found one, to decide its own next wait.
func (p *idlePoll) poll(ctx context.Context, fn func(context.Context) (bool, error)) (bool, error) {
	p.mu.Lock()
	if round := p.inFlight; round != nil {
		p.mu.Unlock()
		select {
		case <-round.done:
			return round.leased, round.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	round := &pollRound{done: make(chan struct{})}
	p.inFlight = round
	p.mu.Unlock()

	leased, err := fn(ctx)

	p.mu.Lock()
	p.inFlight = nil
	p.mu.Unlock()
	round.leased, round.err = leased, err
	close(round.done)
	return leased, err
}

// reset returns every slot's wait to the minimum interval and wakes any slot already
// sleeping in waitChan's channel, so it retries now instead of waiting out a longer
// backoff: the queue has very likely changed (a lease was just granted on the node, a
// fresh SSE/heartbeat hint arrived, or a run just ended) (SPEC §4.1, §8.3).
func (p *idlePoll) reset() {
	p.mu.Lock()
	p.backoff = minPollBackoff
	close(p.wake)
	p.wake = make(chan struct{})
	p.mu.Unlock()
}

// waitChan returns the channel reset closes to wake every slot currently sleeping
// between polls. Call it fresh before each sleep: reset swaps in a new channel each
// time, so a stale reference would never see a later reset.
func (p *idlePoll) waitChan() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.wake
}

// next reports how long an idle slot should wait before its next poll attempt. A
// round that found a lease resets the shared backoff to the minimum (some lease
// granted on the node means the queue may still have more); one that found nothing
// advances it, capped, with jitter so many idle slots or nodes waking at once do not
// then all poll in lockstep.
func (p *idlePoll) next(leased bool) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if leased {
		p.backoff = minPollBackoff
		return p.backoff
	}
	wait := min(jitter(p.backoff), dispatch.IdlePullMax)
	p.backoff = min(p.backoff*2, dispatch.IdlePullMax)
	return wait
}

// jitter spreads d by up to +/-20% so idle slots and nodes that happened to start
// backing off at the same instant do not keep polling in lockstep.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	band := int64(d) / 5
	if band <= 0 {
		return d
	}
	delta := rand.Int64N(2*band+1) - band
	return d + time.Duration(delta)
}
