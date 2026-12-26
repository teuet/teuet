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

func heldCheckTarget(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (heldMergeTarget, error) {
	held, err := heldMergeProof(ctx, tx, d, matches)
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
	entry, _ := repo.Target(ref)
	if ref == "" || entry.External() != "" {
		return heldMergeTarget{}, nil
	}
	return heldMergeTarget{RepoID: repo.ID, TargetRef: ref}, nil
}

func activeHeldCheckTargets(ctx context.Context, tx store.Reader, runs []domain.Run, now time.Time) (map[heldMergeTarget]bool, error) {
	busy := make(map[heldMergeTarget]bool)
	for _, run := range runs {
		if run.LeasedAt == nil || run.LeaseExpiresAt == nil || !now.Before(*run.LeaseExpiresAt) ||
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
		for _, change := range rows[len(rows)-1].Detail.Changes {
			if change.Field != heldMergeTargetField && change.Field != domain.HeldMergeBatchField {
				continue
			}
			var target heldMergeTarget
			if err := json.Unmarshal(change.After, &target); err != nil {
				return nil, err
			}
			busy[target] = true
		}
	}
	return busy, nil
}

// heldMergeBatch uses the existing queue order and only includes verifier runs
// waiting on proof for a delivery that has already reached the merge fence.
func heldMergeBatch(ctx context.Context, tx store.Reader, lead domain.Run, queue []domain.Run,
	items map[domain.ID]domain.Dossier, krs map[domain.ID]domain.KeyResult, node domain.Node,
) (leaseMergeBatch, error) {
	var batch leaseMergeBatch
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
		if !held {
			continue
		}
		rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventHeldMergeChecked}})
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if checkHeldMergeAlone(rows, d.Delivery) {
			continue
		}
		pin, err := PinnedTo(ctx, tx, d, run)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if pin != nil && pin.NodeID != node.ID {
			continue
		}
		ready, err := MutationAllowsMerge(ctx, tx, d)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		if !ready {
			continue
		}
		input, err := mergeLeaseBrief(ctx, tx, &d)
		if err != nil {
			return leaseMergeBatch{}, err
		}
		one := input.(leaseMergeBatch)
		if one.TargetRef == "" || (domain.PublicationTarget{PublishTo: one.PublishTo}).External() != "" {
			continue
		}
		if batch.RepoID == "" {
			batch = one
			batch.Candidates = nil
		} else if one.TargetRef != batch.TargetRef || one.PublishTo != batch.PublishTo {
			continue
		}
		candidate := one.Candidates[0]
		candidate.DeliverySHA256 = one.DeliverySHA256
		candidate.LeaseRunID = run.ID
		candidate.Checks = slices.DeleteFunc(slices.Clone(d.Intent.Acceptance), func(check domain.Check) bool {
			return !check.Required || (!check.Kind.IsCommand() && check.Kind != "")
		})
		batch.Candidates = append(batch.Candidates, candidate)
	}
	if len(batch.Candidates) < 2 {
		return leaseMergeBatch{}, nil
	}
	return batch, nil
}

func checkHeldMergeAlone(rows []domain.AuditRow, delivery *domain.Delivery) bool {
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

// leaseHeldMergeBatch binds each item to its own lease and the common manifest.
func leaseHeldMergeBatch(ctx context.Context, tx store.Tx, batch leaseMergeBatch, queue []domain.Run, lead domain.Run, event *domain.AuditRow, ids domain.IDGenerator) error {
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
