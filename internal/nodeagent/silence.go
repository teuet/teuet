package nodeagent

import (
	"context"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// watchRunSilence samples before the silence deadline so heartbeats can report CPU
// activity even while the stream is quiet. Only Progress arms local cancellation.
func (a *agent) watchRunSilence(ctx context.Context, run domain.Run, rt plugin.Runtime, limit time.Duration, end func()) (func(plugin.Event), func()) {
	if run.Role != domain.RunWorker {
		return func(plugin.Event) {}, func() {}
	}
	var previous processCPU
	if pgid, ok := rt.Pgid(); ok {
		previous = readProcessCPU(pgid)
	}

	sampleCPU := previous.processes != nil
	var mu sync.Mutex
	var timer *time.Timer
	var lastActive time.Time // zero until Progress
	interval := min(defaultHeartbeatInterval, limit)
	var check func()
	check = func() {
		if ctx.Err() != nil {
			return
		}
		var current processCPU
		if sampleCPU {
			if pgid, ok := rt.Pgid(); ok {
				current = readProcessCPU(pgid)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if timer == nil || ctx.Err() != nil {
			return
		}
		now := time.Now()
		if current.workedSince(previous) {
			a.touchLastEvent(run.ID, run.LeaseEpoch, a.now())
			if !lastActive.IsZero() {
				lastActive = now
			}
		}
		previous = current

		next := interval
		if !lastActive.IsZero() {
			remaining := lastActive.Add(limit).Sub(now)
			if remaining <= 0 {
				end()
				return
			}
			next = remaining
			if sampleCPU {
				next = min(next, interval)
			}
		}
		timer.Reset(next)
	}

	if sampleCPU {
		mu.Lock()
		timer = time.AfterFunc(interval, check)
		mu.Unlock()
	}
	return func(ev plugin.Event) {
			mu.Lock()
			defer mu.Unlock()
			if ctx.Err() == nil && (ev.Progress != "" || !lastActive.IsZero()) {
				lastActive = time.Now()
				if timer == nil {
					timer = time.AfterFunc(limit, check)
				}
			}
		}, func() {
			mu.Lock()
			defer mu.Unlock()
			if timer != nil {
				timer.Stop()
				timer = nil
			}
		}
}

// CPU times in Linux proc stat are in 10 ms ticks. Ignore a few ticks of idle overhead.
const workCPUTicks = 5

type processIdentity struct {
	pid       int
	startTime uint64
}

type processCPU struct {
	processes map[processIdentity]int64 // each process's own ticks
	total     int64                     // own ticks plus ticks of children it waited for
}

func (current processCPU) workedSince(previous processCPU) bool {
	if current.processes == nil || previous.processes == nil {
		return false
	}
	// A reaped child's ticks can appear in its parent's waited time. Use the
	// net growth to include short-lived children, or the sum of individual
	// advances when a disappearing child would mask work in surviving processes.
	if current.total-previous.total >= workCPUTicks {
		return true
	}
	var advanced int64
	for process, ticks := range current.processes {
		advanced += max(0, ticks-previous.processes[process])
	}
	return advanced >= workCPUTicks
}
