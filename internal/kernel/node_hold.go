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
		if missingBase, err := c.failOnBaseMissingMergeBase(d, last.ID); err != nil {
			return d, err
		} else if missingBase {
			// This hold can only be the no-base-recorded case verifyFailOnBase's post-merge
			// path now answers from the delivery leg alone (SPEC §3.4, K7): a hold already on
			// file for it predates that fix and must not wait out the usual backoff or heartbeat.
			force = true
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

// failOnBaseMissingMergeBase reports whether runID is a post-merge verifier run that could only
// turn Inconclusive because d carries a required fail_on_base probe check with no merge base
// recorded (dispatch.MergeBaseOID returns empty). verifyFailOnBaseDeliveryOnly runs only the
// delivery leg for exactly that case (SPEC §3.4, K7) and that leg alone decides the result, so
// such a run can no longer turn Inconclusive from a missing base; any Inconclusive already on
// file for it predates that fix, says nothing about the node, and must never count toward, or
// extend, a node-environment hold.
//
// A dossier with no repository target has nothing to merge: renderLeaseBrief never resolves a
// base for it (verifier.CommitSHA256 is only ever set for a single repo target) and every run of
// it is scored from the delivery leg alone by design, so it always qualifies.
//
// A single-repo dossier's pre-merge run never qualifies: renderLeaseBrief always supplies a base
// there (falling back to the protected ref), so a pre-merge Inconclusive on a fail_on_base check
// is a real environment signal from the probe itself and must still go through the bounded
// backoff and node hold like any other inconclusive probe. Only a run that actually checked the
// published commit (dispatch.PublishedVerifierRuns) can be the post-merge, no-base-recorded case.
func (c command) failOnBaseMissingMergeBase(d domain.Dossier, runID domain.ID) (bool, error) {
	if c.s.cfg.Dispatch == nil {
		return false, nil
	}
	hasFailOnBase := slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
		return check.Required && check.Kind == domain.CheckProbe && check.FailOnBase
	})
	if !hasFailOnBase {
		return false, nil
	}
	if len(d.RepoTargets) > 0 {
		published, err := dispatch.PublishedVerifierRuns(c.ctx, c.tx, d)
		if err != nil || !published[runID] {
			return false, err
		}
	}
	base, err := dispatch.MergeBaseOID(c.ctx, c.tx, d.ID)
	return err == nil && base == "", err
}
