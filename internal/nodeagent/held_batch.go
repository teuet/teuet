package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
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
	a.markRunMemory(run.ID, mark)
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
		func(ctx context.Context, ref, base string, candidates []merge.Candidate, checkBase func() error) (string, []merge.BatchCheck, error) {
			return a.verifyHeldMergeBatch(ctx, run, root, ref, base, candidates, batch.Candidates, evidence, checkBase)
		}, heldBatchUnaffected(root), func(result merge.BatchResult) error {
			err := a.publishHeldMergeBatch(ctx, run, input, root, result, evidence)
			receipt.BatchChecked = err == nil && !result.Unavailable && result.MovedTo == ""
			return err
		})
	if err != nil && !errors.Is(err, merge.ErrStaleBase) {
		receipt = environmentFailure("held merge batch: %v", err)
	}
	return receipt
}

// An arbitrary probe or mutation can read any file or inspect the base commit.
func heldBatchUnaffected(root string) func(context.Context, string, string, string, []merge.Candidate) string {
	return func(ctx context.Context, ref, base, tip string, members []merge.Candidate) string {
		for _, member := range members {
			for _, check := range member.Checks {
				if !isScopedCheck(check) || check.FailOnBase || check.Kind != domain.CheckProbe {
					return ""
				}
			}
		}
		moved, err := changedFiles(ctx, root, base, tip)
		if err != nil {
			return ""
		}
		if documentationOnly(moved) {
			return "no changes outside documentation"
		}
		worktree, cleanup, err := scratchWorktree(ctx, root, ref)
		if err != nil {
			return ""
		}
		defer cleanup()
		delivery, err := changedFiles(ctx, root, base, ref)
		if err != nil {
			return ""
		}
		scope, err := ScopedTestPackages(ctx, worktree, delivery)
		if err != nil || len(scope) == 0 {
			return ""
		}
		overlap, err := overlappingPackages(ctx, worktree, scope, moved)
		if err != nil || len(overlap) != 0 {
			return ""
		}
		return "no shared Go packages or reverse dependencies"
	}
}

func (a *agent) verifyHeldMergeBatch(ctx context.Context, run domain.Run, root, ref, base string,
	members, leases []merge.Candidate, evidence map[domain.Hash]domain.Artifact, checkBase func() error,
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
	scoped, err := ScopedVerifyCheck(ctx, worktree, base)
	if err != nil {
		return "", nil, err
	}

	var probes, mutations [][]domain.Check
	for _, member := range members {
		for _, check := range member.Checks {
			groups := &probes
			if check.Kind == domain.CheckMutation {
				groups = &mutations
			}
			i := slices.IndexFunc(*groups, func(group []domain.Check) bool {
				return sameBatchCommand(group[0], check)
			})
			if i < 0 {
				*groups = append(*groups, []domain.Check{check})
			} else if !slices.Contains((*groups)[i], check) {
				(*groups)[i] = append((*groups)[i], check)
			}
		}
	}
	if scoped != nil && !slices.ContainsFunc(probes, func(group []domain.Check) bool { return group[0].ID == domain.ScopedCheckID }) {
		// Every check in the lease manifest is required. Mark the verifier addition separately.
		implicit := *scoped
		implicit.Required = false
		probes = append([][]domain.Check{{implicit}}, probes...)
	}

	var prepared sync.Once
	verify := func(ctx context.Context, check domain.Check) (plugin.VerifyResult, error) {
		if err := ctx.Err(); err != nil {
			return plugin.VerifyResult{}, err
		}
		var dir string
		prepared.Do(func() { dir = worktree })
		if dir == "" {
			var cleanup func() error
			var err error
			dir, cleanup, err = scratchWorktree(ctx, root, oid)
			if err != nil {
				return plugin.VerifyResult{}, err
			}
			defer cleanup()
		}
		if check.ID == domain.ScopedCheckID && scoped != nil {
			check = *scoped
		}
		if err := ctx.Err(); err != nil {
			return plugin.VerifyResult{}, err
		}
		return a.verifyCheck(ctx, run, plugin.VerifyRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
			Check: check, Worktree: dir, BaseOID: base, Commit: oid, Env: a.cpuEnv(), Fresh: true,
			OnOutput: func() {
				for _, peer := range leases {
					a.touchLastEvent(peer.LeaseRunID, run.LeaseEpoch, a.now())
				}
			},
		})
	}
	var rows []merge.BatchCheck
	for _, groups := range [][][]domain.Check{probes, mutations} {
		var err error
		var passed bool
		rows, passed, err = a.runHeldChecks(ctx, groups, verify, checkBase, rows, evidence)
		if err != nil || !passed {
			return tree, rows, err
		}
	}
	return tree, rows, nil
}

// runHeldChecks gives each command a fresh checkout. The lease reserves the
// first verifier place, and other places are shared with ordinary verifiers.
func (a *agent) runHeldChecks(ctx context.Context, groups [][]domain.Check,
	verify func(context.Context, domain.Check) (plugin.VerifyResult, error), checkBase func() error,
	rows []merge.BatchCheck, evidence map[domain.Hash]domain.Artifact,
) ([]merge.BatchCheck, bool, error) {
	if len(groups) == 0 {
		return rows, true, nil
	}
	type completion struct {
		index   int
		result  plugin.VerifyResult
		verdict domain.VerificationResult
		err     error
		release func()
	}
	commands, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan completion, len(groups))
	finished := make([]*completion, len(groups))
	var firstStop *completion
	var stop sync.Once
	baseBusy := false
	next, running := 0, 0
	var moved error
	for next < len(groups) || running > 0 {
		if commands.Err() == nil {
			moved = checkBase()
			if moved != nil {
				cancel()
			}
		}
		for next < len(groups) && commands.Err() == nil {
			var release func()
			if baseBusy {
				release = a.tryHeldCheckSlot()
				if release == nil {
					break
				}
			} else {
				baseBusy = true
			}
			index := next
			next++
			running++
			go func() {
				check := groups[index][0]
				result, err := verify(commands, check)
				verdict, _ := checkVerdict(check, result, check.Required)
				done := completion{index: index, result: result, verdict: verdict, err: err, release: release}
				// The verifier can return an observed failure even if its receipt could not be stored.
				if verdict == domain.VerificationFail && result.Execution != nil {
					err = nil
					done.err = nil
				}
				if (err != nil || verdict != domain.VerificationPass) && commands.Err() == nil {
					stop.Do(func() {
						firstStop = &done
						cancel()
					})
				}
				results <- done
			}()
		}
		if running == 0 {
			break
		}
		done := <-results
		running--
		if done.release == nil {
			baseBusy = false
		} else {
			done.release()
		}
		if done.err == nil && done.verdict == domain.VerificationPass {
			finished[done.index] = &done
		}
	}
	if firstStop != nil {
		finished[firstStop.index] = firstStop
	}
	for i, done := range finished {
		if done == nil || done.err != nil {
			continue
		}
		var hash domain.Hash
		for _, artifact := range done.result.Evidence {
			evidence[artifact.SHA256] = artifact
			if hash == "" {
				hash = artifact.SHA256
			}
		}
		for _, check := range groups[i] {
			rows = append(rows, merge.BatchCheck{Check: check, Result: done.verdict, Execution: done.result.Execution, Evidence: hash,
				BrokenOnBase: brokenPackages(done.result.BrokenOnBase, domain.MaxPackagesBrokenOnBase)})
		}
	}
	if moved != nil {
		return rows, false, moved
	}
	if firstStop != nil {
		return rows, false, firstStop.err
	}
	return rows, ctx.Err() == nil, ctx.Err()
}

func (a *agent) tryHeldCheckSlot() func() {
	if !a.checkAdmission.TryLock() {
		return nil
	}
	defer a.checkAdmission.Unlock()
	a.mu.Lock()
	_, room := a.capacityLocked()
	if room.Verifiers == 0 {
		a.mu.Unlock()
		return nil
	}
	a.activeVerifiers++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.activeVerifiers--
		a.mu.Unlock()
		a.wakePoll()
	}
}

func sameBatchCommand(a, b domain.Check) bool {
	return a.Kind == b.Kind && a.Spec == b.Spec && a.FailOnBase == b.FailOnBase &&
		(a.ID == domain.ScopedCheckID) == (b.ID == domain.ScopedCheckID) &&
		(a.Kind != domain.CheckMutation || a.ID == b.ID)
}

func (a *agent) publishHeldMergeBatch(ctx context.Context, run domain.Run, input mergeBatchInput, root string, result merge.BatchResult, evidence map[domain.Hash]domain.Artifact) error {
	base, commit, tree := result.Publication()
	lead := input.Candidates[0]
	fence := merge.FenceRequest(run.ID, run.LeaseEpoch, lead)
	req := kernelFenceRequest(ctx, fence)
	req.Publish = &kernel.MergeRefUpdate{RepoID: input.RepoID, Root: root, OldOID: base,
		NewOID: commit, TreeOID: tree, PublishTo: input.PublishTo, Batch: &result}
	var artifacts []domain.Artifact
	uploaded := map[domain.Hash]domain.Hash{}
	for i := range result.Attempts {
		attempt := &result.Attempts[i]
		for j := range attempt.Checks {
			check := &attempt.Checks[j]
			if check.Result != domain.VerificationPass &&
				(len(attempt.Members) == 0 || result.FailedAttempt(attempt.Members[len(attempt.Members)-1]) != attempt) {
				check.Evidence = ""
				continue
			}
			hash := check.Evidence
			if replacement, ok := uploaded[hash]; ok && replacement != "" {
				check.Evidence = replacement
				continue
			}
			if art, ok := evidence[hash]; ok {
				art, err := a.uploadCheckEvidence(ctx, art)
				if err != nil && check.Result == domain.VerificationPass {
					return err
				}
				check.Evidence = art.SHA256
				uploaded[hash] = art.SHA256
				if art.SHA256 != "" {
					artifacts = append(artifacts, art)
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
	if result.MovedTo != "" {
		return merge.ErrStaleBase
	}
	if len(result.Accepted) == 0 {
		if len(result.Failed) > 0 {
			current, err := NewLocalGit(a.client).FetchRef(ctx, root, input.TargetRef)
			if err != nil {
				return err
			}
			if current != base {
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
		err = merge.PushSharedBranch(publish, root, shared.URL, shared.Branch, base, commit, input.TargetRef)
	} else {
		err = merge.UpdateProtectedBatch(publish, root, input.TargetRef, base, commit, ops, nil, func() error { return nil })
	}
	state, reason, oid := domain.SideEffectCommitted, "held merge batch published", commit
	if err != nil {
		state, reason, oid = domain.SideEffectOutcomeUnknown, "held merge batch outcome undetermined", ""
		if errors.Is(err, merge.ErrStaleBase) {
			state, reason = domain.SideEffectFenceRejected, merge.ReasonStaleBase
		}
		// The ref transaction can succeed before a checkout or remote transport fails.
		if shared, ok := merge.SharedTargetFrom(ctx); ok {
			contains, known, _, readErr := merge.SharedBranchContains(publish, root, shared.URL, shared.Branch, input.TargetRef, commit)
			if readErr == nil && known && contains {
				state, reason, oid = domain.SideEffectCommitted, "held merge batch observed on target", commit
			}
		} else if marker, readErr := merge.ReadOperation(publish, root, ops[0]); readErr == nil {
			if marker == commit {
				state, reason, oid = domain.SideEffectCommitted, "held merge batch observed on target", commit
			} else if marker == "" && !errors.Is(err, merge.ErrStaleBase) {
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
