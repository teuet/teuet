package nodeagent

import (
	"context"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) executeWorkerRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) kernel.RunReceipt {
	claims := pull.PathClaims
	if len(claims) <= 1 {
		return a.executeRuntimeRun(ctx, run, pull, 0)
	}
	for _, claim := range claims {
		if a.cfg.RepoRoots[claim.RepoID] == "" {
			return environmentFailure("repository %q is not configured on node %s", claim.RepoID, a.cfg.NodeID)
		}
	}
	run.SessionID = ""
	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	var tokens int64
	var cost float64
	basis := domain.BasisMeasured
	tokensKnown, costKnown := true, true
	for _, claim := range claims {
		// The run cap is one budget for the whole lease. Another repository
		// does not start once the cap is already spent.
		if run.CostCapUSD != nil && costKnown && cost+costCapEpsilon >= *run.CostCapUSD {
			failCostCap(&receipt, cost, *run.CostCapUSD)
			break
		}
		one := pull
		one.Brief += "\n\nFor this run, implement only the changes for repository " + string(claim.RepoID) + "."
		one.PathClaims = []domain.PathClaim{claim}
		part := a.executeRuntimeRun(ctx, run, one, cost)
		if part.Tokens == nil {
			tokensKnown = false
		} else {
			tokens += *part.Tokens
		}
		if part.Cost == nil || part.CostBasis == nil {
			costKnown = false
		} else {
			cost += *part.Cost
			if *part.CostBasis == domain.BasisEstimated {
				basis = domain.BasisEstimated
			}
		}
		if part.Outcome != domain.RunSucceeded {
			receipt.Outcome, receipt.ErrorClass = part.Outcome, part.ErrorClass
			receipt.ErrorMessage, receipt.RetryAt = part.ErrorMessage, part.RetryAt
			break
		}
		if part.DeliverySHA256 == nil {
			receipt = environmentFailure("worker did not pin a commit for repository %s", claim.RepoID)
			break
		}
		receipt.RepoDeliveries = append(receipt.RepoDeliveries, domain.RepositoryDelivery{
			RepoID: claim.RepoID, CommitSHA256: *part.DeliverySHA256,
		})
		receipt.Artifacts = append(receipt.Artifacts, part.Artifacts...)
		receipt.FileStats = append(receipt.FileStats, part.FileStats...)
		if part.PatchWithheld != "" && receipt.PatchWithheld == "" {
			receipt.PatchWithheld = part.PatchWithheld
		}
	}
	if tokensKnown {
		receipt.Tokens = &tokens
	}
	if costKnown {
		receipt.Cost, receipt.CostBasis = &cost, &basis
	}
	if receipt.Outcome != domain.RunSucceeded {
		receipt.RepoDeliveries = nil
		return receipt
	}
	artifact, err := plugin.PutDelivery(a.cfg.CASRoot, receipt.RepoDeliveries)
	if err != nil {
		failReceipt(&receipt, plugin.ErrorEnvironment, "store delivery manifest: %v", err)
		receipt.RepoDeliveries = nil
		return receipt
	}
	receipt.Artifacts = append(receipt.Artifacts, artifact)
	receipt.DeliverySHA256 = &artifact.SHA256
	return receipt
}
