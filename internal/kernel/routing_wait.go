package kernel

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func routingFleet(ctx context.Context, r store.Reader) ([]domain.Node, []domain.PoolSnapshot, error) {
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	pools, err := r.Pools(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	retired, err := retiredNodes(ctx, r)
	nodes = slices.DeleteFunc(nodes, func(n domain.Node) bool { return retired[n.ID] != nil })
	return nodes, activeNodePools(pools, retired), err
}

func dossierRouting(ctx context.Context, r store.Reader, d domain.Dossier, now time.Time) (map[domain.RunRole]string, []string, error) {
	if !dispatch.WorkerStateReady(d) && d.State != domain.DossierDelivered {
		return nil, nil, nil
	}
	nodes, pools, err := routingFleet(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	blocks, err := dispatch.RoutingBlocks(ctx, r, d, nodes, pools, now)
	var warnings []string
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunVerifier} {
		if reason := blocks[role]; reason != "" {
			warnings = append(warnings, reason)
		}
	}
	return blocks, warnings, err
}

func canShowRoutingWait(d domain.Dossier, wait domain.DossierWait) bool {
	return (dispatch.WorkerStateReady(d) || d.State == domain.DossierDelivered) &&
		(wait.Detail == nil || wait.Detail.HeldPredicate == "" &&
			!strings.HasPrefix(wait.Detail.Token, dispatch.RepoWaitPrefix) &&
			!strings.HasPrefix(wait.Detail.Token, WindowsWaitPrefix)) &&
		(wait.WaitingOn == "" || wait.WaitingOn == domain.WaitNone || wait.WaitingOn == domain.WaitNode)
}

// routingWait overlays a current structural block even when dispatch could not
// create a run for it. Other holds continue to take precedence.
func routingWait(ctx context.Context, r store.Reader, d domain.Dossier, runs []domain.Run, blocks map[domain.RunRole]string, wait domain.DossierWait) (domain.DossierWait, error) {
	if !canShowRoutingWait(d, wait) || len(blocks) == 0 {
		return wait, nil
	}
	ruleBlock := func(role domain.RunRole) string {
		if reason := blocks[role]; dispatch.RoutingRuleBlock(reason) {
			return reason
		}
		return ""
	}
	leased := func(role domain.RunRole) bool {
		return slices.ContainsFunc(runs, func(run domain.Run) bool {
			return ptrID(run.DossierID) == d.ID && run.Role == role && run.IntentRev == d.Intent.Rev &&
				run.EndedAt == nil && run.LeaseEpoch > 0 && run.Kind == domain.KindItem
		})
	}
	if leased(domain.RunWorker) {
		return wait, nil
	}
	var reason string
	if d.State == domain.DossierOpen || wait.WaitingOn == domain.WaitNode {
		reason = ruleBlock(domain.RunWorker)
	}
	reviewBlock := ruleBlock(domain.RunReviewer)
	if d.State == domain.DossierDelivered {
		if wait.Detail != nil && wait.Detail.Token == domain.ReviewWaitingForChecks {
			reviewBlock = ""
		}
		checkBlock := ruleBlock(domain.RunVerifier)
		if reviewBlock == "" && checkBlock == "" {
			return wait, nil
		}
		reason = ""
		progress, err := dispatch.DeliveryProgress(ctx, r, d)
		if err != nil {
			return wait, err
		}
		if reviewBlock != "" && progress.ReviewOwed() && !leased(domain.RunReviewer) {
			trial, err := dispatch.OnTrial(ctx, r, d)
			if err != nil {
				return wait, err
			}
			if trial == nil {
				checkWait, _, err := dispatch.ReviewCheckWait(ctx, r, d)
				if err != nil {
					return wait, err
				}
				if !checkWait {
					reason = reviewBlock
				} else if wait.Detail == nil || wait.Detail.Token == domain.AcceptanceReview {
					wait.Detail = &domain.WaitDetail{Token: domain.ReviewWaitingForChecks}
				}
			}
		}
		if reason == "" && checkBlock != "" && progress.ChecksOwed && !leased(domain.RunVerifier) {
			reason = checkBlock
		}
	} else if leased(domain.RunReviewer) {
		// A design review can run before delivery.
		return wait, nil
	} else if reviewBlock != "" && (d.Intent.DesignFirst || slices.ContainsFunc(runs, func(run domain.Run) bool { return ptrID(run.DossierID) == d.ID })) {
		design, err := dispatch.DesignState(ctx, r, d)
		if err != nil {
			return wait, err
		}
		if design.AwaitingReview() {
			reason = reviewBlock
		}
	}
	if reason != "" {
		wait.WaitingOn, wait.Detail, wait.DetailUnavailable = domain.WaitNode, &domain.WaitDetail{Token: reason}, ""
	}
	return wait, nil
}

func overlayRoutingWaits(ctx context.Context, r store.Reader, dossiers []domain.Dossier, waits []domain.DossierWait, runs []domain.Run, now time.Time) ([]domain.DossierWait, error) {
	byID := make(map[domain.ID]int, len(waits))
	for i, wait := range waits {
		byID[wait.DossierID] = i
	}
	var nodes []domain.Node
	var pools []domain.PoolSnapshot
	loaded := false
	for _, d := range dossiers {
		i, exists := byID[d.ID]
		wait := domain.DossierWait{DossierID: d.ID, State: d.State, Since: d.LastEventAt, Evidence: domain.EmptyEvidence()}
		if exists {
			wait = waits[i]
		}
		if !canShowRoutingWait(d, wait) {
			continue
		}
		if !loaded {
			var err error
			nodes, pools, err = routingFleet(ctx, r)
			if err != nil {
				return nil, err
			}
			loaded = true
		}
		blocks, err := dispatch.RoutingBlocks(ctx, r, d, nodes, pools, now)
		if err != nil {
			return nil, err
		}
		wait, err = routingWait(ctx, r, d, runs, blocks, wait)
		if err != nil {
			return nil, err
		}
		if exists {
			waits[i] = wait
		} else if wait.Detail != nil {
			waits = append(waits, wait)
		}
	}
	return waits, nil
}
