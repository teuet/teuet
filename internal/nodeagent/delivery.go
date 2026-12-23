package nodeagent

import (
	"context"
	"path"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) executeWorkerRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) kernel.RunReceipt {
	claims, roots := pull.PathClaims, a.repoRoots()
	for _, claim := range claims {
		if roots[claim.RepoID] == "" {
			return environmentFailure("repository %q is not configured on node %s", claim.RepoID, a.cfg.NodeID)
		}
	}
	if len(claims) <= 1 {
		return a.executeRuntimeRun(ctx, run, pull, roots)
	}
	run.SessionID = ""
	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	var tokens int64
	var cost float64
	basis := domain.BasisMeasured
	tokensKnown, costKnown := true, true
	pathsKnown, statsKnown := true, true // a list that leaves out a repository is no list of the delivery
	for _, claim := range claims {
		one := pull
		one.Brief += "\n\nFor this run, implement only the changes for repository " + string(claim.RepoID) + "."
		one.PathClaims = []domain.PathClaim{claim}
		part := a.executeRuntimeRun(ctx, run, one, roots)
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
		pathsKnown = pathsKnown && len(part.ChangedPaths) > 0
		for _, p := range part.ChangedPaths {
			receipt.ChangedPaths = append(receipt.ChangedPaths, path.Join(pull.RepoDirs[claim.RepoID], p))
		}
		statsKnown = statsKnown && len(part.FileStats) > 0
		for _, stat := range part.FileStats {
			stat.Path = path.Join(pull.RepoDirs[claim.RepoID], stat.Path)
			receipt.FileStats = append(receipt.FileStats, stat)
		}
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
	if !pathsKnown {
		receipt.ChangedPaths = nil
	}
	if !statsKnown {
		receipt.FileStats = nil
	}
	if receipt.Outcome != domain.RunSucceeded {
		receipt.RepoDeliveries, receipt.ChangedPaths, receipt.FileStats = nil, nil, nil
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
