package dispatch

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

const heldMergeTargetField = "held_merge_target"

type heldMergeTarget struct {
	RepoID    domain.ID
	TargetRef string
}

func heldMergeProof(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (bool, error) {
	effects, err := tx.SideEffects(ctx, &d.ID)
	return slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		return se.Action == domain.ActionMerge && se.State == domain.SideEffectFenceRejected &&
			se.Reason == domain.SideEffectAuthorizationRequired && strings.Contains(se.HeldPredicate, domain.DefectMergeHold) &&
			se.IntentRev == d.Intent.Rev && matches[se.RunID]
	}), err
}

func heldCheckTarget(ctx context.Context, tx store.Reader, run domain.Run, d domain.Dossier, review DeliveryReviewStatus, published bool) (heldMergeTarget, error) {
	if published || run.Role != domain.RunVerifier || run.Kind != domain.KindItem || len(d.RepoTargets) != 1 {
		return heldMergeTarget{}, nil
	}
	held, err := heldMergeProof(ctx, tx, d, review.Matches)
	if err != nil || !held {
		return heldMergeTarget{}, err
	}
	repo, err := tx.Repository(ctx, d.RepoTargets[0].RepoID)
	if err != nil {
		return heldMergeTarget{}, err
	}
	ref, err := ProtectedRef(repo, d)
	if err != nil {
		return heldMergeTarget{}, err
	}
	if !ReplayBranch(repo, ref) {
		return heldMergeTarget{}, nil
	}
	return heldMergeTarget{RepoID: repo.ID, TargetRef: ref}, nil
}

// HeldChecks records busy targets. Only a live stack lead gives a stack wait.
type HeldChecks map[heldMergeTarget]domain.DossierWait

// ActiveHeldChecks reads the reservations recorded on live held check leases.
func ActiveHeldChecks(ctx context.Context, tx store.Reader, runs []domain.Run, now time.Time) (HeldChecks, error) {
	busy := make(HeldChecks)
	for _, run := range runs {
		if run.EndedAt != nil || run.LeaseEpoch == 0 || run.LeasedAt == nil || run.LeaseExpiresAt == nil || !now.Before(*run.LeaseExpiresAt) ||
			run.Kind != domain.KindItem || (run.Role != domain.RunMerge && run.Role != domain.RunVerifier) {
			continue
		}
		rows, err := tx.Audit(ctx, store.AuditFilter{EntityID: &run.ID, Kinds: []domain.EventKind{domain.EventRunLeased},
			Window: domain.TimeRange{From: *run.LeasedAt}})
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			continue
		}
		target, members, err := heldRoundTarget(rows[len(rows)-1])
		if err != nil {
			return nil, err
		}
		if target.TargetRef != "" {
			wait := domain.DossierWait{}
			if len(members) > 0 {
				wait = domain.DossierWait{WaitingOn: domain.WaitNone, Since: *run.LeasedAt,
					Detail: &domain.WaitDetail{Token: domain.HeldStackWait, Ref: *run.DossierID, RunID: run.ID}}
			}
			busy[target] = wait
		}
	}
	return busy, nil
}

// heldRoundTarget reads the lead lease of a stack or the lease of a single check.
func heldRoundTarget(row domain.AuditRow) (heldMergeTarget, []merge.Candidate, error) {
	for _, change := range row.Detail.Changes {
		switch change.Field {
		case heldMergeTargetField:
			var target heldMergeTarget
			err := json.Unmarshal(change.After, &target)
			return target, nil, err
		case domain.HeldMergeBatchField:
			var batch merge.Batch
			if err := json.Unmarshal(change.After, &batch); err != nil {
				return heldMergeTarget{}, nil, err
			}
			if len(batch.Candidates) > 0 && batch.Candidates[0].LeaseRunID == row.EntityID {
				return heldMergeTarget{RepoID: batch.RepoID, TargetRef: batch.TargetRef}, batch.Candidates, nil
			}
		}
	}
	return heldMergeTarget{}, nil, nil
}

// StackWait checks whether the scheduler would defer this queued verifier to a running stack.
func (busy HeldChecks) StackWait(ctx context.Context, tx store.Reader, run domain.Run, d domain.Dossier, kr domain.KeyResult) (bool, error) {
	if len(busy) == 0 || !isQueued(run) || run.Role != domain.RunVerifier || run.Kind != domain.KindItem || d.State != domain.DossierDelivered ||
		d.Delivery == nil || d.Intent.Rev != run.IntentRev || len(d.RepoTargets) != 1 || !VerifierBeforeMerge(d) {
		return false, nil
	}
	hold, err := itemHold(ctx, tx, d, kr, run.Role, false)
	if err != nil || hold.Detail != nil {
		return false, err
	}
	review, err := DeliveryReview(ctx, tx, d)
	if err != nil {
		return false, err
	}
	published, err := DeliveryPublished(ctx, tx, d, review)
	if err != nil {
		return false, err
	}
	target, err := heldCheckTarget(ctx, tx, run, d, review, published)
	return busy[target].Detail != nil, err
}

// firstCheckCanStack reports whether a delivery can use the stack's required-command proof.
func firstCheckCanStack(d domain.Dossier) bool {
	return VerifierBeforeMerge(d) && !d.Bundled() && !slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
		return check.Kind == domain.CheckMutation && !check.Required // even an optional mutation must run
	})
}

// checkStack takes ready verifier runs in queue order once the lead has a slot.
func checkStack(ctx context.Context, tx store.Reader, lead domain.Run, queue []domain.Run,
	items map[domain.ID]domain.Dossier, krs map[domain.ID]domain.KeyResult, node domain.Node,
) (leaseMergeBatch, error) {
	var batch leaseMergeBatch
	var replayOnly bool
	if lead.Role != domain.RunVerifier || lead.Kind != domain.KindItem || lead.DossierID == nil {
		return batch, nil
	}
	for _, run := range queue {
		if batch.RepoID == "" && run.ID != lead.ID {
			continue
		}
		if run.Role != domain.RunVerifier || run.Kind != domain.KindItem || run.DossierID == nil {
			continue
		}
		d := items[*run.DossierID]
		if d.State != domain.DossierDelivered || d.Delivery == nil || d.Intent.Rev != run.IntentRev ||
			len(d.RepoTargets) != 1 || d.Bundled() || !nodeAcceptsDossier(node, &d, "") {
			continue
		}
		if batch.RepoID != "" && d.RepoTargets[0].RepoID != batch.RepoID {
			continue
		}
		hold, err := itemHold(ctx, tx, d, krs[d.KRID], domain.RunMerge, false)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if hold.Detail != nil {
			continue
		}
		review, err := DeliveryReview(ctx, tx, d)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if !review.Cleared {
			continue
		}
		held, err := heldMergeProof(ctx, tx, d, review.Matches)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		published, err := DeliveryPublished(ctx, tx, d, review)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if published {
			continue
		}
		pending, repeat := false, false
		if held {
			ready, err := MutationAllowsMerge(ctx, tx, d)
			if err != nil {
				return leaseMergeBatch{}, err
			}
			if !ready {
				continue
			}
		} else {
			_, pending, repeat, err = mergeVerification(ctx, tx, d)
			if err != nil {
				return leaseMergeBatch{}, err
			}
			if !pending && !firstCheckCanStack(d) {
				continue
			}
		}
		rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventHeldMergeChecked}})
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if checkMergeAlone(rows, d.Delivery) {
			continue
		}
		pin, err := PinnedTo(ctx, tx, d, run)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if pin != nil && pin.NodeID != node.ID {
			continue
		}
		input, err := mergeLeaseBrief(ctx, tx, &d)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		one := input.(leaseMergeBatch)
		if !one.Candidates[0].VerifyOnReplay {
			continue
		}
		if batch.RepoID == "" {
			batch = one
			replayOnly = pending
			batch.Candidates = nil
		} else if one.TargetRef != batch.TargetRef || one.PublishTo != batch.PublishTo {
			continue
		}
		candidate := one.Candidates[0]
		candidate.DeliverySHA256 = one.DeliverySHA256
		candidate.LeaseRunID = run.ID
		candidate.Checks = slices.DeleteFunc(candidate.Checks, func(check domain.Check) bool {
			return !check.Required
		})
		batch.Candidates = append(batch.Candidates, candidate)
		batch.ordinary = batch.ordinary || !held
		batch.protect = batch.protect || held || repeat
	}
	if len(batch.Candidates) == 1 && !replayOnly {
		return leaseMergeBatch{}, nil
	}
	return batch, nil
}

func checkMergeAlone(rows []domain.AuditRow, delivery *domain.Delivery) bool {
	moved := make(map[domain.ID]bool)
	for _, row := range slices.Backward(rows) {
		if row.At.Before(delivery.DeliveredAt) || !slices.Contains(row.Detail.ArtifactHashes, delivery.ArtifactSHA256) {
			continue
		}
		switch row.Detail.ReasonCode {
		case merge.ReasonStaleBase:
			moved[row.EntityID] = true
		case domain.HeldMergeCheckAlone, domain.HeldMergeInheritedFailure:
			if !moved[row.EntityID] {
				return true
			}
		}
	}
	return false
}

// leaseCheckStack binds each item to its own lease and the common manifest.
func leaseCheckStack(ctx context.Context, tx store.Tx, batch leaseMergeBatch, queue []domain.Run, lead domain.Run, event *domain.AuditRow, ids domain.IDGenerator) error {
	raw, err := json.Marshal(batch.Batch)
	if err != nil {
		return err
	}
	event.Detail.Changes = append(event.Detail.Changes, domain.FieldChange{Field: domain.HeldMergeBatchField, After: raw})
	for _, candidate := range batch.Candidates[1:] {
		i := slices.IndexFunc(queue, func(run domain.Run) bool { return run.ID == candidate.LeaseRunID })
		run := queue[i]
		run.Role, run.Runtime, run.NodeID, run.PoolID = domain.RunMerge, lead.Runtime, lead.NodeID, lead.PoolID
		run.LeasedAt, run.LeaseExpiresAt, run.LastEventAt = lead.LeasedAt, lead.LeaseExpiresAt, lead.LastEventAt
		run.LeaseEpoch, run.LeaseNonceHash = lead.LeaseEpoch, lead.LeaseNonceHash
		peer := *event
		peer.EventID, peer.EntityID, peer.DossierID = ids.NewID(), run.ID, run.DossierID
		peer.Detail.ArtifactHashes = []domain.Hash{candidate.DeliverySHA256}
		if err := tx.UpdateRun(ctx, 0, run, peer); err != nil {
			return err
		}
	}
	return nil
}
