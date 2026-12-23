package dispatch

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ReachedLimits returns, by scope, the limits that let no further worker run begin (SPEC §7.3).
func ReachedLimits(ctx context.Context, r store.Reader, runs []domain.Run) (map[domain.ID]domain.RunLimit, error) {
	limits, err := r.RunLimits(ctx)
	if err != nil || len(limits) == 0 {
		return nil, err
	}
	busy := make(map[domain.ID]int)
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.LeaseEpoch == 0 || run.EndedAt != nil || run.DossierID == nil {
			continue
		}
		d, err := r.Dossier(ctx, *run.DossierID)
		if err != nil {
			return nil, err
		}
		busy[d.KRID]++
		busy[domain.ID(run.Runtime)]++
	}
	reached := make(map[domain.ID]domain.RunLimit)
	for _, limit := range limits {
		if busy[limit.Scope] >= limit.Max {
			reached[limit.Scope] = limit
		}
	}
	return reached, nil
}

// limitArms keeps the arms of a worker run that no reached limit closes, and names one that does.
func limitArms(reached map[domain.ID]domain.RunLimit, kr domain.ID, arms []armCandidate) (open []armCandidate, hold *domain.RunLimit) {
	if limit, ok := reached[kr]; ok {
		return nil, &limit
	}
	for _, arm := range arms {
		if limit, ok := reached[domain.ID(arm.pool.Runtime)]; ok {
			hold = &limit
		} else {
			open = append(open, arm)
		}
	}
	return open, hold
}

// LimitHold returns the reached limit that alone keeps a queued worker run of d waiting, or nil.
// The wait views and the stall detector read it, so they name what Pull applies.
func LimitHold(ctx context.Context, r store.Reader, reached map[domain.ID]domain.RunLimit, d domain.Dossier, run domain.Run, nodes []domain.Node, pools []domain.PoolSnapshot, now time.Time) (*domain.RunLimit, error) {
	if len(reached) == 0 || run.Role != domain.RunWorker || !isQueued(run) {
		return nil, nil
	}
	raised, err := tierFlag(ctx, r, &d, run, nil)
	if err != nil {
		return nil, err
	}
	exclude, err := runExclusions(ctx, r, run, pools)
	if err != nil {
		return nil, err
	}
	open, hold := limitArms(reached, d.KRID, filterArms(nodes, pools, &d, run.Role, raised, "", nil, now, exclude, nil).survivors)
	if len(open) > 0 {
		return nil, nil
	}
	return hold, nil
}
