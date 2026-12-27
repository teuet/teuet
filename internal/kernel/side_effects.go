package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

func validSideEffectAction(action domain.SideEffectAction) bool {
	switch action {
	case domain.ActionPush, domain.ActionMerge, domain.ActionDeploy,
		domain.ActionPublish, domain.ActionDelete, domain.ActionMessage:
		return true
	default:
		return false
	}
}

// A held effect of these actions opens no authorization Ask yet, so it is refused up front (SPEC §4.10).
func unavailableWhenHeld(action domain.SideEffectAction) bool {
	return action != domain.ActionMerge && action != domain.ActionPush && action != domain.ActionDeploy
}

func (s *service) CheckSideEffect(ctx context.Context, actor domain.Principal, req CheckSideEffectRequest) (CheckSideEffectResult, error) {
	if actor != l0 && actor.Kind != domain.PrincipalHuman && !canSubmitRun(actor, req.RunID) {
		return CheckSideEffectResult{}, ErrForbidden
	}
	if !hasText(string(req.DossierID)) || !hasText(string(req.RunID)) || !hasText(req.Target) ||
		req.IntentRev <= 0 || req.LeaseEpoch <= 0 || !validSideEffectAction(req.Action) {
		return CheckSideEffectResult{}, invalid("side-effect check requires valid dossier, run, epoch, intent, action, and target")
	}
	expectedOpID := domain.SideEffectOpID(req.DossierID, req.IntentRev, req.Action, req.Target)
	if req.OpID == "" {
		req.OpID = expectedOpID
	} else if req.OpID != expectedOpID {
		return CheckSideEffectResult{}, invalid("side-effect op_id does not match canonical hash")
	}
	for _, class := range req.Uncertainties {
		if !class.Valid() {
			return CheckSideEffectResult{}, invalid("side-effect check declares an unknown uncertainty class")
		}
	}
	// Anything beyond a worker-branch push is fenced by the side-effect ledger.
	fenced := reversibilityOf(req.Action, req.Target) != domain.Reversible
	if req.Publish != nil {
		if actor.Kind != domain.PrincipalNode || req.Action != domain.ActionMerge {
			return CheckSideEffectResult{}, ErrForbidden
		}
		if req.Publish.CheckReplay != nil && (req.Publish.Batch != nil || !domain.ValidOID(req.Publish.TreeOID)) {
			return CheckSideEffectResult{}, invalid("single merge proof requires a publication tree")
		}
		if !domain.ValidOID(req.Publish.NewOID) || (req.Publish.TreeOID != "" && !domain.ValidOID(req.Publish.TreeOID)) ||
			(req.Publish.NotAppliedOID != "" && !domain.ValidOID(req.Publish.NotAppliedOID)) {
			return CheckSideEffectResult{}, invalid("a publication names valid commit and tree IDs")
		}
		// A disconnected node cannot release the writer while Git can still commit.
		if err := ctx.Err(); err != nil {
			return CheckSideEffectResult{}, err
		}
		ctx = context.WithoutCancel(ctx)
	}
	result, err := write(ctx, s, actor, func(c command) (CheckSideEffectResult, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		d, err := c.tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if req.Publish != nil && req.Publish.Batch != nil {
			return c.authorizeHeldBatch(run, req)
		}
		if run.Kind.In(domain.KindShadow, domain.KindAudit) || run.Role == domain.RunProposer {
			ev := c.event(domain.EventSideEffectFenceRejected, domain.EntitySideEffect, domain.ID(req.OpID), &req.DossierID)
			ev.Detail.RelatedIDs = []domain.ID{req.RunID}
			ev.Detail.ReasonCode = "read_only_run"
			if err := c.tx.AppendEvent(ctx, ev); err != nil {
				return CheckSideEffectResult{}, err
			}
			return CheckSideEffectResult{Allowed: false, Reason: "read_only_run"}, nil
		}
		if req.Action == domain.ActionMerge && run.Role != domain.RunMerge {
			return CheckSideEffectResult{}, ErrForbidden
		}
		var existing *domain.SideEffect
		if se, err := c.tx.SideEffect(ctx, req.OpID); err == nil {
			if se.DossierID != req.DossierID || se.IntentRev != req.IntentRev ||
				se.Action != req.Action || se.Target != req.Target {
				return CheckSideEffectResult{}, store.ErrConflict
			}
			existing = &se
		} else if !errors.Is(err, store.ErrNotFound) {
			return CheckSideEffectResult{}, err
		}
		if !ownsLease(run, req.LeaseEpoch, req.LeaseNonce) {
			se, err := c.persistSideEffectCheck(existing, d, run, req, fenced, staleLeaseEpoch, "", nil)
			return CheckSideEffectResult{SideEffect: se, Reason: staleLeaseEpoch}, err
		}
		if existing != nil {
			priorGrant := existing.Irreversible && existing.State == domain.SideEffectRequested && !sameSideEffectLease(*existing, run)
			if priorGrant {
				se, err := c.reconcileIrreversibleGrant(*existing)
				if err != nil {
					return CheckSideEffectResult{}, err
				}
				existing = &se
			}
			var reason string
			switch {
			case existing.State == domain.SideEffectCommitted:
				reason = "already_committed"
			case existing.State == domain.SideEffectOutcomeUnknown:
				reason = "outcome_unknown"
			case priorGrant && existing.State == domain.SideEffectRequested:
				reason = "grant_held"
			}
			if reason != "" {
				return CheckSideEffectResult{SideEffect: *existing, Reason: reason}, nil
			}
		}

		if req.Publish != nil && req.Publish.CheckReplay != nil {
			proof := req.Publish.CheckReplay
			matches, err := dispatch.DeliveryRuns(ctx, c.tx, d)
			if err != nil {
				return CheckSideEffectResult{}, err
			}
			basis, _, err := dispatch.VerifiedBasis(ctx, c.tx, d, matches)
			if err != nil {
				return CheckSideEffectResult{}, err
			}
			if basis.Tree == "" || proof.Checked != basis || !proof.ValidFor(req.Publish.OldOID) {
				return CheckSideEffectResult{}, invalid("publication replay does not match the delivery proof and target")
			}
		}
		if err := c.declareUncertainties(d, run, req); err != nil {
			return CheckSideEffectResult{}, err
		}
		var decision *domain.DecisionLog
		rejectReason, held, err := c.sideEffectGuardFailure(d, run, req, fenced, false, &decision)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if rejectReason == authorizationRequired && unavailableWhenHeld(req.Action) {
			// Commit the declared uncertainties, so a retry that omits them is still held.
			return CheckSideEffectResult{Reason: rejectReason}, nil
		}
		if rejectReason != "" {
			// The preliminary check reserves the operation but names no commit.
			// A denied final check can replace that reservation with a hold.
			se, err := c.persistSideEffectCheck(existing, d, run, req, fenced, rejectReason, held, decision)
			if err != nil {
				return CheckSideEffectResult{}, err
			}
			// Nobody is asked while the checks on the merged tree can still release the merge (reconcileDelivery).
			proving := req.Action == domain.ActionMerge && strings.Contains(held, defectHoldMark) && provableMerge(d)
			if rejectReason == authorizationRequired && req.Action != domain.ActionPush && !proving {
				question := mergeQuestion(req.Target, held)
				if req.Action == domain.ActionDeploy {
					question = operationQuestion(d, req.Target)
				}
				if err := c.openAuthorizationAsk(d, req.OpID, question); err != nil {
					return CheckSideEffectResult{}, err
				}
			}
			return CheckSideEffectResult{Allowed: false, SideEffect: se, Reason: rejectReason}, nil
		}

		if req.Publish != nil {
			// L0 only authorizes the protected merge; it performs no Git work. The
			// node that ran the merge applies the ref under its own permit fence and
			// records the committed outcome via RecordSideEffect (SPEC §4.10, §9.7).
			if err := c.authorizePublish(d, run, req); err != nil {
				if errors.Is(err, merge.ErrPushRejected) {
					reason := merge.ReasonTargetChanged
					if !errors.Is(err, merge.ErrTargetChanged) {
						reason, _ = domain.RedactText(err.Error())
					}
					if existing != nil && existing.State == domain.SideEffectRequested && sameSideEffectLease(*existing, run) {
						se, saveErr := c.saveSideEffectOutcome(*existing, domain.SideEffectFenceRejected, "", reason, false, nil)
						return CheckSideEffectResult{SideEffect: se, Reason: reason}, saveErr
					}
					se, saveErr := c.persistSideEffectCheck(existing, d, run, req, fenced, reason, "", decision)
					return CheckSideEffectResult{SideEffect: se, Reason: reason}, saveErr
				}
				return CheckSideEffectResult{}, err
			}
		}
		se, err := c.persistSideEffectCheck(existing, d, run, req, fenced, "", "", decision)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		result := CheckSideEffectResult{Allowed: true, SideEffect: se}
		if existing != nil && merge.IsExternal(se) {
			history, err := commentHistory(c.ctx, c.tx, d.ID, se.OpID)
			if err != nil {
				return CheckSideEffectResult{}, err
			}
			if _, answers := history.reported(); len(answers) > 0 {
				result.Answers = &answers
			}
		}
		return result, nil
	})
	if err == nil && result.Reason == authorizationRequired && unavailableWhenHeld(req.Action) {
		return CheckSideEffectResult{}, invalid(fmt.Sprintf("%s effects are not available yet: a held one cannot be put to a person, see docs/ROADMAP.md", req.Action))
	}
	return result, err
}

// prepareMergeLease records a policy hold against the queued merge and lets
// reconciliation schedule the proof or ask. A queued verifier can also be released
// here if its defect was repaired since the last reconciliation.
func (c command) prepareMergeLease(d domain.Dossier, run domain.Run, pools []domain.PoolSnapshot) (bool, error) {
	if run.Role == domain.RunVerifier {
		effects, err := c.tx.SideEffects(c.ctx, &d.ID)
		if err != nil {
			return false, err
		}
		for _, effect := range effects {
			if !awaitingSideEffectAuthorization(effect, d) || !strings.Contains(effect.HeldPredicate, defectHoldMark) {
				continue
			}
			matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
			if err != nil {
				return false, err
			}
			if !matches[effect.RunID] {
				continue
			}
			hold, changed, err := c.settleDefectHold(d, effect)
			if err != nil {
				return false, err
			}
			if !hold.over && hold.question != "" {
				if _, err := c.askForHeldMerge(d, effect, hold.question); err != nil {
					return false, err
				}
			}
			if changed {
				d, err := c.tx.Dossier(c.ctx, d.ID)
				if err != nil {
					return false, err
				}
				_, err = c.reconcileDelivery(d, pools)
				return true, err
			}
		}
		return false, nil
	}

	if len(d.RepoTargets) == 0 {
		return false, nil
	}
	repoID := d.RepoTargets[0].RepoID
	if len(d.RepoTargets) > 1 {
		landed, err := dispatch.Landed(c.ctx, c.tx, d)
		if err != nil {
			return false, err
		}
		for _, entry := range d.RepoTargets {
			repoID = entry.RepoID
			if _, done := landed[repoID]; !done {
				break
			}
		}
	}
	repo, err := c.tx.Repository(c.ctx, repoID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ref, err := dispatch.ProtectedRef(repo, d)
	if err != nil {
		return false, nil // the ordinary path reports an invalid target
	}
	target, err := dispatch.PublicationTarget(c.ctx, c.tx, d, repo, ref)
	if err != nil {
		return false, err
	}
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	var existing *domain.SideEffect
	if effect, err := c.tx.SideEffect(c.ctx, op); err == nil {
		if effect.State != domain.SideEffectFenceRejected {
			return false, nil // an existing grant or outcome belongs to the ordinary fence
		}
		existing = &effect
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	req := CheckSideEffectRequest{OpID: op, DossierID: d.ID, RunID: run.ID, IntentRev: run.IntentRev, Action: domain.ActionMerge, Target: target}
	var decision *domain.DecisionLog
	reason, predicate, err := c.sideEffectGuardFailure(d, run, req, true, false, &decision)
	if err != nil || reason != authorizationRequired {
		return false, err
	}
	origin, err := dispatch.MergeQueueOrigin(c.ctx, c.tx, d, run)
	if err != nil {
		return false, err
	}
	if err := c.revokeRun(run, authorizationRequired); err != nil {
		return false, err
	}
	// A proof renewed before leasing keeps the original queue place.
	if origin.ID != "" && origin.LeasedAt == nil {
		run = origin
	} else {
		run, err = c.tx.Run(c.ctx, run.ID)
		if err != nil {
			return false, err
		}
	}
	req.RunID, req.LeaseEpoch = run.ID, run.LeaseEpoch
	if _, err := c.persistSideEffectCheck(existing, d, run, req, true, reason, predicate, decision); err != nil {
		return false, err
	}
	if !strings.Contains(predicate, defectHoldMark) || !provableMerge(d) {
		return true, c.openAuthorizationAsk(d, op, mergeQuestion(target, predicate))
	}
	_, err = c.reconcileDelivery(d, pools)
	return true, err
}

// sideEffectGuardFailure reports why req is rejected, if at all. held is set only alongside
// authorizationRequired: the autonomy policy's held-predicate wait reason (SPEC §2.1, §9.10).
// When the policy function runs, its full decision is left in *decision for the caller to commit with the effect.
func (c command) sideEffectGuardFailure(d domain.Dossier, run domain.Run, req CheckSideEffectRequest, fenced, checkedBatch bool, decision **domain.DecisionLog) (reason, held string, err error) {
	switch {
	case run.EndedAt != nil:
		return "run_ended", "", nil
	case leaseExpired(run, c.at):
		return "lease_expired", "", nil
	case run.DossierID != nil && *run.DossierID != req.DossierID:
		return "run_dossier_mismatch", "", nil
	case run.DossierID == nil && (run.Role != domain.RunMerge || req.Action != domain.ActionMerge):
		return "run_dossier_mismatch", "", nil
	case run.DossierID != nil && run.IntentRev != req.IntentRev:
		return "stale_intent_rev", "", nil
	}
	switch d.State {
	case domain.DossierParked:
		return "dossier_parked", "", nil
	case domain.DossierCancelled:
		return "dossier_cancelled", "", nil
	case domain.DossierConfirmed:
		return "dossier_confirmed", "", nil
	}
	if req.Action == domain.ActionMerge && d.State != domain.DossierDelivered {
		return "delivery_not_ready", "", nil
	}
	if d.Intent.Rev != req.IntentRev {
		return "stale_intent_rev", "", nil
	}
	kr, err := c.tx.KeyResult(c.ctx, d.KRID)
	if err != nil {
		return "", "", err
	}
	if kr.Paused {
		return "shard_paused", "", nil
	}
	if fenced {
		open, err := dispatch.ItemDependencies(c.ctx, c.tx, d, d.DependsOn)
		if err != nil {
			return "", "", err
		}
		if len(open) > 0 {
			return "dependencies_unconfirmed", "", nil
		}
	}
	if run.Role != domain.RunMerge { // a merge or publication uses no model, so no cap holds it
		stopped, err := c.budgetStopped(d)
		if err != nil {
			return "", "", err
		}
		if stopped {
			return "dossier_cap_reached", "", nil
		}
	}
	if req.Action == domain.ActionMerge {
		review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
		if err != nil {
			return "", "", err
		}
		if d.Delivery == nil || !review.Cleared {
			return "delivery_review_not_cleared", "", nil
		}
		if run.LeaseEpoch != 0 && run.DossierID != nil && !review.Matches[run.ID] {
			return "stale_delivery", "", nil
		}
		if !checkedBatch {
			ready, err := dispatch.MutationAllowsMerge(c.ctx, c.tx, d)
			if err != nil {
				return "", "", err
			}
			if !ready {
				return "delivery_checks_not_cleared", "", nil
			}
		}
		if reason, err := c.invalidMergeTarget(d, req.Target); err != nil {
			return "", "", err
		} else if reason != "" {
			return reason, "", nil
		}
		if wait, err := c.earlierNotLanded(d, req.Target); err != nil || wait {
			return "earlier_repository_not_landed", "", err
		}
	}
	if fenced {
		effects, err := c.tx.SideEffects(c.ctx, &d.ID)
		if err != nil {
			return "", "", err
		}
		for _, se := range effects {
			if se.State == domain.SideEffectOutcomeUnknown {
				return "prior_outcome_unknown", "", nil
			}
			if se.OpID != req.OpID && (se.Irreversible && se.State == domain.SideEffectRequested || merge.ExternalOpen(se)) {
				return "prior_outcome_requested", "", nil
			}
		}
		logged, err := c.effectDisposition(d, req, checkedBatch)
		if err != nil {
			return "", "", err
		}
		*decision = &logged
		disposition := logged.Disposition
		reopenNeedsAuth := req.Action == domain.ActionPublish ||
			reversibilityOf(req.Action, req.Target) == domain.Irreversible ||
			merge.IsExternal(domain.SideEffect{Action: req.Action, Target: req.Target})
		if reopenNeedsAuth {
			if reauth, err := c.needsReauthOnNewRev(d); err != nil {
				return "", "", err
			} else if reauth {
				authorized, err := c.hasIrreversibleAuthorization(d, req.OpID)
				if err != nil {
					return "", "", err
				}
				if !authorized {
					return authorizationRequired, "human authorization recorded for the reopened revision", nil
				}
			}
		}
		if disposition.Kind == domain.DispositionHold {
			authorized, err := c.hasIrreversibleAuthorization(d, req.OpID)
			if err != nil {
				return "", "", err
			}
			if !authorized {
				auto, err := c.autoAuthorizeGreenMerge(d, req)
				if err != nil {
					return "", "", err
				}
				if !auto {
					return authorizationRequired, disposition.HeldPredicate, nil
				}
				logged.Facts.EvidenceRefs = append(logged.Facts.EvidenceRefs, autoWhenGreenEvidenceRef)
			}
		}
	}
	return "", "", nil
}

const (
	authorizationRequired    = domain.SideEffectAuthorizationRequired
	autoWhenGreenEvidenceRef = "authorization_prefs:protected_merge=auto_when_green"
)

// autoAuthorizeGreenMerge reports whether a held protected merge may proceed without an Ask because
// the dossier owner's authorization_prefs opted into auto_when_green (SPEC §9.10) and the delivery is
// green: every required probe check has passed on it and no open P0/P1 finding names the dossier.
// Anything else — a different or missing pref, a failing or unrecorded probe, or an open P0/P1
// finding — leaves the hold in place for the usual authorization Ask.
func (c command) autoAuthorizeGreenMerge(d domain.Dossier, req CheckSideEffectRequest) (bool, error) {
	if req.Action != domain.ActionMerge {
		return false, nil
	}
	member, err := c.tx.TeamMember(c.ctx, d.Owner)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !member.AutoWhenGreenMerge() {
		return false, nil
	}
	passed, err := c.probesAllPassed(d)
	if err != nil || !passed {
		return false, err
	}
	findings, err := c.tx.AuditFindings(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	for _, f := range findings {
		if f.State == domain.FindingOpen && (f.Severity == domain.SeverityP0 || f.Severity == domain.SeverityP1) {
			return false, nil
		}
	}
	return true, nil
}

func mergeQuestion(target, held string) string {
	question := fmt.Sprintf("Authorize the protected merge to %s?", target)
	if held != "" {
		question += " It waits for " + held
	}
	return question
}

func heldMergeQuestion(d domain.Dossier, se domain.SideEffect) string {
	question := mergeQuestion(se.Target, se.HeldPredicate)
	if provableMerge(d) {
		question += " These checks failed or cannot run."
	}
	return question
}

// askForHeldMerge keeps one question for this hold and updates it when proof has a specific blocker.
func (c command) askForHeldMerge(d domain.Dossier, se domain.SideEffect, question string) (domain.Dossier, error) {
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return d, err
	}
	for _, ask := range asks {
		if !isSideEffectAuthorizationAsk(ask, d.Owner, se.OpID) || (ask.State != domain.AskOpen && ask.State != domain.AskTimedOut) {
			continue
		}
		if ask.Question == question || question == heldMergeQuestion(d, se) {
			return d, nil
		}
		c.actor = l0
		ev := c.event(domain.EventHeldMergeChecked, domain.EntityAsk, ask.ID, &d.ID)
		ev.Detail.Changes, err = fieldChange(nil, "question", ask.Question, question)
		if err != nil {
			return d, err
		}
		ask.Question = question
		return d, c.tx.UpdateAsk(c.ctx, ask.State, ask, ev)
	}
	if err := c.openAuthorizationAsk(d, se.OpID, question); err != nil {
		return d, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

func operationQuestion(d domain.Dossier, place string) string {
	return fmt.Sprintf("Allow item %s (%q) to operate on %s once?", d.Handle.Handle, briefText(d.Intent.Goal), place)
}

func (c command) openAuthorizationAsk(d domain.Dossier, opID domain.Hash, question string) error {
	c.actor = l0
	_, err := c.openAsk(domain.Ask{
		Kind: domain.AskAuthorization, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: domain.AboutAuthorization.Key(string(opID)), Question: question,
		Options: []string{"approve", "deny"}, Deadline: c.at.Add(askDuration(domain.AskAuthorization)),
		TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: c.at,
	})
	return err
}

func (c command) hasIrreversibleAuthorization(d domain.Dossier, opID domain.Hash) (bool, error) {
	if c.actor.Kind == domain.PrincipalHuman {
		return true, nil
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	return approvedSideEffect(asks, d.Owner, opID), nil
}

func isSideEffectAuthorizationAsk(ask domain.Ask, owner domain.ID, opID domain.Hash) bool {
	return ask.Kind == domain.AskAuthorization && ask.Addressee == owner &&
		ask.RootCauseKey == domain.AboutAuthorization.Key(string(opID))
}

func approvedSideEffect(asks []domain.Ask, owner domain.ID, opID domain.Hash) bool {
	var latest time.Time
	approved := false
	for _, ask := range asks {
		if !isSideEffectAuthorizationAsk(ask, owner, opID) || ask.State != domain.AskAnswered ||
			ask.ClosedAt == nil || ask.ClosedAt.Before(latest) {
			continue
		}
		accept := ask.AnswerOption != nil && *ask.AnswerOption == "approve" && ask.AnswerVerdict == nil
		if ask.ClosedAt.After(latest) || !accept {
			latest = *ask.ClosedAt
			approved = accept
		}
	}
	return approved
}

// A verdict-only answer from an older kernel left the operation awaiting authorization.
func needsReplacementAuthorization(asks []domain.Ask, owner domain.ID, opID domain.Hash) bool {
	var latest *domain.Ask
	for _, ask := range asks {
		if isSideEffectAuthorizationAsk(ask, owner, opID) &&
			(latest == nil || ask.OpenedAt.After(latest.OpenedAt) || ask.OpenedAt.Equal(latest.OpenedAt) && ask.AnswerVerdict == nil) {
			latest = &ask
		}
	}
	return latest != nil && latest.State == domain.AskAnswered && latest.AnswerVerdict != nil
}

func awaitingSideEffectAuthorization(se domain.SideEffect, d domain.Dossier) bool {
	return se.Action == domain.ActionMerge && se.IntentRev == d.Intent.Rev &&
		se.State == domain.SideEffectFenceRejected && se.Reason == authorizationRequired
}

const staleLeaseEpoch = "stale_lease_epoch"

func ownsLease(run domain.Run, epoch int64, nonce string) bool {
	return run.LeaseEpoch == epoch && nonce != "" && run.LeaseNonceHash == dispatch.LeaseNonceHash(nonce)
}

func sameSideEffectLease(se domain.SideEffect, run domain.Run) bool {
	return se.RunID == run.ID && se.LeaseEpoch == run.LeaseEpoch && se.LeaseNonceHash == run.LeaseNonceHash
}

func (c command) persistSideEffectCheck(existing *domain.SideEffect, d domain.Dossier, run domain.Run, req CheckSideEffectRequest, fenced bool, reason, heldPredicate string, decision *domain.DecisionLog) (domain.SideEffect, error) {
	state := domain.SideEffectRequested
	kind := domain.EventSideEffectRequested
	pendingOID := ""
	if reason == "" && req.Publish != nil {
		pendingOID = req.Publish.NewOID
	}
	if reason != "" {
		state = domain.SideEffectFenceRejected
		kind = domain.EventSideEffectFenceRejected
		if reason == authorizationRequired && run.LeasedAt == nil && run.EndedAt != nil {
			kind = domain.EventSideEffectRequested // a policy hold with no publication attempt
		}
	} else if existing != nil && existing.State == domain.SideEffectRequested && sameSideEffectLease(*existing, run) && existing.Irreversible == fenced && (pendingOID == "" || existing.ResultRef == pendingOID) {
		return *existing, nil
	}
	ev := c.event(kind, domain.EntitySideEffect, domain.ID(req.OpID), &req.DossierID)
	ev.Detail.RelatedIDs = []domain.ID{req.RunID}
	ev.Detail.ReasonCode = reason
	ev.Detail.Decision = decision
	if reason == authorizationRequired && run.NodeID == "" && run.LeasedAt == nil && run.EndedAt != nil {
		ev.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
	}
	if reason == "" && req.Publish != nil && req.Publish.PublishTo != "" {
		var err error
		if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, dispatch.SideEffectPublishToField, "", req.Publish.PublishTo); err != nil {
			return domain.SideEffect{}, err
		}
	}

	if pendingOID != "" && req.Publish.Batch != nil && existing != nil && awaitingSideEffectAuthorization(*existing, d) {
		raw, err := json.Marshal(existing)
		if err != nil {
			return domain.SideEffect{}, err
		}
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: batchHoldField, Before: raw})
	}
	if pendingOID != "" && req.Publish.TreeOID != "" {
		raw, _ := json.Marshal([2]string{pendingOID, req.Publish.TreeOID})
		ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.PublishedTreeField, After: raw})
		if req.Publish.CheckReplay != nil {
			raw, _ := json.Marshal(req.Publish.CheckReplay)
			ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: domain.CheckReplayField, After: raw})
		}
	}

	// A local preliminary grant names no commit and cannot publish. Keep any
	// grant whose outcome may still arrive.
	unapplied := existing != nil && existing.State == domain.SideEffectRequested &&
		sameSideEffectLease(*existing, run) && strings.Contains(heldPredicate, defectHoldMark) &&
		(existing.ResultRef == "" && !merge.IsExternal(*existing) ||
			req.Publish != nil && (existing.ResultRef == "" || existing.ResultRef == req.Publish.NotAppliedOID))
	if existing != nil && state == domain.SideEffectFenceRejected && !unapplied &&
		(existing.State == domain.SideEffectRequested || existing.State == domain.SideEffectSubmitted || reason == staleLeaseEpoch) {
		return *existing, c.tx.AppendEvent(c.ctx, ev)
	}

	next := domain.SideEffect{
		OpID:          req.OpID,
		DossierID:     req.DossierID,
		RunID:         req.RunID,
		LeaseEpoch:    req.LeaseEpoch,
		IntentRev:     req.IntentRev,
		Action:        req.Action,
		Target:        req.Target,
		Irreversible:  fenced,
		State:         state,
		ResultRef:     pendingOID,
		Reason:        reason,
		HeldPredicate: heldPredicate,
		RequestedAt:   c.at,
		UpdatedAt:     c.at,
	}
	if state == domain.SideEffectRequested {
		next.LeaseNonceHash = run.LeaseNonceHash
		next.NodeID = run.NodeID
	}
	if existing == nil {
		return next, c.tx.InsertSideEffect(c.ctx, next, ev)
	}

	next.UpdatedAt = later(c.at, existing.UpdatedAt)
	next.RequestedAt = next.UpdatedAt
	if next.ResultRef == "" && merge.ExternalOpen(*existing) {
		next.ResultRef = existing.ResultRef
	}
	if state == domain.SideEffectFenceRejected {
		next.RequestedAt = existing.RequestedAt
	}
	if *existing == next {
		return next, c.tx.AppendEvent(c.ctx, ev)
	}
	return next, c.tx.UpdateSideEffect(c.ctx, existing.State, next, ev)
}

func (s *service) RecordSideEffect(ctx context.Context, actor domain.Principal, req RecordSideEffectRequest) (domain.SideEffect, error) {
	if (req.Comments != nil || len(req.CheckArtifacts) > 0) && actor.Kind != domain.PrincipalNode ||
		actor != l0 && actor.Kind != domain.PrincipalHuman && !canSubmitRun(actor, req.RunID) {
		return domain.SideEffect{}, ErrForbidden
	}
	if !validHash(req.OpID) || !hasText(string(req.RunID)) || req.LeaseEpoch <= 0 {
		return domain.SideEffect{}, invalid("side-effect outcome requires op_id, run ID, and positive lease epoch")
	}
	if req.State != domain.SideEffectCommitted && req.State != domain.SideEffectOutcomeUnknown && req.State != domain.SideEffectFenceRejected && req.State != domain.SideEffectSubmitted {
		return domain.SideEffect{}, invalid("side-effect outcome must be committed, submitted, outcome_unknown or fence_rejected")
	}
	return write(ctx, s, actor, func(c command) (domain.SideEffect, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return domain.SideEffect{}, err
		}
		if run.Kind.In(domain.KindShadow, domain.KindAudit) || run.Role == domain.RunProposer {
			return domain.SideEffect{}, ErrForbidden
		}
		if !ownsLease(run, req.LeaseEpoch, req.LeaseNonce) {
			return domain.SideEffect{}, ErrStaleEpoch
		}
		se, err := c.tx.SideEffect(ctx, req.OpID)
		if err != nil {
			return domain.SideEffect{}, err
		}
		if !sameSideEffectLease(se, run) {
			return domain.SideEffect{}, ErrStaleEpoch
		}
		if req.State == domain.SideEffectFenceRejected && (se.Action != domain.ActionMerge || run.Role != domain.RunMerge) ||
			req.State == domain.SideEffectSubmitted && !merge.IsExternal(se) {
			return domain.SideEffect{}, ErrForbidden
		}
		var artifacts []domain.Artifact
		if req.State == domain.SideEffectFenceRejected &&
			(merge.IsCombinedFailure(req.Reason) || merge.ParseCombinedTimeout(req.Reason) != nil) {
			for _, artifact := range req.CheckArtifacts {
				ref := "cas:sha256:" + string(artifact.SHA256)
				if !validHash(artifact.SHA256) || !strings.Contains(req.Reason, ref) {
					continue
				}
				if artifact.Type != domain.ArtifactAcceptanceReceipt || c.verifyCheckArtifact(artifact) != nil {
					req.Reason = strings.ReplaceAll(req.Reason, ref, "output could not be stored")
					continue
				}
				artifacts = append(artifacts, artifact)
			}
		}
		var tellTimeout func() error
		if timeout := merge.ParseCombinedTimeout(req.Reason); req.State == domain.SideEffectFenceRejected && timeout != nil {
			d, err := c.tx.Dossier(ctx, se.DossierID)
			if err != nil {
				return domain.SideEffect{}, err
			}
			previous, err := c.previousCombinedTimeout(d, se)
			if err != nil {
				return domain.SideEffect{}, err
			}
			hang := sharedTimedOutTests(previous, &timeout.Timeout)
			if len(hang) > 0 {
				failure := merge.CombinedFailure{Tip: timeout.Tip, Failures: []string{"Likely hung Go tests: " + strings.Join(hang, ", ")}}
				req.Reason = failure.Reason()
				if timeout.Check != "" {
					req.Reason += " " + timeout.Check
				}
			}
			tellTimeout = func() error {
				return c.tellScopedTimeout(d, previous, &timeout.Timeout, hang, "combined test")
			}
		}
		if se.State == req.State && se.ResultRef == req.ResultRef && (se.Reason == req.Reason || se.State == domain.SideEffectCommitted) {
			return se, nil
		}
		if se.State != domain.SideEffectRequested {
			return domain.SideEffect{}, store.ErrConflict
		}
		if run.EndedAt != nil || leaseExpired(run, c.at) {
			return domain.SideEffect{}, ErrStaleEpoch
		}
		if req.Comments != nil && merge.IsExternal(se) {
			d, err := c.tx.Dossier(ctx, se.DossierID)
			if err != nil {
				return domain.SideEffect{}, err
			}
			if _, err := c.recordComments(d, se, *req.Comments); err != nil {
				return domain.SideEffect{}, err
			}
		}
		if tellTimeout != nil {
			if err := tellTimeout(); err != nil {
				return domain.SideEffect{}, err
			}
		}
		for _, artifact := range artifacts {
			if err := c.recordReceiptArtifact(artifact, &se.DossierID); err != nil {
				return domain.SideEffect{}, err
			}
			if err := c.linkRunArtifact(se.DossierID, run.ID, run.IntentRev, artifact.SHA256); err != nil {
				return domain.SideEffect{}, err
			}
		}
		// The node applied the ref under its lease-scoped permit fence; L0 records the
		// outcome it reports rather than re-reading a checkout it may not have (SPEC §4.10).
		return c.saveSideEffectOutcome(se, req.State, req.ResultRef, req.Reason, req.Conflict, req.ConflictPaths)
	})
}

func (c command) saveSideEffectOutcome(se domain.SideEffect, state domain.SideEffectState, ref, reason string, conflict bool, conflictPaths []string, changes ...domain.FieldChange) (domain.SideEffect, error) {
	if merge.IsExternal(se) || strings.HasPrefix(reason, merge.ReasonRemoteRefused) {
		reason, _ = domain.RedactText(reason) // it can carry text from outside
	}
	next := se
	next.State = state
	next.ResultRef = ref
	if ref == "" {
		next.ResultRef = se.ResultRef // the reference of an external change outlives a call that learned nothing
	}
	next.Reason = reason
	next.UpdatedAt = later(c.at, se.RequestedAt)
	kind := domain.EventSideEffectCommitted
	switch state {
	case domain.SideEffectOutcomeUnknown:
		kind = domain.EventSideEffectOutcomeUnknown
	case domain.SideEffectFenceRejected:
		kind = domain.EventSideEffectFenceRejected
	case domain.SideEffectSubmitted:
		kind = domain.EventSideEffectSubmitted
	}
	ev := c.event(kind, domain.EntitySideEffect, domain.ID(next.OpID), &next.DossierID)
	ev.Detail.RelatedIDs = []domain.ID{se.RunID}
	ev.Detail.ReasonCode = reason
	ev.Detail.Changes = changes
	if err := c.tx.UpdateSideEffect(c.ctx, se.State, next, ev); err != nil {
		return domain.SideEffect{}, err
	}

	d, err := c.tx.Dossier(c.ctx, next.DossierID)
	if err != nil {
		return domain.SideEffect{}, err
	}
	if state == domain.SideEffectCommitted && next.Action == domain.ActionMerge {
		if err := c.recordPublishedBatchProbes(d, next); err != nil {
			return domain.SideEffect{}, err
		}
		if landed, err := dispatch.DeliveryLanded(c.ctx, c.tx, d); err != nil {
			return domain.SideEffect{}, err
		} else if landed {
			if err := c.reconcileDependents(d.ID); err != nil {
				return domain.SideEffect{}, err
			}
		}
	}
	// An unconfirmed speculative rejection (merge.ReasonSpeculativeRejected, Conflict false)
	// means the target moved out from under this candidate, not a proven content conflict:
	// the merge run that reported it is requeued, by dispatch.MergeRetryStopReason's own
	// carve-out and the run-completed handling in run.go, instead of being sent to a worker
	// for rework. Two things route straight to rework instead, with no streak threshold:
	// a conflict the runner's own in-run rebase could not resolve (merge.ReasonRebaseConflict),
	// and a speculative rejection the node already confirmed, by its own right-away recheck
	// against the current tip, still does not apply (Conflict true) -- dossier goal,
	// requirement 1. Everything else keeps the exponential backoff, the per-hour streak limit
	// staying as the only safety net for a race that never actually clears (requirement 2).
	if state == domain.SideEffectFenceRejected && next.Action == domain.ActionMerge &&
		(reason == merge.ReasonRebaseConflict || merge.IsCombinedFailure(reason) ||
			(reason == merge.ReasonSpeculativeRejected && conflict)) {
		d, err = c.reworkMergeConflict(d, next, conflictPaths)
		if err != nil {
			return domain.SideEffect{}, err
		}
	}
	// The external system turned down the delivery the item still offers.
	if merge.NeedsNewDelivery(next) && d.State == domain.DossierDelivered && next.IntentRev == d.Intent.Rev {
		matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
		if err == nil && matches[next.RunID] {
			d, err = c.reworkMergeConflict(d, next, nil)
		}
		if err != nil {
			return domain.SideEffect{}, err
		}
	}
	if state == domain.SideEffectOutcomeUnknown {
		if err := c.openOutcomeAsk(d, next); err != nil {
			return domain.SideEffect{}, err
		}
	}
	if err := c.touch(d); err != nil {
		return domain.SideEffect{}, err
	}
	return next, nil
}

// openOutcomeAsk asks the owner of a live item whether the unknown effect se happened.
func (c command) openOutcomeAsk(d domain.Dossier, se domain.SideEffect) error {
	asked := !domain.TerminalState(d.State)
	if merge.IsExternal(se) {
		asked = externalWanted(d, se)
	}
	if !asked {
		return nil
	}
	question := fmt.Sprintf("Side effect %s on %s has unknown outcome (%s); query target before retry", se.Action, se.Target, se.OpID)
	if cause, local := nodeCause(se.Reason); local {
		question = cause + " The item then goes on by itself."
	}
	_, err := c.openAsk(domain.Ask{
		Kind:           domain.AskIrreversibleRisk,
		Addressee:      d.Owner,
		DossierIDs:     []domain.ID{d.ID},
		RootCauseKey:   domain.AboutUnknownOutcome.Key(string(se.OpID)),
		Question:       question,
		Options:        []string{"resolved_committed", "resolved_not_applied", "park"},
		Deadline:       c.at.Add(askDuration(domain.AskIrreversibleRisk)),
		TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier:           domain.InboxP0,
		State:          domain.AskOpen,
		OpenedAt:       c.at,
	})
	return err
}

func (c command) reconcileIrreversibleGrant(se domain.SideEffect) (domain.SideEffect, error) {
	run, err := c.tx.Run(c.ctx, se.RunID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return se, err
	}
	if err == nil && run.EndedAt == nil && sameSideEffectLease(se, run) && !leaseExpired(run, c.at) {
		return se, nil
	}
	// Only the final fence request, which records the commit, lets a merge touch its target.
	if se.Action == domain.ActionMerge && !merge.IsExternal(se) && se.ResultRef == "" {
		return c.saveSideEffectOutcome(se, domain.SideEffectFenceRejected, "", "grant_owner_lost: nothing was published", false, nil)
	}
	// The grant owner is lost. L0 holds no checkout to inspect, so the outcome stays
	// undetermined until the node re-reports it or a human records it with
	// `side-effect resolve` (SPEC §4.10.4).
	return c.saveSideEffectOutcome(se, domain.SideEffectOutcomeUnknown, "", "grant_owner_lost: outcome undetermined", false, nil)
}

func (s *service) ResolveSideEffect(ctx context.Context, actor domain.Principal, req ResolveSideEffectRequest) (domain.SideEffect, error) {
	if actor != l0 && actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalNode {
		return domain.SideEffect{}, ErrForbidden
	}
	if !validHash(req.OpID) {
		return domain.SideEffect{}, invalid("resolve side effect requires a valid op_id")
	}
	pending := req.State == domain.SideEffectSubmitted || req.State == domain.SideEffectOutcomeUnknown
	if req.State != domain.SideEffectCommitted && req.State != domain.SideEffectFenceRejected && (!pending || actor.Kind != domain.PrincipalNode) {
		return domain.SideEffect{}, invalid("side-effect resolution must be committed or fence_rejected")
	}
	return write(ctx, s, actor, func(c command) (domain.SideEffect, error) {
		if actor.Kind == domain.PrincipalNode {
			se, err := c.tx.SideEffect(ctx, req.OpID)
			if err != nil {
				return domain.SideEffect{}, err
			}
			if merge.IsExternal(se) {
				return c.reportExternal(se, req)
			}
			repos, err := c.tx.Repositories(ctx)
			if err != nil {
				return domain.SideEffect{}, err
			}
			run, err := c.tx.Run(ctx, se.RunID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return domain.SideEffect{}, err
			}
			repo, _, shared := sharedGitRepo(ctx, c.tx, repos, se)
			landed := run.NodeID == actor.ID && landingUnrecorded(se)
			if !pending && (landed || shared && nodeServesRepo(ctx, c.tx, actor.ID, repo.ID)) {
				next, err := c.resolveSideEffect(req.OpID, req.State, req.ResultRef, req.Reason)
				if err != nil {
					return domain.SideEffect{}, err
				}
				if err := c.withdrawEffectAsks(next, domain.AboutUnknownOutcome); err != nil {
					return next, err
				}
				if d, err := c.tx.Dossier(ctx, next.DossierID); err == nil {
					if d, err = c.refreshWait(d); err == nil {
						if next.State == domain.SideEffectFenceRejected {
							_, err = c.reconcileDelivery(d, nil)
						} else {
							_, err = c.settle(d, "")
						}
					}
					if err != nil {
						return next, err
					}
				}
				return next, nil
			}
			if err != nil {
				return domain.SideEffect{}, err
			}
			if run.NodeID != actor.ID || pending {
				return domain.SideEffect{}, ErrForbidden
			}
		}
		next, err := c.resolveSideEffect(req.OpID, req.State, req.ResultRef, req.Reason)
		if err != nil {
			return domain.SideEffect{}, err
		}

		// Close any open outcome_unknown Ask now that external state has been resolved.
		if err := c.withdrawEffectAsks(next, domain.AboutUnknownOutcome); err != nil {
			return next, err
		}
		return next, c.settleResolvedMerge(next)
	})
}

// settleResolvedMerge follows the normal acceptance path after the outcome Ask is closed.
func (c command) settleResolvedMerge(se domain.SideEffect) error {
	if c.actor.Kind != domain.PrincipalHuman || se.Action != domain.ActionMerge ||
		se.State != domain.SideEffectCommitted || merge.IsExternal(se) ||
		!domain.ValidOID(se.ResultRef) {
		return nil
	}
	d, err := c.tx.Dossier(c.ctx, se.DossierID)
	if err != nil || d.Intent.Rev != se.IntentRev {
		return err
	}
	_, err = c.settle(d, "")
	return err
}

// resolveSideEffect applies a verified outcome to an irreversible side effect, the single
// mutation shared by `teuet side-effect resolve` and answering its matching outcome_unknown
// irreversible_risk Ask directly (N5; SPEC §4.10, §8.6). It does not close any Ask; callers
// that are not themselves answering one close the matching outcome_unknown Ask afterward.
// Only compared content confirms an external publication, so "it landed" sends a node to ask the
// publisher and settles nothing.
func (c command) resolveSideEffect(opID domain.Hash, state domain.SideEffectState, resultRef, reason string) (domain.SideEffect, error) {
	se, err := c.tx.SideEffect(c.ctx, opID)
	if err != nil {
		return domain.SideEffect{}, err
	}
	if c.actor.Kind == domain.PrincipalHuman {
		d, err := c.tx.Dossier(c.ctx, se.DossierID)
		if err != nil {
			return domain.SideEffect{}, err
		}
		if c.actor.ID != d.Owner {
			return domain.SideEffect{}, fmt.Errorf("%w: only the item owner %s can resolve this outcome", ErrForbidden, d.Owner)
		}
	}
	if se.State == state && se.ResultRef == resultRef && se.Reason == reason {
		return se, nil
	}
	if se.State == domain.SideEffectRequested && se.Irreversible {
		se, err = c.reconcileIrreversibleGrant(se)
		if err != nil {
			return domain.SideEffect{}, err
		}
		if se.State == domain.SideEffectCommitted && state == se.State && resultRef == se.ResultRef {
			return se, nil
		}
	}
	// A person can say that a merge landed without naming the commit. The commit is added later.
	named := landingUnrecorded(se) && state == domain.SideEffectCommitted && domain.ValidOID(resultRef)
	if se.State != domain.SideEffectOutcomeUnknown && !named {
		return domain.SideEffect{}, store.ErrConflict
	}
	next := se
	next.State = state
	next.ResultRef = cmp.Or(resultRef, se.ResultRef)
	next.Reason = reason
	if merge.IsExternal(se) && state == domain.SideEffectCommitted {
		next.State, next.ResultRef, next.Reason = domain.SideEffectSubmitted, se.ResultRef, merge.ReasonSaidCommitted
	}
	next.UpdatedAt = later(c.at, se.RequestedAt)

	kind := domain.EventSideEffectCommitted
	switch next.State {
	case domain.SideEffectFenceRejected:
		kind = domain.EventSideEffectFenceRejected
	case domain.SideEffectSubmitted:
		kind = domain.EventSideEffectSubmitted
	}
	ev := c.event(kind, domain.EntitySideEffect, domain.ID(next.OpID), &next.DossierID)
	ev.Detail.ReasonCode = reason
	if err := c.tx.UpdateSideEffect(c.ctx, se.State, next, ev); err != nil {
		return domain.SideEffect{}, err
	}
	return next, nil
}

// irreversibleAskResolution maps an answered irreversible_risk Ask's option to the
// side-effect outcome it resolves, so `ask answer` and `side-effect resolve` share one
// resolution path instead of the ask-only recording that silently skipped retry (N5).
func irreversibleAskResolution(ask domain.Ask, option string) (domain.Hash, domain.SideEffectState, bool) {
	topic, opID := ask.About()
	if ask.Kind != domain.AskIrreversibleRisk || topic != domain.AboutUnknownOutcome {
		return "", "", false
	}
	switch option {
	case "resolved_committed":
		return domain.Hash(opID), domain.SideEffectCommitted, true
	case "resolved_not_applied":
		return domain.Hash(opID), domain.SideEffectFenceRejected, true
	default:
		return "", "", false
	}
}

func (c command) recordReplayConflict(d domain.Dossier, run domain.Run, conflict ReplayConflict) error {
	if d.State != domain.DossierDelivered || d.Delivery == nil ||
		d.Delivery.ArtifactSHA256 != conflict.DeliverySHA256 {
		return store.ErrConflict
	}
	matches, err := dispatch.PinnedDeliveryRuns(c.ctx, c.tx, d)
	if err != nil {
		return err
	}
	if !matches[run.ID] {
		return store.ErrConflict
	}
	if provableMerge(d) && (conflict.RepoID == "" || conflict.RepoID == d.RepoTargets[0].RepoID) {
		effects, err := c.tx.SideEffects(c.ctx, &d.ID)
		if err != nil {
			return err
		}
		for _, se := range effects {
			if !matches[se.RunID] || !awaitingSideEffectAuthorization(se, d) || !strings.Contains(se.HeldPredicate, defectHoldMark) {
				continue
			}
			if err := c.withdrawEffectAsks(se, domain.AboutAuthorization); err != nil {
				return err
			}
			se.HeldPredicate = ""
			_, err := c.saveSideEffectOutcome(se, domain.SideEffectFenceRejected, conflict.BaseOID, merge.ReasonRebaseConflict, true, conflict.Paths)
			return err
		}
	}
	if conflict.RepoID == "" {
		return store.ErrConflict
	}
	d, err = c.reworkVerifierConflict(d, run, conflict)
	if err != nil {
		return err
	}
	return c.touch(d)
}

// reworkVerifierConflict applies the merge conflict policy to a current, unlanded delivery.
func (c command) reworkVerifierConflict(d domain.Dossier, run domain.Run, conflict ReplayConflict) (domain.Dossier, error) {
	matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	if !slices.ContainsFunc(d.RepoTargets, func(target domain.RepoTarget) bool { return target.RepoID == conflict.RepoID }) {
		return d, store.ErrConflict
	}
	if !dispatch.VerifierBeforeMerge(d) {
		deferred, _, err := dispatch.MergeVerification(c.ctx, c.tx, d)
		if err != nil {
			return d, err
		}
		if !deferred {
			return d, store.ErrConflict
		}
	}
	published, err := dispatch.PublishedSideEffects(c.ctx, c.tx, d, matches)
	if err != nil {
		return d, err
	}
	if _, landed := published[conflict.RepoID]; landed {
		return d, store.ErrConflict
	}
	repo, err := c.tx.Repository(c.ctx, conflict.RepoID)
	if err != nil {
		return d, err
	}
	ref, _ := dispatch.ItemBranch(repo, d)
	if !dispatch.ReplayBranch(repo, ref) {
		return d, store.ErrConflict
	}
	target, err := dispatch.PublicationTarget(c.ctx, c.tx, d, repo, ref)
	if err != nil {
		return d, err
	}
	return c.reworkMergeConflict(d, domain.SideEffect{
		RunID: run.ID, IntentRev: run.IntentRev, Action: domain.ActionMerge, Target: target,
		ResultRef: conflict.BaseOID, Reason: merge.ReasonRebaseConflict,
	}, conflict.Paths)
}

// reworkMergeConflict sends a delivery whose merge no longer applies back to work, so a conflict
// never idles in delivered. Rebase conflicts return to the worker with the conflict named up to
// the general rework limit, which then asks a person (SPEC §4.5, §4.9).
func (c command) reworkMergeConflict(d domain.Dossier, se domain.SideEffect, conflictPaths []string) (domain.Dossier, error) {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return d, nil
	}
	if merge.IsCombinedFailure(se.Reason) || merge.NeedsNewDelivery(se) {
		runs, err := c.tx.Runs(c.ctx, &d.ID)
		if err != nil {
			return d, err
		}
		if _, final := dispatch.Failures(domain.WakeCombinedFailure, d, runs); !final {
			return c.sendBack(d, se, conflictPaths)
		}
		if err := c.holdForMerge(d.ID, dispatch.MergeRetryLimit); err != nil {
			return d, err
		}
		return c.tx.Dossier(c.ctx, d.ID)
	}
	handled, err := c.handledSubjects(d.ID, domain.WakeMergeConflict)
	if err != nil || handled[se.RunID] != "" {
		return d, err
	}
	files := conflictFiles(d, conflictPaths)
	ev := ruleEvent{domain.WakeMergeConflict, se.RunID, "The delivery conflicts with main again: " + files}
	if _, final := dispatch.Failures(domain.WakeMergeConflict, d, nil); final {
		if d.State == domain.DossierDelivered {
			if d, err = c.setState(d, domain.DossierRunning, "merge_conflict"); err != nil {
				return d, err
			}
			if err = c.revokeRunsExcept(d.ID, "merge_conflict", se.RunID); err != nil {
				return d, err
			}
		}
		target := cmp.Or(se.Target, "the target branch")
		question := fmt.Sprintf("The delivery conflicts with %s. %s. Rebase onto the latest %s first. The rework budget is exhausted.", target, files, target)
		// The approach so far led to the delivery that conflicts; as in sendBack, the conflict replaces it.
		next := d
		next.Approach = redact(question)
		if d, err = c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "merge_conflict"}); err != nil {
			return d, err
		}
		if err := c.holdAtReworkCap(d, question); err != nil {
			return d, err
		}
		d, err = c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return d, err
		}
		return d, c.recordRule(d.ID, ev, ruleEscalated)
	}
	fc := domain.FailureOther
	d, err = c.appendAttempt(d, domain.Attempt{
		IntentRev:           d.Intent.Rev,
		Approach:            d.Approach,
		Verification:        domain.Verification{Result: domain.VerificationFail, EvidenceRefs: []string{}},
		FailureClass:        &fc,
		LearnedHypothesis:   ev.detail,
		CountsAgainstBudget: true,
		RouterStateVer:      dispatch.RouterStateVer,
		PolicyPackVer:       d.PolicyPackVer,
		DecidedBy:           l0,
	}, "merge_conflict")
	if err != nil {
		return d, err
	}
	d, err = c.sendBack(d, se, conflictPaths)
	if err != nil {
		return d, err
	}
	return d, c.recordRule(d.ID, ev, ruleReplayed)
}

// maxConflictPathRunes bounds each file name conflictFiles quotes.
const maxConflictPathRunes = 300

// conflictFiles says where a delivery conflicts: the files Git reported, or, when it reported
// none, the ones the item declared. Names are untrusted, so they are quoted and bounded.
func conflictFiles(d domain.Dossier, paths []string) string {
	source := "Git reports conflicts in "
	if len(paths) == 0 {
		source = "Git reported no conflicting file; the item declared "
		for _, target := range d.RepoTargets {
			paths = append(paths, target.PathsHint...)
		}
	}
	if len(paths) == 0 {
		return source + "none"
	}
	var names []string
	for _, path := range paths[:min(len(paths), merge.MaxConflictPaths)] {
		names = append(names, strconv.Quote(domain.Clip(path, maxConflictPathRunes)))
	}
	if len(paths) > merge.MaxConflictPaths {
		names = append(names, "and more")
	}
	return source + strings.Join(names, ", ")
}

// sendBack queues the worker run that adapts a delivery whose merge no longer applies, carrying
// the new base and the conflicting files.
func (c command) sendBack(d domain.Dossier, se domain.SideEffect, conflictPaths []string) (domain.Dossier, error) {
	external := merge.NeedsNewDelivery(se)
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	if d.State == domain.DossierDelivered {
		if d, err = c.setState(d, domain.DossierRunning, "merge_conflict"); err != nil {
			return d, err
		}
	}
	if err := c.revokeRunsExcept(d.ID, "merge_conflict", se.RunID); err != nil {
		return d, err
	}
	ev := c.event(domain.EventReworkDecided, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode = "merge_conflict"
	ev.Detail.RelatedIDs = []domain.ID{se.RunID}
	if review.Cleared && d.Delivery != nil && review.Matches[se.RunID] {
		ev.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
	}
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return d, err
	}
	base := se.ResultRef
	if base == "" {
		base = "the current target tip (unavailable)"
	}
	pools, err := c.currentPools()
	if err != nil {
		return d, err
	}
	prevCommit, err := c.previousDeliveryCommit(d, se)
	if err != nil {
		return d, err
	}
	if prevCommit == "" {
		prevCommit = "(previous delivery commit unavailable)"
	}
	// Short and self-contained on purpose: a rebase rework routes to the fleet's cheapest
	// routable model (LowestEffort below), so the brief must stand on its own as four
	// mechanical steps a small model can follow without re-deriving the change.
	finding := fmt.Sprintf(
		"Rebase-only rework, not a new attempt. Steps: "+
			"1) Rebase or cherry-pick the previous delivery commit %s onto %s (%s). "+
			"2) Resolve only the conflicts, keeping both sides' intent: your prior change and whatever "+
			"moved at %s; do not re-derive or redesign the change, and re-implement from scratch only if "+
			"the cherry-pick is impossible. 3) Run by name only the tests that cover the lines you resolved. 4) Commit the result.",
		prevCommit, base, conflictFiles(d, conflictPaths), base)
	// A mechanical rebase is cheap to run compared to the original attempt it is patching:
	// no new design or implementation decisions are needed (dossier goal).
	lowest := true
	if tip, failures, combined := merge.ParseCombinedFailure(se.Reason); combined {
		// A check failure on the candidate requires adaptation, so it keeps the item's normal tier.
		finding = fmt.Sprintf(
			"Combined failure, not a mechanical rebase. The previous delivery commit %s "+
				"failed checks on a candidate based on %s. "+
				"Failed checks: %s. "+
				"Rebase onto %s first, then repair. Adapt the change on the current main (%s): keep its intent, "+
				"and change the code, the tests or both so they work with what main now has. Then run the "+
				"failing tests by name and commit the result.",
			prevCommit, tip, strings.ReplaceAll(failures, "\n", " "), tip, base) + c.checkOutputTails(d.ID, se.RunID, failures)
		lowest = false
	}
	if external {
		handIn := "commit the result"
		if d.Bundled() && d.Delivery != nil {
			prevCommit, handIn = string(d.Delivery.ArtifactSHA256), "leave the result in the given directory"
		}
		finding, lowest = externalFinding(se, prevCommit)+" Then run by name the tests that cover your change and "+handIn+".", false
	}
	// The approach so far led to the delivery that is sent back; like a rejection, this replaces it.
	next := d
	next.Approach = finding
	if d, err = c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "merge_conflict"}); err != nil {
		return d, err
	}
	cause := domain.RunCauseConflict
	if !lowest && !external {
		cause = domain.RunCauseFailedCheck
	}
	req := dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Cause: cause, Provenance: domain.RunFromRework, Pools: pools,
		BriefOverride: finding,
		LowestEffort:  lowest,
	}
	if _, err := c.enqueueRun(&d, req); err != nil {
		return d, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// previousDeliveryCommit resolves the real git commit OID pinned by the previous delivery's
// commit artifact, so the rework brief names something the worker can actually cherry-pick.
// Delivery.ArtifactSHA256 is a content-hash artifact locator, not a git commit: for a single
// repository target the worker stored it with plugin.PutCommit, a CAS envelope wrapping the
// OID, so the OID is read back from the same immutable, content-addressed bytes (K2). It
// returns "" when the commit cannot be resolved (no CAS configured, no delivery yet, or the
// artifact is not a single-commit envelope), in which case the caller falls back to a locator.
// Of several repositories it is the commit for the one se publishes.
func (c command) previousDeliveryCommit(d domain.Dossier, se domain.SideEffect) (string, error) {
	if c.s.cfg.CAS == nil || d.Delivery == nil || d.Delivery.ArtifactSHA256 == "" {
		return "", nil
	}
	entry, _, err := publishedEntry(c.ctx, c.tx, d, se)
	if err != nil {
		return "", err
	}
	hash := entry.CommitSHA256
	artifact, err := c.tx.Artifact(c.ctx, hash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	if artifact.Type != domain.ArtifactCommit {
		return "", nil
	}
	content, err := c.s.cfg.CAS.Get(c.ctx, hash)
	if err != nil {
		return "", nil
	}
	oid, hasPrefix := strings.CutPrefix(string(content), "commit\x001\x00")
	oid, hasSuffix := strings.CutSuffix(oid, "\n")
	if !hasPrefix || !hasSuffix || !domain.ValidOID(oid) {
		return "", nil
	}
	return oid, nil
}
