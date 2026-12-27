package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

const (
	batchHoldField            = "held_merge_prior_hold"
	batchFailureEvidenceField = "held_merge_failure_evidence"
)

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
	manifest, err := heldBatchManifest(lease)
	if err != nil {
		return CheckSideEffectResult{}, err
	}
	update, result := req.Publish, req.Publish.Batch
	base, commit, tree := result.Publication()
	if !manifest.IsStack() || manifest.Candidates[0].LeaseRunID != lead.ID ||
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
			rejected := current.State == domain.SideEffectFenceRejected
			pending := current.State == domain.SideEffectRequested && sameSideEffectLease(current, run) && current.ResultRef == update.NewOID
			if !rejected && !pending {
				return CheckSideEffectResult{Reason: "prior_merge_outcome"}, nil
			}
			old = &current
		case !errors.Is(err, store.ErrNotFound):
			return CheckSideEffectResult{}, err
		}
		grants = append(grants, grant{d, run, check, old, decision})
	}
	passEvidence := map[domain.Hash]bool{}
	for _, attempt := range result.Attempts {
		for _, check := range attempt.Checks {
			if check.Result == domain.VerificationPass {
				passEvidence[check.Evidence] = true
			}
		}
	}
	acceptedEvidence := map[domain.Hash]bool{}
	for _, artifact := range update.BatchEvidence {
		if err := c.verifyCheckArtifact(artifact); err != nil {
			if passEvidence[artifact.SHA256] {
				return CheckSideEffectResult{}, err
			}
			continue
		}
		if err := c.recordReceiptArtifact(artifact, nil); err != nil {
			return CheckSideEffectResult{}, err
		}
		acceptedEvidence[artifact.SHA256] = true
	}
	for _, attempt := range result.Attempts {
		for i, check := range attempt.Checks {
			if check.Evidence != "" && !acceptedEvidence[check.Evidence] {
				attempt.Checks[i].Evidence = ""
			}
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
	// The lead's event holds the batch proof. Each failed member's event holds its receipt references.
	failedEvidence := map[domain.ID]map[int]domain.Hash{}
	for _, id := range result.Failed {
		if attempt := result.FailedAttempt(id); attempt != nil {
			refs := map[int]domain.Hash{}
			for i, check := range attempt.Checks {
				if check.Result == domain.VerificationFail && check.Evidence != "" {
					refs[i] = check.Evidence
				}
			}
			if len(refs) > 0 {
				failedEvidence[id] = refs
			}
		}
	}
	result.Attempts = slices.Clone(result.Attempts)
	for i := range result.Attempts {
		attempt := &result.Attempts[i]
		attempt.Checks = slices.Clone(attempt.Checks)
		for j := range attempt.Checks {
			if attempt.Checks[j].Result != domain.VerificationPass {
				attempt.Checks[j].Evidence = ""
			}
		}
	}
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
		if refs := failedEvidence[member.DossierID]; len(refs) > 0 {
			encoded, err := json.Marshal(refs)
			if err != nil {
				return err
			}
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: batchFailureEvidenceField, After: encoded})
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

// completeBatchCheck applies a failed search result after the node confirms
// that the failed check still applies at the publication base.
func (c command) completeBatchCheck(item domain.Dossier, run domain.Run) (domain.Dossier, error) {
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
	attempt := result.FailedAttempt(item.ID)
	if attempt == nil {
		return item, nil
	}
	reason := batchCheckFailure(*attempt)
	linked := map[domain.Hash]bool{}
	for _, row := range attempt.Checks {
		if row.Result == domain.VerificationFail && row.Evidence != "" && !linked[row.Evidence] {
			linked[row.Evidence] = true
			if err := c.linkRunArtifact(item.ID, run.ID, run.IntentRev, row.Evidence); err != nil {
				return item, err
			}
		}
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
		if err := c.recordBatchProbes(item, evidence, *attempt, domain.VerificationFail); err != nil {
			return item, err
		}
		question := heldMergeQuestion(item, effect)
		if reason != "" {
			question += " " + reason
		}
		return c.askForHeldMerge(item, effect, question)
	}
	base, _, _ := result.Publication()
	failure := merge.CombinedFailure{Tip: base, Failures: []string{reason}}
	return c.reworkMergeConflict(item, domain.SideEffect{
		RunID: run.ID, IntentRev: run.IntentRev, Action: domain.ActionMerge,
		Target: result.TargetRef, ResultRef: base, Reason: failure.Reason(),
	}, nil)
}

const (
	heldScopedRecheckPassed = "held_scoped_recheck_passed"
	heldScopedRecheckFailed = "held_scoped_recheck_failed"
)

func (c command) heldMergeFailure(d domain.Dossier) (domain.AuditRow, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID,
		Kinds: []domain.EventKind{domain.EventHeldMergeChecked}})
	return heldMergeFailure(d, rows), err
}

func heldMergeFailure(d domain.Dossier, rows []domain.AuditRow) domain.AuditRow {
	if d.Delivery == nil {
		return domain.AuditRow{}
	}
	for _, row := range slices.Backward(rows) {
		if row.Kind != domain.EventHeldMergeChecked || row.At.Before(d.Delivery.DeliveredAt) ||
			!slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			continue
		}
		switch row.Detail.ReasonCode {
		case domain.HeldMergeInheritedFailure, heldScopedRecheckFailed:
			return row
		case heldScopedRecheckPassed:
			return domain.AuditRow{}
		}
	}
	return domain.AuditRow{}
}

// Old batch rows recorded raw failures. Retry an unanswered question only when
// its isolated failure came from the generated scoped check. Older nodes marked
// this check required, so the leased manifest distinguishes it from a declared one.
func (c command) legacyHeldScopedQuestion(d domain.Dossier, effect domain.SideEffect, failure domain.AuditRow) (domain.Ask, error) {
	if failure.Detail.ReasonCode != domain.HeldMergeInheritedFailure || failure.At.Before(effect.UpdatedAt) {
		return domain.Ask{}, nil
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return domain.Ask{}, err
	}
	i := slices.IndexFunc(asks, func(ask domain.Ask) bool {
		return isSideEffectAuthorizationAsk(ask, d.Owner, effect.OpID) && !ask.OpenedAt.Before(failure.At) &&
			(ask.State == domain.AskOpen || ask.State == domain.AskTimedOut)
	})
	if i < 0 {
		return domain.Ask{}, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &failure.EntityID, Kinds: []domain.EventKind{domain.EventHeldMergeChecked}})
	if err != nil {
		return domain.Ask{}, err
	}
	iBatch := slices.IndexFunc(rows, func(row domain.AuditRow) bool {
		return row.Detail.ReasonCode == domain.HeldMergeCheckAlone && len(row.Detail.RelatedIDs) != 0
	})
	if iBatch < 0 {
		return domain.Ask{}, nil
	}
	row := rows[iBatch]
	result, err := heldBatchResult(c.ctx, c.tx, row)
	if err != nil || !slices.Contains(result.Failed, d.ID) {
		return domain.Ask{}, err
	}
	attempt := result.FailedAttempt(d.ID)
	if attempt == nil {
		return domain.Ask{}, nil
	}
	failed := slices.DeleteFunc(slices.Clone(attempt.Checks), func(check merge.BatchCheck) bool {
		return check.Result == domain.VerificationPass
	})
	if len(failed) != 1 || failed[0].Check.ID != domain.ScopedCheckID ||
		failed[0].Result != domain.VerificationFail || !failed[0].Check.Required {
		return domain.Ask{}, nil
	}
	lead, err := c.tx.Run(c.ctx, row.Detail.RelatedIDs[0])
	if err != nil {
		return domain.Ask{}, err
	}
	lease, err := c.heldBatchLease(lead)
	if err != nil {
		return domain.Ask{}, err
	}
	manifest, err := heldBatchManifest(lease)
	if err != nil || len(manifest.Candidates) == 0 {
		return domain.Ask{}, err
	}
	for _, member := range manifest.Candidates {
		if slices.Contains(attempt.Members, member.DossierID) && slices.Contains(member.Checks, failed[0].Check) {
			return domain.Ask{}, nil
		}
	}
	return asks[i], nil
}

func (c command) completeHeldScopedRecheck(d domain.Dossier, run domain.Run, req RunReceipt, probes []domain.ProbeResult) (bool, error) {
	if run.Role != domain.RunVerifier || run.Kind == domain.KindShadow || run.LeasedAt == nil ||
		d.State != domain.DossierDelivered || !provableMerge(d) {
		return false, nil
	}
	failure, err := c.heldMergeFailure(d)
	if err != nil || failure.Detail.ReasonCode != domain.HeldMergeInheritedFailure || run.LeasedAt.Before(failure.At) {
		return false, err
	}
	effects, err := c.tx.SideEffects(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	for _, effect := range effects {
		if !awaitingSideEffectAuthorization(effect, d) || !strings.Contains(effect.HeldPredicate, defectHoldMark) {
			continue
		}
		ask, err := c.legacyHeldScopedQuestion(d, effect, failure)
		if err != nil {
			return false, err
		}
		if ask.ID == "" || run.LeasedAt.Before(ask.OpenedAt) {
			continue
		}
		return true, c.recordHeldScopedRecheck(d, effect, ask, run, req, probes)
	}
	return false, nil
}

func (c command) recordHeldScopedRecheck(d domain.Dossier, effect domain.SideEffect, ask domain.Ask,
	run domain.Run, req RunReceipt, probes []domain.ProbeResult,
) error {
	c.actor = l0
	ev := c.event(domain.EventHeldMergeChecked, domain.EntityRun, run.ID, &d.ID)
	ev.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
	required := requiredMergeChecks(d)
	var failures []string
	var commit string
	for _, probe := range req.Probes {
		commit = cmp.Or(probe.TestedCommit, commit)
		if probe.Result != domain.VerificationPass && (probe.CheckID == domain.ScopedCheckID || slices.Contains(required, probe.CheckID)) {
			failures = append(failures, fmt.Sprintf("%s returned %s", probe.CheckID, probe.Result))
		}
	}
	if len(failures) == 0 && req.Outcome == domain.RunSucceeded && req.ReplayConflict == nil {
		rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
		if err != nil {
			return err
		}
		if probesPassOnTree(d, required, probes, rows, []domain.Run{run}, "", "") {
			ev.Detail.ReasonCode = heldScopedRecheckPassed
			return c.tx.AppendEvent(c.ctx, ev)
		}
	}
	result := "the checks did not prove the merged tree"
	switch {
	case req.ReplayConflict != nil:
		result = fmt.Sprintf("replay onto %s conflicted in %s", req.ReplayConflict.BaseOID, strings.Join(req.ReplayConflict.Paths, ", "))
	case len(failures) != 0:
		result = strings.Join(failures, ", ")
		if commit != "" {
			result += " on " + commit
		}
	case req.Outcome != domain.RunSucceeded:
		result = fmt.Sprintf("the verifier run %s ended as %s", run.ID, req.Outcome)
	}
	ev.EntityKind, ev.EntityID = domain.EntityAsk, ask.ID
	ev.Detail.ReasonCode = heldScopedRecheckFailed
	question := mergeQuestion(effect.Target, effect.HeldPredicate) + " The latest verification reported that " + result + "."
	changes, err := fieldChange(nil, "question", ask.Question, question)
	if err != nil {
		return err
	}
	ev.Detail.Changes = changes
	ask.Question = question
	return c.tx.UpdateAsk(c.ctx, ask.State, ask, ev)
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

func heldBatchManifest(lease domain.AuditRow) (merge.Batch, error) {
	var batch merge.Batch
	for _, change := range lease.Detail.Changes {
		if change.Field == domain.HeldMergeBatchField {
			err := json.Unmarshal(change.After, &batch)
			return batch, err
		}
	}
	return batch, nil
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
		row := attempt.Checks[i]
		p := domain.ProbeResult{ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: effect.RunID,
			CheckID: check.ID, Result: result, DeliverySHA256: d.Delivery.ArtifactSHA256,
			EvidenceSHA256: row.Evidence, RecordedAt: c.at}
		if row.Execution != nil {
			ms := row.Execution.Duration.Milliseconds()
			p.DurationMs = &ms
		}
		ev := c.event(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &d.ID)
		ev.Detail.RelatedIDs = []domain.ID{effect.RunID, check.ID}
		ev.Detail.ArtifactHashes = []domain.Hash{p.DeliverySHA256, p.EvidenceSHA256}
		commit, _ := json.Marshal(attempt.Commit)
		tree, _ := json.Marshal(attempt.Tree)
		ev.Detail.Changes = []domain.FieldChange{{Field: domain.TestedCommitField, After: commit}, {Field: domain.TestedTreeField, After: tree}}
		if result == domain.VerificationFail {
			reason := row.FailureReason()
			raw, _ := json.Marshal(reason + c.checkOutputTails(d.ID, effect.RunID, reason))
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.ProbeFailureField, After: raw})
		}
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
				if err := json.Unmarshal(change.After, &result); err != nil {
					return merge.BatchResult{}, err
				}
				err := restoreBatchFailureEvidence(row, result)
				return result, err
			}
		}
	}
	return merge.BatchResult{}, nil
}

func restoreBatchFailureEvidence(row domain.AuditRow, result merge.BatchResult) error {
	if row.DossierID == nil {
		return nil
	}
	attempt := result.FailedAttempt(*row.DossierID)
	if attempt == nil {
		return nil
	}
	for _, change := range row.Detail.Changes {
		if change.Field != batchFailureEvidenceField {
			continue
		}
		var refs map[int]domain.Hash
		if err := json.Unmarshal(change.After, &refs); err != nil {
			return err
		}
		for i, hash := range refs {
			if i >= 0 && i < len(attempt.Checks) && attempt.Checks[i].Result == domain.VerificationFail {
				attempt.Checks[i].Evidence = hash
			}
		}
		break
	}
	return nil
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
		if row.DossierID != nil {
			if attempt := batch.FailedAttempt(*row.DossierID); attempt != nil {
				summary.Tree = attempt.Tree
				summary.Rejection = batchCheckFailure(*attempt)
			}
		}
		for _, attempt := range batch.Attempts {
			for _, check := range attempt.Checks {
				summary.BrokenOnBase = append(summary.BrokenOnBase, check.BrokenOnBase...)
				if check.Result == domain.VerificationFail && !slices.Contains(summary.FailedChecks, check.Check.ID) {
					summary.FailedChecks = append(summary.FailedChecks, check.Check.ID)
				}
			}
		}
		slices.Sort(summary.BrokenOnBase)
		summary.BrokenOnBase = slices.Compact(summary.BrokenOnBase)
		summaries = append(summaries, summary)
	}
	slices.Reverse(summaries)
	return summaries, nil
}

func batchCheckFailure(attempt merge.BatchAttempt) string {
	var reasons []string
	for _, row := range attempt.Checks {
		if row.Result == domain.VerificationFail {
			reasons = append(reasons, row.FailureReason())
		}
	}
	return strings.Join(reasons, "; ")
}
