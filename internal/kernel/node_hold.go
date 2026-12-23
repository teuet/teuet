package kernel

import (
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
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
	if d.State != domain.DossierDelivered || c.s.cfg.Dispatch == nil {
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
		if run.Role != domain.RunVerifier || run.ShadowProposalID != nil || run.IntentRev != d.Intent.Rev {
			continue
		}
		if run.EndedAt == nil {
			return d, nil
		}
		if last == nil || run.StartedAt.After(last.StartedAt) {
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
		// A post-merge fail_on_base run never holds, so a hold on file for one is released at once.
		if force, err = c.postMergeFailOnBase(d, last.ID); err != nil {
			return d, err
		}
	}
	if !force {
		due := !c.at.Before(recorded.Add(nodeHoldRetry))
		if !due {
			beats, err := c.tx.NodeHeartbeats(c.ctx)
			if err != nil {
				return d, err
			}
			due = slices.ContainsFunc(beats, func(hb domain.NodeHeartbeat) bool {
				return hb.BuildChangedAt != nil && hb.BuildChangedAt.After(recorded)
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

// postMergeFailOnBase reports whether runID checked the published commit of an item with a
// required fail_on_base probe. Such a run has no base and runs only the delivery leg (SPEC §2.1),
// so its inconclusive result never counts toward, or extends, a node-environment hold. A run
// before the merge always has a base, so an inconclusive result there takes the ordinary backoff
// and hold.
func (c command) postMergeFailOnBase(d domain.Dossier, runID domain.ID) (bool, error) {
	if c.s.cfg.Dispatch == nil {
		return false, nil
	}
	hasFailOnBase := slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
		return check.Required && check.Kind == domain.CheckProbe && check.FailOnBase
	})
	if !hasFailOnBase {
		return false, nil
	}
	published, err := dispatch.PublishedVerifierRuns(c.ctx, c.tx, d)
	return published[runID], err
}
