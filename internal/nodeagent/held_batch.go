package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) executeHeldMergeBatch(ctx context.Context, run domain.Run, input mergeBatchInput, root, mark string) kernel.RunReceipt {
	batch := input.Batch
	if run.DossierID == nil || batch.Candidates[0].LeaseRunID != run.ID || a.verifier == nil || root == "" {
		return environmentFailure("held merge batch lacks a lease, repository or verifier")
	}
	defer a.countRun(domain.Run{ID: run.ID, Role: domain.RunVerifier})()
	a.markRunMemory(run.ID, mark)
	env := a.cpuEnv()
	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	for _, candidate := range batch.Candidates[1:] {
		peer := domain.Run{ID: candidate.LeaseRunID, LeaseEpoch: run.LeaseEpoch, Runtime: run.Runtime}
		defer a.trackLease(peer)()
		defer func() {
			peerReceipt := receipt
			peerReceipt.RunID, peerReceipt.LeaseEpoch = peer.ID, peer.LeaseEpoch
			setZeroCost(&peerReceipt)
			finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := a.recordReceipt(finish, peerReceipt); err != nil {
				fmt.Fprintf(a.stderr(), "complete held merge run %s: %v\n", peer.ID, err)
			}
		}()
	}
	for i := range batch.Candidates {
		candidate := &batch.Candidates[i]
		oid, err := a.readCommit(ctx, candidate.DeliverySHA256)
		if err != nil {
			receipt = environmentFailure("read held merge delivery: %v", err)
			return receipt
		}
		candidate.CommitOID = oid
	}
	if url, branch, ok := domain.ParseSharedGit(input.PublishTo); ok {
		ctx = merge.WithSharedTarget(ctx, merge.SharedTarget{URL: url, Branch: branch})
	}
	evidence := map[domain.Hash]domain.Artifact{}
	err := merge.CheckBatch(ctx, NewLocalGit(a.client), root, batch,
		func(ctx context.Context, ref, base string, candidates []merge.Candidate) (string, []merge.BatchCheck, error) {
			return a.verifyHeldMergeBatch(ctx, run, root, ref, base, candidates, batch.Candidates, evidence, env)
		}, func(result merge.BatchResult) error {
			err := a.publishHeldMergeBatch(ctx, run, input, root, result, evidence)
			receipt.BatchChecked = err == nil && !result.Unavailable
			return err
		})
	if err != nil && !errors.Is(err, merge.ErrStaleBase) {
		receipt = environmentFailure("held merge batch: %v", err)
	}
	return receipt
}

func (a *agent) verifyHeldMergeBatch(ctx context.Context, run domain.Run, root, ref, base string,
	members, leases []merge.Candidate, evidence map[domain.Hash]domain.Artifact, env map[string]string,
) (string, []merge.BatchCheck, error) {
	oid, err := resolveLocalRef(ctx, root, ref)
	if err != nil {
		return "", nil, err
	}
	tree, err := resolveLocalRef(ctx, root, ref+"^{tree}")
	if err != nil {
		return "", nil, err
	}
	worktree, cleanup, err := scratchWorktree(ctx, root, oid)
	if err != nil {
		return "", nil, err
	}
	defer cleanup()
	var checks []domain.Check
	for _, member := range members {
		for _, check := range member.Checks {
			if !slices.Contains(checks, check) {
				checks = append(checks, check)
			}
		}
	}
	slices.SortStableFunc(checks, func(a, b domain.Check) int {
		if a.Kind == b.Kind {
			return 0
		}
		if a.Kind == domain.CheckMutation {
			return 1
		}
		if b.Kind == domain.CheckMutation {
			return -1
		}
		return 0
	})
	scoped, err := ScopedVerifyCheck(ctx, worktree, base)
	if err != nil {
		return "", nil, err
	}
	if scoped != nil && !slices.ContainsFunc(checks, func(c domain.Check) bool { return c.ID == domain.ScopedCheckID }) {
		checks = append([]domain.Check{*scoped}, checks...)
	}
	verified := make([]merge.BatchCheck, 0, len(checks))
	for _, check := range checks {
		if check.Kind == domain.CheckMutation && slices.ContainsFunc(verified, func(row merge.BatchCheck) bool {
			return row.Result != domain.VerificationPass
		}) {
			break
		}
		// One command can satisfy checks named differently by the member items.
		if prior := slices.IndexFunc(verified, func(row merge.BatchCheck) bool {
			return sameBatchCommand(row.Check, check)
		}); prior >= 0 {
			row := verified[prior]
			row.Check = check
			verified = append(verified, row)
			continue
		}
		command := check
		if check.ID == domain.ScopedCheckID && scoped != nil {
			command = *scoped
		}
		res, err := a.verifier.Verify(ctx, plugin.VerifyRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
			Check: command, Worktree: worktree, BaseOID: base, Commit: oid, Env: env, Fresh: true,
			OnOutput: func() {
				for _, peer := range leases {
					a.touchLastEvent(peer.LeaseRunID, run.LeaseEpoch, a.now())
				}
			},
		})
		if err != nil {
			return "", nil, err
		}
		row := merge.BatchCheck{Check: check, Result: res.Result}
		for _, artifact := range res.Evidence {
			evidence[artifact.SHA256] = artifact
			if row.Evidence == "" {
				row.Evidence = artifact.SHA256
			}
		}
		verified = append(verified, row)
	}
	return tree, verified, nil
}

func sameBatchCommand(a, b domain.Check) bool {
	return a.Kind == b.Kind && a.Spec == b.Spec && a.FailOnBase == b.FailOnBase &&
		(a.ID == domain.ScopedCheckID) == (b.ID == domain.ScopedCheckID) &&
		(a.Kind != domain.CheckMutation || a.ID == b.ID)
}

func (a *agent) publishHeldMergeBatch(ctx context.Context, run domain.Run, input mergeBatchInput, root string, result merge.BatchResult, evidence map[domain.Hash]domain.Artifact) error {
	lead := input.Candidates[0]
	fence := merge.FenceRequest(run.ID, run.LeaseEpoch, lead)
	req := kernelFenceRequest(ctx, fence)
	req.Publish = &kernel.MergeRefUpdate{RepoID: input.RepoID, Root: root, OldOID: result.BaseOID,
		NewOID: result.Commit, TreeOID: result.Tree, PublishTo: input.PublishTo, Batch: &result}
	var artifacts []domain.Artifact
	for _, attempt := range result.Attempts {
		for _, check := range attempt.Checks {
			if art, ok := evidence[check.Evidence]; ok {
				artifacts = append(artifacts, art)
				delete(evidence, check.Evidence)
			}
		}
	}
	if a.cfg.CASPresigner != nil && len(artifacts) != 0 {
		original := slices.Clone(artifacts)
		receipt := kernel.RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Artifacts: artifacts}
		if err := a.uploadReceiptArtifacts(ctx, &receipt); err != nil {
			return err
		}
		changed := make(map[domain.Hash]domain.Hash)
		for i, artifact := range receipt.Artifacts {
			changed[original[i].SHA256] = artifact.SHA256
		}
		artifacts = receipt.Artifacts
		for _, attempt := range result.Attempts {
			for i, check := range attempt.Checks {
				if replacement := changed[check.Evidence]; replacement != "" {
					attempt.Checks[i].Evidence = replacement
				}
			}
		}
	}
	req.Publish.BatchEvidence = artifacts
	var response kernel.CheckSideEffectResult
	if err := retryTransient(ctx, func() error {
		var err error
		response, err = a.client.CheckSideEffect(ctx, req)
		return err
	}); err != nil {
		return err
	}
	if !response.Allowed {
		return fmt.Errorf("authorization refused: %s", response.Reason)
	}
	if len(result.Accepted) == 0 {
		if len(result.Failed) > 0 {
			current, err := NewLocalGit(a.client).FetchRef(ctx, root, input.TargetRef)
			if err != nil {
				return err
			}
			if current != result.BaseOID {
				return merge.ErrStaleBase
			}
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ops := make([]domain.Hash, 0, len(result.Accepted))
	var landed []merge.FenceCheckRequest
	preserveDirty := true // one update moves the checkout for all members, so each must allow it
	for _, candidate := range input.Candidates {
		if slices.Contains(result.Accepted, candidate.DossierID) {
			token := merge.FenceRequest(candidate.LeaseRunID, run.LeaseEpoch, candidate)
			landed = append(landed, token)
			ops = append(ops, token.OpID)
			preserveDirty = preserveDirty && candidate.PreserveDirtyCheckout
		}
	}
	publish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if preserveDirty {
		publish = merge.WithDirtyCheckoutPreserved(publish)
	}
	var err error
	if shared, ok := merge.SharedTargetFrom(ctx); ok {
		err = merge.PushSharedBranch(publish, root, shared.URL, shared.Branch, result.BaseOID, result.Commit, input.TargetRef)
	} else {
		err = merge.UpdateProtectedBatch(publish, root, input.TargetRef, result.BaseOID, result.Commit, ops, nil, func() error { return nil })
	}
	state, reason, oid := domain.SideEffectCommitted, "held merge batch published", result.Commit
	if err != nil {
		state, reason, oid = domain.SideEffectOutcomeUnknown, "held merge batch outcome undetermined", ""
		if errors.Is(err, merge.ErrStaleBase) {
			state, reason = domain.SideEffectFenceRejected, merge.ReasonStaleBase
		}
		// The ref transaction can succeed before a checkout or remote transport fails.
		if shared, ok := merge.SharedTargetFrom(ctx); ok {
			contains, known, _, readErr := merge.SharedBranchContains(publish, root, shared.URL, shared.Branch, input.TargetRef, result.Commit)
			if readErr == nil && known && contains {
				state, reason, oid = domain.SideEffectCommitted, "held merge batch observed on target", result.Commit
			}
		} else if marker, readErr := merge.ReadOperation(publish, root, ops[0]); readErr == nil {
			if marker == result.Commit {
				state, reason, oid = domain.SideEffectCommitted, "held merge batch observed on target", result.Commit
			} else if marker == "" {
				state, reason = domain.SideEffectFenceRejected, "held merge batch did not update target"
			}
		}
	}
	if state == domain.SideEffectCommitted {
		err = nil
	}
	for _, token := range landed {
		err = errors.Join(err, NewFence(a.client).RecordOutcome(publish, token.OpID, token.RunID, token.LeaseEpoch, state, oid, reason))
	}
	return err
}
