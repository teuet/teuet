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
	"github.com/teuet/teuet/internal/genome"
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

func (s *service) CheckSideEffect(ctx context.Context, actor domain.Principal, req CheckSideEffectRequest) (CheckSideEffectResult, error) {
	if actor != l0 && !canSubmitRun(actor, req.RunID) {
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
		if !domain.ValidOID(req.Publish.NewOID) ||
			(req.Publish.NotAppliedOID != "" && !domain.ValidOID(req.Publish.NotAppliedOID)) {
			return CheckSideEffectResult{}, invalid("a publication names valid commit IDs")
		}
		// A disconnected node cannot release the writer while Git can still commit.
		if err := ctx.Err(); err != nil {
			return CheckSideEffectResult{}, err
		}
		ctx = context.WithoutCancel(ctx)
	}
	const unavailable = "unavailable_when_held"
	result, err := write(ctx, s, actor, func(c command) (CheckSideEffectResult, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		d, err := c.tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return CheckSideEffectResult{}, err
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
		publication := existing
		if req.Publish == nil && merge.IsExternal(domain.SideEffect{Action: req.Action, Target: req.Target}) {
			effects, err := c.tx.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
			if err != nil {
				return CheckSideEffectResult{}, err
			}
			for _, se := range effects {
				if se.Action == req.Action && se.Target == req.Target && se.OpID != req.OpID &&
					(merge.ExternalOpen(se) || se.State == domain.SideEffectRequested ||
						se.IntentRev == req.IntentRev && se.State == domain.SideEffectCommitted) {
					publication = &se
					break
				}
			}
		}
		if publication != nil {
			priorGrant := publication.Irreversible && publication.State == domain.SideEffectRequested && !sameSideEffectLease(*publication, run)
			if priorGrant {
				se, err := c.reconcileIrreversibleGrant(*publication)
				if err != nil {
					return CheckSideEffectResult{}, err
				}
				publication = &se
				if se.OpID == req.OpID {
					existing = publication
				}
			}
			if existing != nil && awaitingSideEffectAuthorization(*existing, d) &&
				(existing.HeldPredicate == breakerPredicate || strings.Contains(existing.HeldPredicate, defectHoldMark)) {
				asks, err := c.tx.Asks(ctx, &d.ID)
				if err != nil {
					return CheckSideEffectResult{}, err
				}
				if deniedSideEffect(asks, d.Owner, req.OpID) {
					return CheckSideEffectResult{SideEffect: *existing, Reason: authorizationRequired}, nil
				}
			}
			var reason string
			switch {
			case publication.State == domain.SideEffectCommitted:
				reason = "already_committed"
			case publication.State == domain.SideEffectOutcomeUnknown:
				reason = "outcome_unknown"
			case priorGrant && publication.State == domain.SideEffectRequested:
				reason = "grant_held"
			}
			if reason != "" {
				return CheckSideEffectResult{SideEffect: *publication, Reason: reason}, nil
			}
		}

		if err := c.declareUncertainties(d, run, req); err != nil {
			return CheckSideEffectResult{}, err
		}
		var decision *domain.DecisionLog
		publicationOp := req.OpID
		if publication != nil {
			publicationOp = publication.OpID
		}
		rejectReason, held, err := c.sideEffectGuardFailure(d, run, req, publicationOp, fenced, &decision)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if rejectReason == authorizationRequired && held != tolerancePredicate &&
			(req.Action == domain.ActionPublish || req.Action == domain.ActionDelete || req.Action == domain.ActionMessage) {
			// Commit the declared uncertainties, so a retry that omits them is still held.
			return CheckSideEffectResult{Reason: unavailable}, nil
		}
		if rejectReason != "" {
			// The preliminary check reserves the operation but names no commit.
			// A denied final check can replace that reservation with a hold.
			se, err := c.persistSideEffectCheck(existing, d, run, req, fenced, rejectReason, held, decision)
			if err != nil {
				return CheckSideEffectResult{}, err
			}
			if rejectReason == authorizationRequired && (req.Action != domain.ActionPush || held == tolerancePredicate) {
				question := authorizationQuestion(d, req.Action, req.Target, held, decision)
				if err := c.openAuthorizationAsk(d, req.OpID, question); err != nil {
					return CheckSideEffectResult{}, err
				}
			}
			return CheckSideEffectResult{Allowed: false, SideEffect: se, Reason: rejectReason}, nil
		}

		if req.Publish != nil {

			// L0 authorizes the merge. The node applies the Git update.
			// node that ran the merge applies the ref under the lease fence and
			// records the committed outcome via RecordSideEffect (SPEC §4.10, §9.7).
			if err := c.authorizePublish(d, run, req); err != nil {
				if errors.Is(err, merge.ErrPushRejected) {
					reason := merge.ReasonTargetChanged
					if !errors.Is(err, merge.ErrTargetChanged) {
						reason, _ = domain.RedactText(err.Error())
					}
					if existing != nil && existing.State == domain.SideEffectRequested && sameSideEffectLease(*existing, run) {
						se, saveErr := c.saveSideEffectOutcome(*existing, domain.SideEffectFenceRejected, "", reason, nil)
						return CheckSideEffectResult{SideEffect: se, Reason: reason}, saveErr
					}
					se, saveErr := c.persistSideEffectCheck(existing, d, run, req, fenced, reason, "", decision)
					return CheckSideEffectResult{SideEffect: se, Reason: reason}, saveErr
				}
				return CheckSideEffectResult{}, err
			}
		}
		// Authorization uses the current revision's key. Only the granted publication
		// uses the key under which the outside change was opened.
		req.OpID = publicationOp
		se, err := c.persistSideEffectCheck(publication, d, run, req, fenced, "", "", decision)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		result := CheckSideEffectResult{Allowed: true, SideEffect: se}
		if publication != nil && merge.IsExternal(se) {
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
	if err == nil && result.Reason == unavailable {
		return CheckSideEffectResult{}, invalid(fmt.Sprintf("%s effects are not available yet: a held one cannot be put to a person, see docs/ROADMAP.md", req.Action))
	}
	return result, err
}

func (c command) sideEffectGuardFailure(d domain.Dossier, run domain.Run, req CheckSideEffectRequest, publicationOp domain.Hash, fenced bool, decision **domain.DecisionLog) (reason, held string, err error) {
	switch {
	case run.EndedAt != nil:
		return "run_ended", "", nil
	case c.leaseExpired(run):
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
		progress, err := dispatch.DeliveryProgress(c.ctx, c.tx, d)
		if err != nil {
			return "", "", err
		}
		if run.LeaseEpoch != 0 && run.DossierID != nil && !progress.Matches[run.ID] {
			return "stale_delivery", "", nil
		}
		if hold, err := dispatch.LandingHold(c.ctx, c.tx, d, progress); err != nil || hold != "" {
			return hold, "", err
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
		effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
		if err != nil {
			return "", "", err
		}
		for _, se := range effects {
			if se.State == domain.SideEffectOutcomeUnknown {
				return "prior_outcome_unknown", "", nil
			}
			if se.OpID != publicationOp && (se.Irreversible && se.State == domain.SideEffectRequested || merge.ExternalOpen(se)) {
				return "prior_outcome_requested", "", nil
			}
		}
		logged, err := c.policyDisposition(d, req)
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
				return authorizationRequired, disposition.HeldPredicate, nil
			}
		}
	}
	return "", "", nil
}

const authorizationRequired = domain.SideEffectAuthorizationRequired

func mergeQuestion(target, held string) string {
	question := fmt.Sprintf("Authorize publication to %s?", target)
	if held != "" {
		question += " It waits for " + held
	}
	return question
}

func authorizationQuestion(d domain.Dossier, action domain.SideEffectAction, target, held string, decision *domain.DecisionLog) string {
	if held == tolerancePredicate {
		return fmt.Sprintf("Authorize %s on %s for %s? %s", action, target, questionItem(d), decision.Disposition.Reason)
	}
	if action == domain.ActionDeploy {
		return fmt.Sprintf("Allow a one-time operation on %s by %s?", target, questionItem(d))
	}
	return mergeQuestion(target, held)
}

func (c command) openAuthorizationAsk(d domain.Dossier, opID domain.Hash, question string) error {
	c.actor = l0
	_, err := c.openAsk(domain.Ask{
		Kind: domain.AskAuthorization, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: domain.AboutAuthorization.Key(string(opID)), Question: question,
		Options: []string{"approve", "deny"}, Deadline: c.at.Add(domain.AskAuthorization.DefaultDuration()),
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

func deniedSideEffect(asks []domain.Ask, owner domain.ID, opID domain.Hash) bool {
	return !approvedSideEffect(asks, owner, opID) && slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		return isSideEffectAuthorizationAsk(ask, owner, opID) && ask.State == domain.AskAnswered &&
			ask.AnswerOption != nil && *ask.AnswerOption == "deny"
	})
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

	if reason == "" && existing != nil && merge.ExternalOpen(*existing) && existing.IntentRev != req.IntentRev {
		var err error
		ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, previousPublicationField, (*domain.SideEffect)(nil), existing)
		if err != nil {
			return domain.SideEffect{}, err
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
	if req.Comments != nil && actor.Kind != domain.PrincipalNode ||
		actor != l0 && !canSubmitRun(actor, req.RunID) {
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
		if se.State == req.State && se.ResultRef == req.ResultRef && (se.Reason == req.Reason || se.State == domain.SideEffectCommitted) {
			return se, nil
		}
		if se.State != domain.SideEffectRequested {
			return domain.SideEffect{}, store.ErrConflict
		}
		if run.EndedAt != nil || c.leaseExpired(run) {
			return domain.SideEffect{}, ErrStaleEpoch
		}
		if merge.IsExternal(se) && (req.Comments != nil || req.ExternalRef != "") {
			d, err := c.tx.Dossier(ctx, se.DossierID)
			if err != nil {
				return domain.SideEffect{}, err
			}
			if req.ExternalRef != "" && se.ResultRef != "" && req.ExternalRef != se.ResultRef {
				message := fmt.Sprintf("Publisher returned external change %q instead of %q for item %s (op_id %s). The item now follows %q.",
					req.ExternalRef, se.ResultRef, d.ID, se.OpID, req.ExternalRef)
				message, _ = domain.RedactText(message)
				if err := c.tellExternal(d, se, "duplicate", message); err != nil {
					return domain.SideEffect{}, err
				}
			}
			if req.Comments != nil {
				if _, err := c.recordComments(d, se, *req.Comments); err != nil {
					return domain.SideEffect{}, err
				}
			}
		}
		if merge.IsExternal(se) && (req.CompareEarlier && (req.ResultRef == "" || req.ResultRef == se.ResultRef) || req.Reason == merge.ReasonPublishRefused) {
			before, err := c.previousPublication(se)
			if err != nil {
				return domain.SideEffect{}, err
			}
			if before != nil {
				// The publisher could not establish that the new delivery replaced the earlier one.
				// Keep the earlier publication's provenance so its landing is compared against it.
				ev := c.event(domain.EventSideEffectSubmitted, domain.EntitySideEffect, domain.ID(se.OpID), &se.DossierID)
				ev.Detail.RelatedIDs = []domain.ID{se.RunID, before.RunID}
				ev.Detail.ReasonCode = req.Reason
				before.UpdatedAt = later(c.at, se.UpdatedAt)
				return *before, c.tx.UpdateSideEffect(c.ctx, se.State, *before, ev)
			}
		}
		// The node applied the ref under its lease; L0 records the
		// outcome it reports rather than re-reading a checkout it may not have (SPEC §4.10).
		var changes []domain.FieldChange
		if base := req.GoLandingBase; domain.ValidOID(base) && se.Action == domain.ActionMerge &&
			req.State == domain.SideEffectCommitted && domain.ValidOID(req.ResultRef) {
			raw, _ := json.Marshal(base)
			changes = append(changes, domain.FieldChange{Field: batchGoLandingField, After: raw})
		}
		if count := req.Landing; count != nil && count.Height > 0 && count.Added > 0 && req.State == domain.SideEffectCommitted && domain.ValidOID(req.ResultRef) {
			repos, err := c.tx.Repositories(ctx)
			if err != nil {
				return domain.SideEffect{}, err
			}
			if repo, branch, ok := mergeSideEffectRepo(ctx, c.tx, repos, se); ok {
				raw, _ := json.Marshal(domain.LandingCount{RepoID: repo.ID, Branch: branch, Height: count.Height, Added: count.Added})
				changes = append(changes, domain.FieldChange{Field: domain.LandingCountField, After: raw})
			}
		}
		return c.saveSideEffectOutcome(se, req.State, req.ResultRef, req.Reason, req.ConflictPaths, changes...)
	})
}

func (c command) saveSideEffectOutcome(se domain.SideEffect, state domain.SideEffectState, ref, reason string, conflictPaths []string, changes ...domain.FieldChange) (domain.SideEffect, error) {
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
		if landed, err := dispatch.DeliveryLanded(c.ctx, c.tx, d); err != nil {
			return domain.SideEffect{}, err
		} else if landed {
			if err := c.resolveOperationalAlert(domain.AlertNotice, mergeRetryNotice(d), "merge_succeeded"); err != nil {
				return domain.SideEffect{}, err
			}
			if err := c.reconcileDependents(d.ID); err != nil {
				return domain.SideEffect{}, err
			}
		}
		if err := c.releaseScopedWaits(d, next); err != nil {
			return domain.SideEffect{}, err
		}
		if next.IntentRev > 1 || slices.ContainsFunc(changes, func(ch domain.FieldChange) bool { return ch.Field == batchGoLandingField }) {
			if err := c.sweepBatchSuite(); err != nil {
				return domain.SideEffect{}, err
			}
		}
	}
	if state == domain.SideEffectFenceRejected && next.Action == domain.ActionMerge && reason == merge.ReasonRebaseConflict {
		d, err = c.reworkMergeConflict(d, next, conflictPaths, publicationRework{})
		if err != nil {
			return domain.SideEffect{}, err
		}
	}
	if state == domain.SideEffectFenceRejected && next.Action == domain.ActionMerge && strings.HasPrefix(reason, merge.ReasonRemoteRefused) {
		detail := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(reason, merge.ReasonRemoteRefused), ":"))
		question := "The remote refused the push."
		if detail != "" {
			question = fmt.Sprintf("The remote refused the push: %s.", detail)
		}
		return next, c.holdForMerge(d, domain.AboutMergeRefused, question+" Fix the remote rights, branch protection, hook, or target, then retry.")
	}
	// The external system turned down the delivery the item still offers.
	if merge.NeedsNewDelivery(next) && d.State == domain.DossierDelivered && next.IntentRev == d.Intent.Rev {
		matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
		if err == nil && matches[next.RunID] {
			d, err = c.reworkMergeConflict(d, next, nil, publicationRework{})
		}
		if err != nil {
			return domain.SideEffect{}, err
		}
	}
	if err := c.touch(d); err != nil {
		return domain.SideEffect{}, err
	}
	return next, nil
}

// Give nodes time to read the target before asking the owner.
const outcomeGrace = 3 * time.Minute

func (c command) openOutcomeAsk(se domain.SideEffect) error {
	d, err := c.tx.Dossier(c.ctx, se.DossierID)
	if err != nil {
		return err
	}
	asked := !domain.TerminalState(d.State)
	if merge.IsExternal(se) {
		asked = externalKept(d)
	}
	if !asked {
		return nil
	}
	key := domain.AboutUnknownOutcome.Key(string(se.OpID))
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil || slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		// An owner who parked the item needs the question again on reactivation.
		return ask.RootCauseKey == key && ask.OpenedAt.After(se.UpdatedAt) &&
			(ask.State != domain.AskAnswered || d.State == domain.DossierParked)
	}) {
		return err
	}
	question := fmt.Sprintf("Side effect %s on %s has unknown outcome (%s); query target before retry", se.Action, se.Target, se.OpID)
	if se.Action == domain.ActionMerge && !merge.IsExternal(se) {
		question = fmt.Sprintf("The outcome of the merge on %s is unknown. The node will check the branch. Reporting it committed still requires that check.", se.Target)
	}
	if cause, local := nodeCause(se.Reason); local {
		question = cause + " The item then goes on by itself."
	}
	_, err = c.insertAsk(domain.Ask{
		Kind:           domain.AskIrreversibleRisk,
		Addressee:      d.Owner,
		DossierIDs:     []domain.ID{d.ID},
		RootCauseKey:   key,
		Question:       question,
		Options:        []string{"resolved_committed", "resolved_not_applied", "park"},
		Deadline:       c.at.Add(domain.AskIrreversibleRisk.DefaultDuration()),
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
	if err == nil && run.EndedAt == nil && sameSideEffectLease(se, run) && !c.leaseExpired(run) {
		return se, nil
	}
	// Only the final fence request, which records the commit, lets a merge touch its target.
	if se.Action == domain.ActionMerge && !merge.IsExternal(se) && se.ResultRef == "" {
		return c.saveSideEffectOutcome(se, domain.SideEffectFenceRejected, "", "grant_owner_lost: nothing was published", nil)
	}
	// L0 holds no checkout. A lost local publication needs the run's node to
	// inspect the branch, even when the owner reports a landing (SPEC §4.10.4).
	return c.saveSideEffectOutcome(se, domain.SideEffectOutcomeUnknown, "", "grant_owner_lost: outcome undetermined", nil)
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
		var observed domain.SideEffect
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
			canObserve := shared && nodeServesRepo(ctx, c.tx, actor.ID, repo.ID)
			if pending || run.NodeID != actor.ID && !canObserve {
				return domain.SideEffect{}, ErrForbidden
			}
			if se.Action == domain.ActionMerge {
				if req.RunID != se.RunID {
					return domain.SideEffect{}, ErrStaleEpoch
				}
				if req.State == domain.SideEffectCommitted && !domain.ValidOID(req.ResultRef) {
					return domain.SideEffect{}, invalid("the node must report the commit observed on the branch")
				}
				if landingUnrecorded(se) || canObserve {
					observed = se
				}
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
		if observed.OpID != "" {
			return next, c.finishMergeObservation(observed, next)
		}
		if next.State == domain.SideEffectSubmitted {
			d, err := c.tx.Dossier(ctx, next.DossierID)
			if err == nil {
				_, err = c.refreshWait(d)
			}
			return next, err
		}
		return next, c.settleResolvedMerge(next)
	})
}

func landingNotice(se domain.SideEffect) string {
	return noticeLocalMerge + ":" + string(se.RunID)
}

func (c command) finishMergeObservation(before, after domain.SideEffect) error {
	d, err := c.tx.Dossier(c.ctx, after.DossierID)
	if err != nil {
		return err
	}
	if before.Reason == merge.ReasonSaidCommitted {
		message := fmt.Sprintf("Node %s found commit %s on %s.", c.actor.ID, after.ResultRef, before.Target)
		if after.State == domain.SideEffectFenceRejected {
			message = fmt.Sprintf("Node %s found no landing mark or commit %s on %s. The merge was not applied.", c.actor.ID, before.ResultRef, before.Target)
		}
		if err := c.tell(landingNotice(before), d.Owner, message, d.ID); err != nil {
			return err
		}
	}
	d, err = c.refreshWait(d)
	if err != nil {
		return err
	}
	if after.State == domain.SideEffectFenceRejected {
		_, err = c.reconcileDelivery(d, nil)
	} else {
		_, err = c.settle(d, "", nil, false)
	}
	return err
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
	_, err = c.settle(d, "", nil, false)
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
	// Older records can have a committed merge with no recorded commit.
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
	if c.actor.Kind == domain.PrincipalHuman && state == domain.SideEffectCommitted && se.Action == domain.ActionMerge && !merge.IsExternal(se) {
		publishTo, err := dispatch.RecordedPublishTo(c.ctx, c.tx, se)
		if err != nil {
			return se, err
		}
		if publishTo == "" {
			// ResultRef is the permitted candidate. Only the run's node can establish where it landed.
			next.State, next.ResultRef, next.Reason = domain.SideEffectOutcomeUnknown, se.ResultRef, merge.ReasonSaidCommitted
			if err := c.tell(landingNotice(se), c.actor.ID, fmt.Sprintf("The landing on %s is unverified. Waiting for the node to check the branch.", se.Target), se.DossierID); err != nil {
				return se, err
			}
		}
	}
	next.UpdatedAt = later(c.at, se.RequestedAt)

	kind := domain.EventSideEffectCommitted
	switch next.State {
	case domain.SideEffectOutcomeUnknown:
		kind = domain.EventSideEffectOutcomeUnknown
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
	if next.Action == domain.ActionMerge && next.State == domain.SideEffectCommitted {
		d, err := c.tx.Dossier(c.ctx, next.DossierID)
		if err != nil {
			return next, err
		}
		return next, c.releaseScopedWaits(d, next)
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

// reworkMergeConflict sends a delivery whose merge no longer applies back to work, so a conflict
// never idles in delivered. Rebase conflicts return to the worker with the conflict named up to
// the conflict limit, which then asks a person (SPEC §4.2).
func (c command) reworkMergeConflict(d domain.Dossier, se domain.SideEffect, conflictPaths []string, outside publicationRework) (domain.Dossier, error) {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return d, nil
	}
	if merge.NeedsNewDelivery(se) || outside.brief != "" {
		runs, err := c.tx.Runs(c.ctx, &d.ID)
		if err != nil {
			return d, err
		}
		if _, final := dispatch.Failures(domain.WakeCombinedFailure, d, runs); !final && outside.hold == "" {
			return c.sendBack(d, se, conflictPaths, outside.brief)
		}
		if err := c.revokeRunsExcept(d.ID, "merge_conflict", se.RunID); err != nil {
			return d, err
		}
		d, err = c.setState(d, domain.DossierRunning, "merge_conflict")
		if err != nil {
			return d, err
		}
		question := "The external system rejected the delivery again. The rework budget is exhausted."
		if outside.brief != "" {
			question = cmp.Or(outside.hold, "Outside checks failed. The rework budget is exhausted.")
		}
		return d, c.holdAtReworkCap(d, question)
	}
	handled, err := c.handledSubjects(d.ID, domain.WakeMergeConflict)
	if err != nil || handled[se.RunID] != "" {
		return d, err
	}
	files := conflictFiles(d, conflictPaths)
	ev := ruleEvent{domain.WakeMergeConflict, se.RunID, files}
	var tip []domain.ID // unknown when the node could not read it
	if domain.ValidOID(se.ResultRef) {
		tip = append(tip, domain.ID(se.ResultRef))
	}
	if len(tip) == 0 || handled[tip[0]] == "" {
		if d, err = c.sendBack(d, se, conflictPaths, ""); err != nil {
			return d, err
		}
		return d, c.recordRule(d.ID, ev, ruleReplayed, tip...)
	}
	if d.State == domain.DossierDelivered {
		if d, err = c.setState(d, domain.DossierRunning, "merge_conflict"); err != nil {
			return d, err
		}
		if err = c.revokeRunsExcept(d.ID, "merge_conflict", se.RunID); err != nil {
			return d, err
		}
	}
	target := cmp.Or(se.Target, "the target branch")
	ev.detail = fmt.Sprintf("The delivery conflicts with %s again, on the same commit %s. %s. Rebase onto the latest %s first.", target, se.ResultRef, files, target)
	return c.holdConflict(d, ev)
}

// holdConflict leaves a conflict that is not mechanical to the supervisor.
func (c command) holdConflict(d domain.Dossier, ev ruleEvent) (domain.Dossier, error) {
	// The approach so far led to the delivery that conflicts; as in sendBack, the conflict replaces it.
	next := d
	next.Approach = redact(ev.detail)
	d, err := c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "merge_conflict"})
	if err != nil {
		return d, err
	}
	if err := c.holdForMerge(d, domain.AboutMergeConflict, ev.detail); err != nil {
		return d, err
	}
	if err := c.recordRule(d.ID, ev, ruleEscalated); err != nil {
		return d, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// conflictStandsLine is the line of a worker that found no way to keep both sides of a conflict.
const conflictStandsLine = "Rebase: cannot keep both sides"

// holdReportedConflict gives the supervisor the answer of a worker that ended without a commit
// because both sides of a conflict cannot be kept.
func (c command) holdReportedConflict(d domain.Dossier, run domain.Run, message string) (bool, error) {
	answer, reported := conflictStands(message)
	if !reported {
		return false, nil
	}
	_, err := c.holdConflict(d, ruleEvent{domain.WakeMergeConflict, run.ID,
		"The worker cannot keep both sides of the merge conflict: " + cmp.Or(briefText(answer), "no reason given") + ". Which side stands?"})
	return true, err
}

// conflictStands reads the answer in the error of a run without a commit. With several repositories
// the answers of the other parts can follow the line.
func conflictStands(message string) (answer string, reported bool) {
	message, clean := strings.CutPrefix(message, domain.NoCommitMessage+": ")
	message, _, _ = strings.Cut(message, "\nCompared tip ")
	lines := strings.Split(message, "\n")
	rest := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return strings.TrimSpace(line) == conflictStandsLine })
	return strings.Join(rest, "\n"), clean && len(rest) < len(lines)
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
func (c command) sendBack(d domain.Dossier, se domain.SideEffect, conflictPaths []string, checkBrief string) (domain.Dossier, error) {
	external := merge.NeedsNewDelivery(se) || checkBrief != ""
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
	// routable model (LowestEffort below), so the brief must stand on its own as three
	// mechanical steps a small model can follow without re-deriving the change.
	finding := fmt.Sprintf(
		"Rebase-only rework, not a new attempt. Steps: "+
			"1) Rebase or cherry-pick the previous delivery commit %s onto %s (%s). "+
			"2) Resolve only the conflicts, keeping both sides' intent: your prior change and whatever "+
			"moved at %s; do not re-derive or redesign the change, and re-implement from scratch only if "+
			"the cherry-pick is impossible. If both sides cannot be kept, undo your edits, make no commit, say why "+
			"and end with one standalone final line: "+conflictStandsLine+". 3) Run by name only the tests that cover the lines you resolved while working. "+
			genome.WorkerFinalChecks,
		prevCommit, base, conflictFiles(d, conflictPaths), base)
	// A mechanical rebase is cheap to run compared to the original attempt it is patching:
	// no new design or implementation decisions are needed (dossier goal).
	lowest, cause := true, domain.RunCauseConflict
	if external {
		if d.Bundled() && d.Delivery != nil {
			prevCommit = string(d.Delivery.ArtifactSHA256)
		}
		finding, lowest = cmp.Or(checkBrief, externalFinding(se, prevCommit))+" Then run by name the tests that cover your change.", false
		cause = domain.RunCauseRejected
	}
	// The approach so far led to the delivery that is sent back; like a rejection, this replaces it.
	next := d
	next.Approach = finding
	if checkBrief != "" {
		next.Approach = "Correct the delivery after the outside check failures and keep its intent."
	}
	if d, err = c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "merge_conflict"}); err != nil {
		return d, err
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
