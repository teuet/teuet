package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

const batchHoldField = "held_merge_prior_hold"

func (c command) authorizeHeldBatch(lead domain.Run, req CheckSideEffectRequest) (CheckSideEffectResult, error) {
	if lead.Role != domain.RunMerge || lead.DossierID == nil || *lead.DossierID != req.DossierID ||
		lead.LeasedAt == nil || lead.EndedAt != nil || leaseExpired(lead, c.at) ||
		!ownsLease(lead, req.LeaseEpoch, req.LeaseNonce) {
		return CheckSideEffectResult{}, ErrStaleEpoch
	}
	lease, err := c.heldBatchLease(lead)
	if err != nil {
		return CheckSideEffectResult{}, err
	}
	var manifest merge.Batch
	for _, change := range lease.Detail.Changes {
		if change.Field == domain.HeldMergeBatchField {
			if err := json.Unmarshal(change.After, &manifest); err != nil {
				return CheckSideEffectResult{}, err
			}
		}
	}
	update, result := req.Publish, req.Publish.Batch
	base, commit, tree := result.Publication()
	if len(manifest.Candidates) < 2 || manifest.Candidates[0].LeaseRunID != lead.ID ||
		manifest.RepoID != update.RepoID || update.OldOID != base ||
		update.NewOID != commit || update.TreeOID != tree || !domain.ValidOID(update.OldOID) ||
		!batchAccountsForMembers(manifest, *result) {
		return CheckSideEffectResult{}, invalid("batch proof differs from the leased merge")
	}
	if result.MovedTo == "" {
		rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunLeased, domain.EventDefectReported, domain.EventDossierReopened},
			Window: domain.TimeRange{From: lease.At}})
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		afterLease := false
		for _, row := range rows {
			if row.EventID == lease.EventID {
				afterLease = true
			} else if afterLease && row.Kind != domain.EventRunLeased {
				return CheckSideEffectResult{Reason: "defect_reported_during_batch"}, nil
			}
		}
	}
	type grant struct {
		item     domain.Dossier
		run      domain.Run
		req      CheckSideEffectRequest
		old      *domain.SideEffect
		decision *domain.DecisionLog
	}
	var grants []grant
	for _, member := range manifest.Candidates {
		d, err := c.tx.Dossier(c.ctx, member.DossierID)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if d.Intent.Rev != member.IntentRev || d.Delivery == nil || d.Delivery.ArtifactSHA256 != member.DeliverySHA256 {
			return CheckSideEffectResult{Reason: "stale_delivery"}, nil
		}
		run, err := c.submissionRun(member.LeaseRunID)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if !ownsLease(run, req.LeaseEpoch, req.LeaseNonce) || run.EndedAt != nil || leaseExpired(run, c.at) {
			return CheckSideEffectResult{}, ErrStaleEpoch
		}
		if result.MovedTo == "" && !slices.Contains(result.Accepted, member.DossierID) {
			continue
		}
		check := req
		check.DossierID, check.IntentRev, check.RunID = member.DossierID, member.IntentRev, member.LeaseRunID
		check.Target = member.OperationTarget
		if check.Target == "" {
			check.Target = manifest.TargetRef
		}
		check.OpID = domain.SideEffectOpID(check.DossierID, check.IntentRev, check.Action, check.Target)
		if result.MovedTo != "" {
			grants = append(grants, grant{run: run, req: check})
			continue
		}
		var decision *domain.DecisionLog
		reason, _, err := c.sideEffectGuardFailure(d, run, check, true, true, &decision)
		if err != nil || reason != "" {
			return CheckSideEffectResult{Reason: reason}, err
		}
		if err := c.authorizePublish(d, run, check); err != nil {
			return CheckSideEffectResult{}, err
		}
		current, err := c.tx.SideEffect(c.ctx, check.OpID)
		var old *domain.SideEffect
		switch {
		case err == nil:
			held := awaitingSideEffectAuthorization(current, d) && strings.Contains(current.HeldPredicate, defectHoldMark)
			pending := current.State == domain.SideEffectRequested && sameSideEffectLease(current, run) && current.ResultRef == update.NewOID
			if !held && !pending {
				return CheckSideEffectResult{Reason: "prior_merge_outcome"}, nil
			}
			old = &current
		case errors.Is(err, store.ErrNotFound):
			return CheckSideEffectResult{Reason: "defect_hold_changed"}, nil
		default:
			return CheckSideEffectResult{}, err
		}
		grants = append(grants, grant{d, run, check, old, decision})
	}
	for _, artifact := range update.BatchEvidence {
		if c.s.cfg.CAS != nil {
			if err := c.s.cfg.CAS.Verify(c.ctx, artifact); err != nil {
				return CheckSideEffectResult{}, err
			}
		}
		if err := c.recordReceiptArtifact(artifact, lead.DossierID); err != nil {
			return CheckSideEffectResult{}, err
		}
	}
	for _, g := range grants {
		if result.MovedTo != "" {
			if err := c.restoreMovedBatchHold(g.run, g.req.OpID); err != nil {
				return CheckSideEffectResult{}, err
			}
		} else if _, err := c.persistSideEffectCheck(g.old, g.item, g.run, g.req, true, "", "", g.decision); err != nil {
			return CheckSideEffectResult{}, err
		}
	}
	if err := c.recordHeldBatchResult(lead.ID, manifest, *result); err != nil {
		return CheckSideEffectResult{}, err
	}
	return CheckSideEffectResult{Allowed: true}, nil
}

// A target can still move between authorization and the guarded ref update.
// Restore the original hold, including when it took effect, for a fresh round.
func (c command) restoreMovedBatchHold(run domain.Run, op domain.Hash) error {
	effect, err := c.tx.SideEffect(c.ctx, op)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || !sameSideEffectLease(effect, run) ||
		(effect.State != domain.SideEffectRequested && (effect.State != domain.SideEffectFenceRejected || effect.Reason != merge.ReasonStaleBase)) {
		return err
	}
	id := domain.ID(op)
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &id, Kinds: []domain.EventKind{domain.EventSideEffectRequested},
		Window: domain.TimeRange{From: *run.LeasedAt}})
	if err != nil {
		return err
	}
	for _, row := range slices.Backward(rows) {
		if !slices.Contains(row.Detail.RelatedIDs, run.ID) {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field != batchHoldField {
				continue
			}
			var held domain.SideEffect
			if err := json.Unmarshal(change.Before, &held); err != nil {
				return err
			}
			ev := c.event(domain.EventSideEffectFenceRejected, domain.EntitySideEffect, id, run.DossierID)
			ev.Detail.ReasonCode = merge.ReasonStaleBase
			ev.Detail.RelatedIDs = []domain.ID{run.ID}
			return c.tx.UpdateSideEffect(c.ctx, effect.State, held, ev)
		}
	}
	return nil
}

func (c command) recordHeldBatchResult(lead domain.ID, manifest merge.Batch, result merge.BatchResult) error {
	result.TargetRef = manifest.TargetRef
	_, published, _ := result.Publication()
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	for _, member := range manifest.Candidates {
		ev := c.event(domain.EventHeldMergeChecked, domain.EntityRun, member.LeaseRunID, &member.DossierID)
		ev.Detail.RelatedIDs = []domain.ID{lead}
		ev.Detail.ArtifactHashes = []domain.Hash{member.DeliverySHA256}
		if member.LeaseRunID == lead {
			ev.Detail.Changes = []domain.FieldChange{{Field: domain.HeldMergeBatchField, After: raw}}
		}
		if slices.Contains(result.Accepted, member.DossierID) {
			commit, _ := json.Marshal(published)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.BatchPublishedCommitField, After: commit})
		}
		if result.MovedTo != "" {
			ev.Detail.ReasonCode = merge.ReasonStaleBase
		} else if result.Unavailable || slices.Contains(result.Failed, member.DossierID) || slices.Contains(result.Conflicts, member.DossierID) {
			ev.Detail.ReasonCode = domain.HeldMergeCheckAlone
		}
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return err
		}
	}
	return nil
}

func batchFailedAttempt(result merge.BatchResult, member domain.ID) merge.BatchAttempt {
	for _, attempt := range slices.Backward(result.Attempts) {
		if len(attempt.Members) != 0 && attempt.Members[len(attempt.Members)-1] == member {
			return attempt
		}
	}
	return merge.BatchAttempt{}
}

// completeHeldBatchCheck applies a failed search result after the node confirms
// that the failed check still applies at the publication base.
func (c command) completeHeldBatchCheck(item domain.Dossier, run domain.Run) (domain.Dossier, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &run.ID, Kinds: []domain.EventKind{domain.EventHeldMergeChecked}})
	if err != nil {
		return item, err
	}
	if run.LeasedAt == nil || len(rows) == 0 || item.Delivery == nil || !slices.Contains(rows[len(rows)-1].Detail.ArtifactHashes, item.Delivery.ArtifactSHA256) {
		return item, store.ErrConflict
	}
	result, err := heldBatchResult(c.ctx, c.tx, rows[len(rows)-1])
	if err != nil || !slices.Contains(result.Failed, item.ID) {
		return item, err
	}
	effects, err := c.tx.SideEffects(c.ctx, &item.ID)
	if err != nil {
		return item, err
	}
	for _, effect := range effects {
		if !awaitingSideEffectAuthorization(effect, item) || !strings.Contains(effect.HeldPredicate, defectHoldMark) ||
			effect.UpdatedAt.After(*run.LeasedAt) {
			continue
		}
		attempt := batchFailedAttempt(result, item.ID)
		if slices.ContainsFunc(attempt.Checks, func(row merge.BatchCheck) bool {
			return row.Result == domain.VerificationFail && !slices.Contains(item.Intent.Acceptance, row.Check)
		}) {
			ev := c.event(domain.EventHeldMergeChecked, domain.EntityRun, run.ID, &item.ID)
			ev.Detail.ReasonCode = domain.HeldMergeInheritedFailure
			ev.Detail.ArtifactHashes = []domain.Hash{item.Delivery.ArtifactSHA256}
			if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
				return item, err
			}
		}
		evidence := effect
		evidence.RunID = run.ID
		if err := c.recordBatchProbes(item, evidence, attempt, domain.VerificationFail); err != nil {
			return item, err
		}
		return c.askForHeldMerge(item, effect, heldMergeQuestion(item, effect))
	}
	return item, nil
}

func (c command) heldMergeInheritedFailure(d domain.Dossier) (bool, error) {
	if d.Delivery == nil {
		return false, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID,
		Kinds: []domain.EventKind{domain.EventHeldMergeChecked}, Window: domain.TimeRange{From: d.Delivery.DeliveredAt}})
	return slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return row.Detail.ReasonCode == domain.HeldMergeInheritedFailure && slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256)
	}), err
}

func batchAccountsForMembers(batch merge.Batch, result merge.BatchResult) bool {
	if replay := result.Replay; replay != nil {
		if result.MovedTo != "" || result.Unavailable || replay.BaseOID == result.BaseOID ||
			!domain.ValidOID(result.BaseOID) || !domain.ValidOID(replay.BaseOID) || !domain.ValidOID(replay.Commit) ||
			replay.Reason == "" || len(replay.Commits) == 0 || replay.Commits[len(replay.Commits)-1] != replay.BaseOID ||
			slices.ContainsFunc(replay.Commits, func(oid string) bool { return !domain.ValidOID(oid) || oid == result.BaseOID }) {
			return false
		}
		if len(result.Accepted) == 0 {
			if replay.Commit != replay.BaseOID || replay.Tree != "" {
				return false
			}
		} else if !domain.ValidOID(replay.Tree) {
			return false
		}
	}
	if len(result.Members) != len(batch.Candidates) {
		return false
	}
	for i, member := range batch.Candidates {
		if result.Members[i] != member.DossierID {
			return false
		}
	}
	if result.MovedTo != "" {
		return domain.ValidOID(result.MovedTo) && result.MovedTo != result.BaseOID &&
			len(result.Accepted)+len(result.Conflicts)+len(result.Failed) == 0 && result.Commit == result.BaseOID && result.Tree == ""
	}
	if result.Unavailable {
		return len(result.Accepted) == 0 && result.Commit == result.BaseOID && result.Tree == ""
	}
	if len(result.Accepted)+len(result.Conflicts)+len(result.Failed) != len(batch.Candidates) {
		return false
	}
	accepted := 0
	var proof merge.BatchAttempt
	for _, attempt := range result.Attempts {
		if attempt.Commit == result.Commit && attempt.Tree == result.Tree &&
			slices.Equal(attempt.Members, result.Accepted) {
			if !slices.ContainsFunc(attempt.Checks, func(check merge.BatchCheck) bool {
				return check.Result != domain.VerificationPass
			}) {
				proof = attempt
			}
		}
	}
	for _, member := range batch.Candidates {
		if slices.Contains(result.Failed, member.DossierID) != slices.Contains(result.Conflicts, member.DossierID) {
			continue
		}
		if accepted == len(result.Accepted) || result.Accepted[accepted] != member.DossierID || !domain.ValidOID(proof.Tree) {
			return false
		}
		for _, check := range member.Checks {
			if !slices.ContainsFunc(proof.Checks, func(row merge.BatchCheck) bool {
				return row.Check == check && row.Result == domain.VerificationPass
			}) {
				return false
			}
		}
		accepted++
	}
	return accepted == len(result.Accepted)
}

func (c command) heldBatchLease(run domain.Run) (domain.AuditRow, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: run.DossierID, Kinds: []domain.EventKind{domain.EventRunLeased}})
	if err != nil {
		return domain.AuditRow{}, err
	}
	for _, row := range slices.Backward(rows) {
		if row.EntityID == run.ID {
			return row, nil
		}
	}
	return domain.AuditRow{}, nil
}

// recordPublishedBatchProbes attaches the passing proof only after Git lands
// the commit authorized by the check. Recovery through the operation marker uses this
// same path if the reporting node disappeared after the ref update.
func (c command) recordPublishedBatchProbes(d domain.Dossier, effect domain.SideEffect) error {
	if d.Delivery == nil || d.Intent.Rev != effect.IntentRev {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventHeldMergeChecked}})
	if err != nil {
		return err
	}
	for _, row := range slices.Backward(rows) {
		if row.EntityID != effect.RunID || !slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			continue
		}
		result, err := heldBatchResult(c.ctx, c.tx, row)
		if err != nil {
			return err
		}
		_, published, _ := result.Publication()
		if published != effect.ResultRef || !slices.Contains(result.Accepted, d.ID) {
			continue
		}
		for _, attempt := range slices.Backward(result.Attempts) {
			if attempt.Commit == result.Commit && attempt.Tree == result.Tree && slices.Equal(attempt.Members, result.Accepted) {
				return c.recordBatchProbes(d, effect, attempt, domain.VerificationPass)
			}
		}
	}
	return nil
}

func (c command) recordBatchProbes(d domain.Dossier, effect domain.SideEffect, attempt merge.BatchAttempt, result domain.VerificationResult) error {
	for _, check := range d.Intent.Acceptance {
		i := slices.IndexFunc(attempt.Checks, func(row merge.BatchCheck) bool {
			return row.Check == check && row.Result == result && row.Evidence != ""
		})
		if i < 0 {
			continue
		}
		p := domain.ProbeResult{ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: effect.RunID,
			CheckID: check.ID, Result: result, DeliverySHA256: d.Delivery.ArtifactSHA256,
			EvidenceSHA256: attempt.Checks[i].Evidence, RecordedAt: c.at}
		ev := c.event(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &d.ID)
		ev.Detail.RelatedIDs = []domain.ID{effect.RunID, check.ID}
		ev.Detail.ArtifactHashes = []domain.Hash{p.DeliverySHA256, p.EvidenceSHA256}
		commit, _ := json.Marshal(attempt.Commit)
		tree, _ := json.Marshal(attempt.Tree)
		ev.Detail.Changes = []domain.FieldChange{{Field: domain.TestedCommitField, After: commit}, {Field: domain.TestedTreeField, After: tree}}
		if err := c.tx.InsertProbeResult(c.ctx, p, ev); err != nil {
			return err
		}
	}
	return nil
}

func heldBatchResult(ctx context.Context, r store.Reader, row domain.AuditRow) (merge.BatchResult, error) {
	if len(row.Detail.RelatedIDs) == 0 {
		return merge.BatchResult{}, nil
	}
	lead := row.Detail.RelatedIDs[0]
	rows := []domain.AuditRow{row}
	if row.EntityID != lead {
		var err error
		rows, err = r.Audit(ctx, store.AuditFilter{EntityID: &lead, Kinds: []domain.EventKind{domain.EventHeldMergeChecked}})
		if err != nil {
			return merge.BatchResult{}, err
		}
	}
	for _, event := range slices.Backward(rows) {
		if event.At.After(row.At) || (event.Detail.ReasonCode == merge.ReasonStaleBase) != (row.Detail.ReasonCode == merge.ReasonStaleBase) {
			continue
		}
		for _, change := range event.Detail.Changes {
			if change.Field == domain.HeldMergeBatchField {
				var result merge.BatchResult
				err := json.Unmarshal(change.After, &result)
				return result, err
			}
		}
	}
	return merge.BatchResult{}, nil
}

func heldMergeSummaries(ctx context.Context, r store.Reader, rows []domain.AuditRow) ([]domain.HeldMergeSummary, error) {
	var summaries []domain.HeldMergeSummary
	seen, landed := make(map[domain.ID]bool), make(map[domain.ID]bool)
	for _, row := range slices.Backward(rows) {
		if row.Kind == domain.EventSideEffectCommitted && len(row.Detail.RelatedIDs) > 0 {
			landed[row.Detail.RelatedIDs[0]] = true
		}
		if row.Kind != domain.EventHeldMergeChecked || len(row.Detail.RelatedIDs) == 0 {
			continue
		}
		lead := row.Detail.RelatedIDs[0]
		if seen[lead] {
			continue
		}
		seen[lead] = true
		batch, err := heldBatchResult(ctx, r, row)
		if err != nil {
			return nil, err
		}
		summary := domain.HeldMergeSummary{RunID: lead, Members: batch.Members,
			Tree: batch.Tree, Failed: batch.Failed, Conflicts: batch.Conflicts}
		if batch.MovedTo != "" {
			summary.TargetRef, summary.BaseOID, summary.MovedTo = batch.TargetRef, batch.BaseOID, batch.MovedTo
		}
		if batch.Replay != nil {
			if landed[row.EntityID] {
				summary.LandedTree = batch.Replay.Tree
			}
			summary.SkippedCommits, summary.ReuseReason = batch.Replay.Commits, batch.Replay.Reason
		}
		if row.DossierID != nil && slices.Contains(batch.Failed, *row.DossierID) {
			summary.Tree = batchFailedAttempt(batch, *row.DossierID).Tree
		}
		for _, attempt := range batch.Attempts {
			for _, check := range attempt.Checks {
				if check.Result == domain.VerificationFail && !slices.Contains(summary.FailedChecks, check.Check.ID) {
					summary.FailedChecks = append(summary.FailedChecks, check.Check.ID)
				}
			}
		}
		summaries = append(summaries, summary)
	}
	slices.Reverse(summaries)
	return summaries, nil
}
