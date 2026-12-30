package nodeagent

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) executeMergeRun(ctx context.Context, run domain.Run, brief, mark string) kernel.RunReceipt {
	if a.mergeRunner == nil {
		return environmentFailure("merge runner is not configured")
	}
	var payload struct {
		merge.Delivery
		Repositories []merge.Delivery
	}
	if err := json.Unmarshal([]byte(brief), &payload); err != nil {
		return environmentFailure("decode merge delivery: %v", err)
	}
	repositories := payload.Repositories
	if len(repositories) == 0 {
		repositories = []merge.Delivery{payload.Delivery}
	}
	roots := a.repoRoots()
	for _, delivery := range repositories {
		// An external place has no branch and no checkout, only an entry.
		if root, served := roots[delivery.RepoID]; delivery.RepoID != "" && (!served || root == "" && delivery.TargetRef != "") {
			return environmentFailure("repository %q is not configured on node %s", delivery.RepoID, a.cfg.NodeID)
		}
	}
	for _, delivery := range repositories {
		if receipt := a.executeMergeDelivery(ctx, run, delivery, roots[delivery.RepoID], mark); len(repositories) == 1 || receipt.Outcome != domain.RunSucceeded {
			return receipt
		}
	}
	return kernel.RunReceipt{Outcome: domain.RunSucceeded}
}

func (a *agent) executeMergeDelivery(ctx context.Context, run domain.Run, payload merge.Delivery, repoRoot, mark string) kernel.RunReceipt {
	if payload.Candidate.DossierID == "" {
		return environmentFailure("merge brief is empty")
	}
	if payload.DeliverySHA256 != "" {
		if payload.PublishTo != "" && payload.TargetRef == "" {
			return a.publishExternal(ctx, run, payload, "")
		}
		oid, err := a.readCommit(ctx, payload.DeliverySHA256)
		if err != nil {
			return environmentFailure("read merge commit artifact: %v", err)
		}
		payload.Candidate.CommitOID = oid
	}
	if payload.RepoID == "" {
		repoRoot = run.WorktreePath
	}
	if repoRoot == "" {
		return environmentFailure("repository %q is not configured on node %s", payload.RepoID, a.cfg.NodeID)
	}

	if payload.PublishTo != "" {
		if url, branch, ok := domain.ParseSharedGit(payload.PublishTo); ok {
			ctx = merge.WithSharedTarget(ctx, merge.SharedTarget{URL: url, Branch: branch})
		} else {
			return a.publishExternal(ctx, run, payload, repoRoot)
		}
	}

	res, execErr := a.mergeRunner.Execute(ctx, repoRoot, run.ID, run.LeaseEpoch, payload.RepoID, payload.Candidate)

	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	switch {
	case res.State == domain.SideEffectOutcomeUnknown:
		receipt.Outcome = domain.RunOutcomeUnknown
		if execErr != nil {
			receipt.ErrorMessage = execErr.Error()
		}
	case errors.Is(execErr, merge.ErrEnvironment):
		// A Git invocation needed to build the merge failed for a reason other than a
		// content conflict (e.g. a missing feature on an older Git). That is a node/host
		// problem, not a rejected candidate, so classify it like any other environment
		// failure rather than charging it as a merge rejection.
		receipt.Outcome = domain.RunFailed
		receipt.ErrorClass = string(plugin.ErrorEnvironment)
		receipt.ErrorMessage = execErr.Error()
	case execErr != nil:
		receipt.Outcome = domain.RunFailed
		receipt.ErrorClass = string(plugin.ErrorFailure)
		receipt.ErrorMessage = execErr.Error()
	case res.State != domain.SideEffectCommitted:
		receipt.Outcome = domain.RunFailed
		receipt.ErrorClass = string(plugin.ErrorFailure)
		receipt.ErrorMessage = res.RejectionReason
		if receipt.ErrorMessage == "" {
			receipt.ErrorMessage = "merge rejected"
		}
	}
	return receipt
}
