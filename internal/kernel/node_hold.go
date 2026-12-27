package kernel

import (
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// nodeHoldRetry is how often a dossier held on its node gets a fresh verifier run when no node
// has reported a new build in the meantime.
const nodeHoldRetry = 30 * time.Minute

// sweepNodeHolds releases every node-environment hold that is due (see releaseNodeHold).
func (c command) sweepNodeHolds() error {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	for _, d := range dossiers {
		if d.State == domain.DossierDelivered && d.WaitingOn == domain.WaitNode {
			if _, err := c.releaseNodeHold(d, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// releaseNodeHold queues a fresh verifier for a delivered dossier whose latest verifier run ended
// environment-inconclusive. Unless forced (reactivation), it waits until a node has reported a new
// build since that run or nodeHoldRetry has passed. The hold itself clears when the run is queued
// and returns only if the new run is inconclusive again.
func (c command) releaseNodeHold(d domain.Dossier, force bool) (domain.Dossier, error) {
	if d.State != domain.DossierDelivered {
		return d, nil
	}
	inconclusive, err := c.inconclusiveVerifiers(d)
	if err != nil || len(inconclusive) == 0 {
		return d, err
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return d, err
	}
	var last *domain.Run
	for i, run := range runs {
		if run.Role != domain.RunVerifier || run.Kind == domain.KindShadow || run.IntentRev != d.Intent.Rev {
			continue
		}
		if run.EndedAt == nil {
			return d, nil
		}
		if last == nil || run.QueuedAt.After(last.QueuedAt) {
			last = &runs[i]
		}
	}
	if last == nil {
		return d, nil
	}
	recorded, ok := inconclusive[last.ID]
	if !ok {
		return d, nil
	}
	if !force {
		due := !c.at.Before(recorded.at.Add(nodeHoldRetry))
		if !due {
			beats, err := c.tx.NodeHeartbeats(c.ctx)
			if err != nil {
				return d, err
			}
			due = slices.ContainsFunc(beats, func(hb domain.NodeHeartbeat) bool {
				return hb.BuildChangedAt != nil && hb.BuildChangedAt.After(recorded.at)
			})
		}
		if !due {
			return d, nil
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return d, err
	}
	if _, err := c.tryEnqueue(d, domain.RunVerifier, &last.ID, domain.RunFromScheduled, pools); err != nil {
		return d, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}
