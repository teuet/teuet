package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) ReopenDossier(ctx context.Context, actor domain.Principal, req ReopenRequest) (domain.Dossier, error) {
	if actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3 {
		return domain.Dossier{}, ErrForbidden
	}
	if !hasText(string(req.DossierID)) {
		return domain.Dossier{}, invalid("reopen requires a dossier ID")
	}
	reason, evidence, err := validateReopenInputs(req.Reason, req.Evidence)
	if err != nil {
		return domain.Dossier{}, err
	}
	return write(ctx, s, actor, func(c command) (domain.Dossier, error) {
		d, err := c.tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.requireCanReopen(d); err != nil {
			return domain.Dossier{}, err
		}
		return c.reopen(d, reason, evidence, nil)
	})
}

func (s *service) CloseAsRight(ctx context.Context, actor domain.Principal, req CloseAsRightRequest) (domain.Dossier, error) {
	if actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3 {
		return domain.Dossier{}, ErrForbidden
	}
	if !hasText(string(req.DossierID)) {
		return domain.Dossier{}, invalid("close requires a dossier ID")
	}
	reason, evidence, err := validateReopenInputs(req.Reason, req.Evidence)
	if err != nil {
		return domain.Dossier{}, err
	}
	return write(ctx, s, actor, func(c command) (domain.Dossier, error) {
		d, err := c.tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.requireCanReopen(d); err != nil {
			return domain.Dossier{}, err
		}
		return c.closeAsRight(d, reason, evidence, "")
	})
}

func validateReopenInputs(rawReason string, rawEvidence []string) (string, []string, error) {
	reason := strings.TrimSpace(rawReason)
	if reason == "" {
		return "", nil, invalid("reopen requires a reason")
	}
	var evidence []string
	for _, item := range rawEvidence {
		if trimmed := strings.TrimSpace(item); trimmed != "" && !slices.Contains(evidence, trimmed) {
			evidence = append(evidence, trimmed)
		}
	}
	if len(evidence) == 0 {
		return "", nil, invalid("reopen requires evidence")
	}
	return reason, evidence, nil
}

// requireCanReopen allows a person who may decide on the item (its owner or their deputy),
// the supervisor (L3) of its owner, and L0. Never L2 or a worker (SPEC §3.2).
func (c command) requireCanReopen(d domain.Dossier) error {
	if c.actor == l0 || canPlan(c.actor) && c.actor.ID == d.Owner {
		return nil
	}
	if c.actor.Kind == domain.PrincipalHuman {
		member, err := c.tx.TeamMember(c.ctx, d.Owner)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && member.DeputyID != nil && *member.DeputyID == c.actor.ID {
			return nil
		}
	}
	return ErrForbidden
}

// reopen moves a confirmed item back to running on a new intent revision with the same goal and
// checks. Earlier deliveries, verdicts, merges, and attempts stay readable on their revisions.
func (c command) reopen(d domain.Dossier, reason string, evidence []string, sampleID *domain.ID) (domain.Dossier, error) {
	return c.reopenWithCode(d, reason, evidence, sampleID, "reopened")
}

func (c command) reopenWithCode(d domain.Dossier, reason string, evidence []string, sampleID *domain.ID, code string) (domain.Dossier, error) {
	if d.State == domain.DossierCancelled {
		return domain.Dossier{}, invalid("cancelled item cannot be reopened")
	}
	if d.State != domain.DossierConfirmed {
		return domain.Dossier{}, invalid("only a confirmed item can be reopened")
	}
	reason, evidence, err := validateReopenInputs(reason, evidence)
	if err != nil {
		return domain.Dossier{}, err
	}
	next := d
	next.Intent.Rev = d.Intent.Rev + 1
	next.State = domain.DossierRunning
	next.WaitingOn = domain.WaitNone
	next.ConfirmedAt = nil
	next.ConfirmBasis = nil
	next.Approach = ""

	detail := domain.EventDetail{ReasonCode: code, BlindSampleID: sampleID}
	if detail.Changes, err = fieldChange[any](detail.Changes, "reason", nil, reason); err != nil {
		return domain.Dossier{}, err
	}
	if detail.Changes, err = fieldChange[any](detail.Changes, "evidence", nil, evidence); err != nil {
		return domain.Dossier{}, err
	}
	saved, err := c.save(d, next, domain.EventDossierReopened, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	// A queued check of the earlier revision can no longer start.
	if err := c.revokeQueuedSampleReview(d.ID, "reopened"); err != nil {
		return domain.Dossier{}, err
	}
	provenance := domain.RunFromRework
	if slices.ContainsFunc(evidence, func(ref string) bool { return strings.HasPrefix(ref, findingRef) }) {
		provenance = domain.RunFromAudit
	}
	if _, err := c.tryEnqueue(saved, domain.RunWorker, nil, provenance, nil); err != nil {
		return domain.Dossier{}, err
	}
	return c.tx.Dossier(c.ctx, saved.ID)
}

// closeAsRight closes a reopened item again as it was when evidence proves the prior result was
// right. Nothing is changed, and any blind sample that caused the reopening is marked wrongly_judged.
func (c command) closeAsRight(d domain.Dossier, reason string, evidence []string, keepRun domain.ID) (domain.Dossier, error) {
	if domain.TerminalState(d.State) {
		return domain.Dossier{}, invalid("terminal item cannot be closed as right")
	}
	reopenRow, ok, err := c.currentReopenEvent(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	if !ok {
		return domain.Dossier{}, invalid("only a reopened item can be closed as right")
	}
	if d.Delivery != nil && d.Delivery.IntentRev >= d.Intent.Rev {
		return domain.Dossier{}, invalid("item already has a new delivery on this revision")
	}
	reason, evidence, err = validateReopenInputs(reason, evidence)
	if err != nil {
		return domain.Dossier{}, err
	}
	if keepRun != "" {
		if err := c.revokeRunsExcept(d.ID, "closed_as_right", keepRun); err != nil {
			return domain.Dossier{}, err
		}
	} else {
		if err := c.revokeRuns(d.ID, "closed_as_right"); err != nil {
			return domain.Dossier{}, err
		}
	}
	if err := c.closeHoldAsks(d.ID, nil); err != nil {
		return domain.Dossier{}, err
	}
	basis := priorConfirmBasis(reopenRow)
	next := d
	next.State = domain.DossierConfirmed
	next.WaitingOn = domain.WaitNone
	next.ConfirmedAt = &c.at
	next.ConfirmBasis = &basis

	detail := domain.EventDetail{ReasonCode: "closed_as_right", BlindSampleID: reopenRow.Detail.BlindSampleID}
	if detail.Changes, err = fieldChange[any](detail.Changes, "reason", nil, reason); err != nil {
		return domain.Dossier{}, err
	}
	if detail.Changes, err = fieldChange[any](detail.Changes, "evidence", nil, evidence); err != nil {
		return domain.Dossier{}, err
	}
	saved, err := c.save(d, next, domain.EventDossierStateChanged, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	if reopenRow.Detail.BlindSampleID != nil {
		if err := c.markSampleWronglyJudged(*reopenRow.Detail.BlindSampleID, d.ID); err != nil {
			return domain.Dossier{}, err
		}
	}
	return saved, c.reconcileDependents(saved.ID)
}

func (c command) markSampleWronglyJudged(sampleID, dossierID domain.ID) error {
	sample, err := c.tx.BlindSample(c.ctx, sampleID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if sample.State == domain.BlindSampleMissedDrift {
		updated := sample
		updated.State = domain.BlindSampleWronglyJudged
		ev := c.event(domain.EventBlindSampleReviewed, domain.EntityBlindSample, sample.ID, &dossierID)
		ev.Detail.BlindSampleID = &sample.ID
		ev.Detail.ReasonCode = string(domain.BlindSampleWronglyJudged)
		if sample.MissedCategory != nil {
			ev.Detail.AuditCategory = *sample.MissedCategory
		}
		if err := c.tx.UpdateBlindSample(c.ctx, domain.BlindSampleMissedDrift, updated, ev); err != nil {
			return err
		}
	}
	findings, err := c.tx.AuditFindings(c.ctx, &dossierID)
	if err != nil {
		return err
	}
	ref := "blind_sample:" + string(sampleID)
	for _, f := range findings {
		if f.Undecided() && slices.Contains(f.EvidenceRefs, ref) {
			updated := f
			updated.State = domain.FindingDismissed
			decider := l0
			updated.DecisionBy = &decider
			updated.DecidedAt = &c.at
			ev := c.event(domain.EventFindingDismissed, domain.EntityFinding, f.ID, &dossierID)
			ev.Detail.ReasonCode = "closed_as_right"
			ev.Detail.BlindSampleID = &sampleID
			if err := c.tx.UpdateAuditFinding(c.ctx, f.State, updated, ev); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c command) currentReopenEvent(d domain.Dossier) (domain.AuditRow, bool, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierReopened}})
	if err != nil {
		return domain.AuditRow{}, false, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		for _, ch := range rows[i].Detail.Changes {
			if ch.Field != "intent" {
				continue
			}
			var after domain.Intent
			if json.Unmarshal(ch.After, &after) == nil && after.Rev == d.Intent.Rev {
				return rows[i], true, nil
			}
		}
	}
	return domain.AuditRow{}, false, nil
}

func (c command) wasReopened(id domain.ID) (bool, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{domain.EventDossierReopened}})
	return len(rows) > 0, err
}

// needsReauthOnNewRev reports whether d is on a new revision opened after a confirmation
// or a prior landing, so external publications, deployments, and operations require a new
// authorization for the new revision's operation ID.
func (c command) needsReauthOnNewRev(d domain.Dossier) (bool, error) {
	if d.Intent.Rev <= 1 {
		return false, nil
	}
	if reopened, err := c.wasReopened(d.ID); err != nil || reopened {
		return reopened, err
	}
	effects, err := c.tx.SideEffects(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	for _, se := range effects {
		if se.State == domain.SideEffectCommitted && se.IntentRev < d.Intent.Rev {
			return true, nil
		}
	}
	return false, nil
}

func (c command) deliveryLandedCompletely(d domain.Dossier) (bool, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || (!d.HasMerge() && d.Operation() == "") {
		return false, nil
	}
	_, published, err := dispatch.DeliveryProgress(c.ctx, c.tx, d)
	return published, err
}

func postMergeFinding(regressions []postMergeRegression) (string, []string) {
	checks := make([]string, 0, len(regressions))
	evidence := make([]string, 0, len(regressions)*2)
	for _, reg := range regressions {
		checks = append(checks, string(reg.CheckID))
		evidence = append(evidence, "check:"+string(reg.CheckID), "probe:"+string(reg.ProbeID))
	}
	return fmt.Sprintf("Required check %s failed again after the merge", strings.Join(checks, ", ")), evidence
}

// advanceLandedRound opens a new intent revision with the same goal and checks when L2
// answers patch or redesign on an unconfirmed item whose delivery has landed completely.
func (c command) advanceLandedRound(d, next domain.Dossier, runID domain.ID, brief string) (domain.Dossier, error) {
	acc, err := c.acceptance(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	var reason string
	var evidence []string
	if len(acc.regressions) > 0 {
		reason, evidence = postMergeFinding(acc.regressions)
	} else {
		reason = strings.TrimSpace(brief)
		if reason == "" {
			reason = "Post-merge regression after landing"
		}
		evidence = []string{"run:" + string(runID)}
	}
	next.Intent.Rev = d.Intent.Rev + 1
	next.State = domain.DossierRunning
	next.WaitingOn = domain.WaitNone

	detail := domain.EventDetail{ReasonCode: domain.PostMergeReworkCode, RelatedIDs: []domain.ID{runID}}
	if detail.Changes, err = fieldChange[any](detail.Changes, "reason", nil, reason); err != nil {
		return domain.Dossier{}, err
	}
	if detail.Changes, err = fieldChange[any](detail.Changes, "evidence", nil, evidence); err != nil {
		return domain.Dossier{}, err
	}
	saved, err := c.save(d, next, domain.EventIntentRevised, detail)
	if err != nil {
		return domain.Dossier{}, err
	}
	if _, err := c.tryEnqueue(saved, domain.RunWorker, nil, domain.RunFromRework, nil); err != nil {
		return domain.Dossier{}, err
	}
	return c.tx.Dossier(c.ctx, saved.ID)
}

func priorConfirmBasis(row domain.AuditRow) domain.ConfirmBasis {
	for _, ch := range row.Detail.Changes {
		if ch.Field != "confirm_basis" {
			continue
		}
		var basis domain.ConfirmBasis
		if json.Unmarshal(ch.Before, &basis) == nil && basis != "" {
			return basis
		}
	}
	return domain.ConfirmHuman
}

// sampleStillOnTarget reports whether a blind-sample review says the present target still has the error.
func sampleStillOnTarget(r *ReviewDisposition) bool {
	if r == nil {
		return false
	}
	if r.StillOnTarget != nil {
		return *r.StillOnTarget
	}
	for _, line := range strings.Split(r.Reason, "\n") {
		if strings.EqualFold(strings.TrimSpace(line), "Target-Still-Has-Error: yes") {
			return true
		}
	}
	return false
}

// reopenForPostMergeFailure reopens a confirmed item when a required check fails twice after merge.
func (c command) reopenForPostMergeFailure(d domain.Dossier) (domain.Dossier, error) {
	if d.State != domain.DossierConfirmed || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return d, nil
	}
	acc, err := c.acceptance(d)
	if err != nil {
		return d, err
	}
	if len(acc.retryChecks) > 0 {
		return d, c.scheduleProbeRetry(d)
	}
	if len(acc.regressions) == 0 {
		return d, nil
	}
	reason, evidence := postMergeFinding(acc.regressions)
	prev := c.actor
	c.actor = l0
	defer func() { c.actor = prev }()
	return c.reopen(d, reason, evidence, nil)
}
