package nodeagent

import (
	"context"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// Progress arms the worker's deadline. Adapters report open commands as Progress,
// so an idle runtime's background work cannot extend the deadline.
func watchRunSilence(ctx context.Context, run domain.Run, limit time.Duration, end func()) (func(plugin.Event), func()) {
	if run.Role != domain.RunWorker {
		return func(plugin.Event) {}, func() {}
	}
	var mu sync.Mutex
	var timer *time.Timer
	var deadline time.Time
	check := func() {
		mu.Lock()
		defer mu.Unlock()
		if timer == nil || ctx.Err() != nil {
			return
		}
		if remaining := time.Until(deadline); remaining > 0 {
			timer.Reset(remaining)
			return
		}
		end()
	}
	return func(ev plugin.Event) {
			mu.Lock()
			defer mu.Unlock()
			if ctx.Err() != nil || timer == nil && ev.Progress == "" {
				return
			}
			deadline = time.Now().Add(limit)
			if timer == nil {
				timer = time.AfterFunc(limit, check)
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
