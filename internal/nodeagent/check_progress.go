package nodeagent

import (
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) observeCheck(ctx context.Context, run domain.Run, id domain.ID) (context.Context, func()) {
	check := &domain.CheckProgress{ID: id, Since: a.now()}
	a.mu.Lock()
	if a.activeLeases[run.ID] != run.LeaseEpoch || run.LeaseEpoch == 0 {
		a.mu.Unlock()
		return ctx, func() {}
	}
	if a.checks == nil {
		a.checks = make(map[domain.ID][]*domain.CheckProgress)
	}
	a.checks[run.ID] = append(a.checks[run.ID], check)
	a.mu.Unlock()

	return plugin.WithCheckOutput(ctx, func(line string) {
			a.mu.Lock()
			check.LastLine = line
			a.mu.Unlock()
		}), func() {
			a.mu.Lock()
			a.checks[run.ID] = slices.DeleteFunc(a.checks[run.ID], func(active *domain.CheckProgress) bool { return active == check })
			a.mu.Unlock()
		}
}

func (a *agent) verifyCheck(ctx context.Context, run domain.Run, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	for CheckRunCapacity(RunCapacityInput{Machine: a.readMachine()}).memoryStalled {
		select {
		case <-ctx.Done():
			return plugin.VerifyResult{}, ctx.Err()
		case <-time.After(memorySampleInterval):
		}
	}
	ctx, done := a.observeCheck(ctx, run, req.Check.ID)
	defer done()
	return a.verifier.Verify(ctx, req)
}
