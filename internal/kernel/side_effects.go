package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
		// A disconnected node cannot release the writer while Git can still commit.
		if err := ctx.Err(); err != nil {
			return CheckSideEffectResult{}, err
		}
		ctx = context.WithoutCancel(ctx)
	}
	return write(ctx, s, actor, func(c command) (CheckSideEffectResult, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		d, err := c.tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if run.ShadowProposalID != nil || run.Role == domain.RunAuditor || run.Role == domain.RunProposer {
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

		if err := c.declareUncertainties(d, run, req); err != nil {
			return CheckSideEffectResult{}, err
		}
		var decision *domain.DecisionLog
		rejectReason, held, err := c.sideEffectGuardFailure(d, run, req, fenced, &decision)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if rejectReason != "" {
			se, err := c.persistSideEffectCheck(existing, d, run, req, fenced, rejectReason, held, decision)
			if err != nil {
				return CheckSideEffectResult{}, err
			}
			if req.Action == domain.ActionMerge && rejectReason == authorizationRequired {
				if err := c.openMergeAuthorizationAsk(d, req.OpID, req.Target); err != nil {
					return CheckSideEffectResult{}, err
				}
			}
			return CheckSideEffectResult{Allowed: false, SideEffect: se, Reason: rejectReason}, nil
		}

		// SPEC §4.4: auto-upgrade light dossier to standard when it requires an irreversible action.
		if fenced && d.Weight == domain.WeightLight {
			if _, err := c.upgradeWeight(d, "irreversible_side_effect"); err != nil {
				return CheckSideEffectResult{}, err
			}
		}

		se, err := c.persistSideEffectCheck(existing, d, run, req, fenced, "", "", decision)
		if err != nil {
			return CheckSideEffectResult{}, err
		}
		if req.Publish != nil {
			// L0 only authorizes the protected merge; it performs no Git work. The
			// node that ran the merge applies the ref under its own permit fence and
			// records the committed outcome via RecordSideEffect (SPEC §4.10, §9.7).
			if err := c.authorizePublish(d, run, req); err != nil {
				if errors.Is(err, merge.ErrPushRejected) {
					reason, _ := domain.RedactText(err.Error())
					se, saveErr := c.saveSideEffectOutcome(se, domain.SideEffectFenceRejected, "", reason, false)
					return CheckSideEffectResult{SideEffect: se, Reason: reason}, saveErr
				}
				return CheckSideEffectResult{}, err
			}
		}
		return CheckSideEffectResult{Allowed: true, SideEffect: se}, nil
	})
}

// sideEffectGuardFailure reports why req is rejected, if at all. held is set only alongside
// authorizationRequired: the autonomy policy's held-predicate wait reason (SPEC §2.1, §9.10).
// When the policy function runs, its full decision is left in *decision for the caller to commit with the effect.
func (c command) sideEffectGuardFailure(d domain.Dossier, run domain.Run, req CheckSideEffectRequest, fenced bool, decision **domain.DecisionLog) (reason, held string, err error) {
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
	conflicts, err := c.tx.Conflicts(c.ctx, &d.ID)
	if err != nil {
		return "", "", err
	}
	for _, conflict := range conflicts {
		if conflict.ResolvedAt == nil {
			return "open_steer_contest", "", nil
		}
	}
	kr, err := c.tx.KeyResult(c.ctx, d.KRID)
	if err != nil {
		return "", "", err
	}
	if kr.Paused {
		return "shard_paused", "", nil
	}
	if fenced {
		blocked, _, err := c.dependencyStatus(d.DependsOn)
		if err != nil {
			return "", "", err
		}
		if blocked {
			return "dependencies_unconfirmed", "", nil
		}
	}
	stopped, err := c.budgetStopped(d)
	if err != nil {
		return "", "", err
	}
	if stopped {
		return "dossier_cap_reached", "", nil
	}
	if req.Action == domain.ActionMerge {
		if reason, err := c.invalidMergeTarget(d, run, req.Target); err != nil {
			return "", "", err
		} else if reason != "" {
			return reason, "", nil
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
			if se.Irreversible && se.OpID != req.OpID && se.State == domain.SideEffectRequested {
				return "prior_outcome_requested", "", nil
			}
		}
		logged, err := c.policyDisposition(d, req)
		if err != nil {
			return "", "", err
		}
		*decision = &logged
		disposition := logged.Disposition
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
	sideEffectAuthorizationPrefix = "side_effect_authorization:"
	authorizationRequired         = domain.SideEffectAuthorizationRequired
	autoWhenGreenEvidenceRef      = "authorization_prefs:protected_merge=auto_when_green"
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

func (c command) openMergeAuthorizationAsk(d domain.Dossier, opID domain.Hash, target string) error {
	c.actor = l0
	_, err := c.openAsk(domain.Ask{
		Kind: domain.AskAuthorization, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: sideEffectAuthorizationPrefix + string(opID), Question: fmt.Sprintf("Authorize the protected merge to %s?", target),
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
		ask.RootCauseKey == sideEffectAuthorizationPrefix+string(opID)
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
	if reason != "" {
		state = domain.SideEffectFenceRejected
		kind = domain.EventSideEffectFenceRejected
	} else if existing != nil && existing.State == domain.SideEffectRequested && sameSideEffectLease(*existing, run) && existing.Irreversible == fenced {
		return *existing, nil
	}
	ev := c.event(kind, domain.EntitySideEffect, domain.ID(req.OpID), &req.DossierID)
	ev.Detail.RelatedIDs = []domain.ID{req.RunID}
	ev.Detail.ReasonCode = reason
	ev.Detail.Decision = decision

	// A denied check records the denial without erasing a grant whose outcome may still arrive.
	if existing != nil && state == domain.SideEffectFenceRejected && (existing.State == domain.SideEffectRequested || reason == staleLeaseEpoch) {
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
	if state == domain.SideEffectFenceRejected {
		next.RequestedAt = existing.RequestedAt
	}
	if *existing == next {
		return next, c.tx.AppendEvent(c.ctx, ev)
	}
	return next, c.tx.UpdateSideEffect(c.ctx, existing.State, next, ev)
}

func (s *service) RecordSideEffect(ctx context.Context, actor domain.Principal, req RecordSideEffectRequest) (domain.SideEffect, error) {
	if actor != l0 && actor.Kind != domain.PrincipalHuman && !canSubmitRun(actor, req.RunID) {
		return domain.SideEffect{}, ErrForbidden
	}
	if !validHash(req.OpID) || !hasText(string(req.RunID)) || req.LeaseEpoch <= 0 {
		return domain.SideEffect{}, invalid("side-effect outcome requires op_id, run ID, and positive lease epoch")
	}
	if req.State != domain.SideEffectCommitted && req.State != domain.SideEffectOutcomeUnknown && req.State != domain.SideEffectFenceRejected {
		return domain.SideEffect{}, invalid("side-effect outcome must be committed, outcome_unknown or fence_rejected")
	}
	return write(ctx, s, actor, func(c command) (domain.SideEffect, error) {
		run, err := c.submissionRun(req.RunID)
		if err != nil {
			return domain.SideEffect{}, err
		}
		if run.ShadowProposalID != nil || run.Role == domain.RunAuditor || run.Role == domain.RunProposer {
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
		if req.State == domain.SideEffectFenceRejected && (se.Action != domain.ActionMerge || run.Role != domain.RunMerge) {
			return domain.SideEffect{}, ErrForbidden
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
		// The node applied the ref under its lease-scoped permit fence; L0 records the
		// outcome it reports rather than re-reading a checkout it may not have (SPEC §4.10).
		return c.saveSideEffectOutcome(se, req.State, req.ResultRef, req.Reason, req.Conflict)
	})
}

func (c command) saveSideEffectOutcome(se domain.SideEffect, state domain.SideEffectState, ref, reason string, conflict bool, changes ...domain.FieldChange) (domain.SideEffect, error) {
	next := se
	next.State = state
	next.ResultRef = ref
	next.Reason = reason
	next.UpdatedAt = later(c.at, se.RequestedAt)
	kind := domain.EventSideEffectCommitted
	if state == domain.SideEffectOutcomeUnknown {
		kind = domain.EventSideEffectOutcomeUnknown
	} else if state == domain.SideEffectFenceRejected {
		kind = domain.EventSideEffectFenceRejected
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
		(reason == merge.ReasonRebaseConflict || (reason == merge.ReasonSpeculativeRejected && conflict)) {
		d, err = c.reworkMergeConflict(d, next)
		if err != nil {
			return domain.SideEffect{}, err
		}
	}
	if state == domain.SideEffectOutcomeUnknown && !domain.TerminalState(d.State) {
		ask := domain.Ask{
			Kind:           domain.AskIrreversibleRisk,
			Addressee:      d.Owner,
			DossierIDs:     []domain.ID{d.ID},
			RootCauseKey:   "outcome_unknown:" + string(next.OpID),
			Question:       fmt.Sprintf("Side effect %s on %s has unknown outcome (%s); query target before retry", next.Action, next.Target, next.OpID),
			Options:        []string{"resolved_committed", "resolved_not_applied", "park"},
			Deadline:       c.at.Add(askDuration(domain.AskIrreversibleRisk)),
			TimeoutDefault: domain.TimeoutKeepWaiting,
			Tier:           domain.InboxP0,
			State:          domain.AskOpen,
			OpenedAt:       c.at,
		}
		if _, err := c.openAsk(ask); err != nil {
			return domain.SideEffect{}, err
		}
	}
	if err := c.touch(d); err != nil {
		return domain.SideEffect{}, err
	}
	return next, nil
}

func (c command) reconcileIrreversibleGrant(se domain.SideEffect) (domain.SideEffect, error) {
	run, err := c.tx.Run(c.ctx, se.RunID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return se, err
	}
	if err == nil && run.EndedAt == nil && sameSideEffectLease(se, run) && !leaseExpired(run, c.at) {
		return se, nil
	}
	// The grant owner is lost. L0 holds no checkout to inspect, so the outcome stays
	// undetermined until the node re-reports it or a human records it with
	// `side-effect resolve` (SPEC §4.10.4).
	return c.saveSideEffectOutcome(se, domain.SideEffectOutcomeUnknown, "", "grant_owner_lost: outcome undetermined", false)
}

func (s *service) ResolveSideEffect(ctx context.Context, actor domain.Principal, req ResolveSideEffectRequest) (domain.SideEffect, error) {
	if actor != l0 && actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalNode {
		return domain.SideEffect{}, ErrForbidden
	}
	if !validHash(req.OpID) {
		return domain.SideEffect{}, invalid("resolve side effect requires a valid op_id")
	}
	if req.State != domain.SideEffectCommitted && req.State != domain.SideEffectFenceRejected {
		return domain.SideEffect{}, invalid("side-effect resolution must be committed or fence_rejected")
	}
	return write(ctx, s, actor, func(c command) (domain.SideEffect, error) {
		if actor.Kind == domain.PrincipalNode {
			se, err := c.tx.SideEffect(ctx, req.OpID)
			if err != nil {
				return domain.SideEffect{}, err
			}
			run, err := c.tx.Run(ctx, se.RunID)
			if err != nil {
				return domain.SideEffect{}, err
			}
			if run.NodeID != actor.ID {
				return domain.SideEffect{}, ErrForbidden
			}
		}
		next, err := c.resolveSideEffect(req.OpID, req.State, req.ResultRef, req.Reason)
		if err != nil {
			return domain.SideEffect{}, err
		}

		// Close any open outcome_unknown Ask now that external state has been resolved.
		rootKey := "outcome_unknown:" + string(next.OpID)
		asks, err := c.tx.Asks(ctx, &next.DossierID)
		if err != nil {
			return domain.SideEffect{}, err
		}
		for _, ask := range asks {
			if (ask.State == domain.AskOpen || ask.State == domain.AskTimedOut) && ask.RootCauseKey == rootKey {
				if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, ""); err != nil {
					return domain.SideEffect{}, err
				}
			}
		}
		return next, nil
	})
}

// resolveSideEffect applies a verified outcome to an irreversible side effect, the single
// mutation shared by `teuet side-effect resolve` and answering its matching outcome_unknown
// irreversible_risk Ask directly (N5; SPEC §4.10, §8.6). It does not close any Ask; callers
// that are not themselves answering one close the matching outcome_unknown Ask afterward.
func (c command) resolveSideEffect(opID domain.Hash, state domain.SideEffectState, resultRef, reason string) (domain.SideEffect, error) {
	se, err := c.tx.SideEffect(c.ctx, opID)
	if err != nil {
		return domain.SideEffect{}, err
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
	if se.State != domain.SideEffectOutcomeUnknown {
		return domain.SideEffect{}, store.ErrConflict
	}
	next := se
	next.State = state
	next.ResultRef = resultRef
	next.Reason = reason
	next.UpdatedAt = later(c.at, se.RequestedAt)

	kind := domain.EventSideEffectCommitted
	if state == domain.SideEffectFenceRejected {
		kind = domain.EventSideEffectFenceRejected
	}
	ev := c.event(kind, domain.EntitySideEffect, domain.ID(next.OpID), &next.DossierID)
	ev.Detail.ReasonCode = reason
	if err := c.tx.UpdateSideEffect(c.ctx, domain.SideEffectOutcomeUnknown, next, ev); err != nil {
		return domain.SideEffect{}, err
	}
	return next, nil
}

// irreversibleAskResolution maps an answered irreversible_risk Ask's option to the
// side-effect outcome it resolves, so `ask answer` and `side-effect resolve` share one
// resolution path instead of the ask-only recording that silently skipped retry (N5).
func irreversibleAskResolution(ask domain.Ask, option string) (domain.Hash, domain.SideEffectState, bool) {
	opID, ok := strings.CutPrefix(ask.RootCauseKey, "outcome_unknown:")
	if ask.Kind != domain.AskIrreversibleRisk || !ok {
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

// maxMergeConflictReworks bounds automatic conflict reworks per intent revision.
const maxMergeConflictReworks = 2

// reworkMergeConflict sends a delivery whose merge no longer applies back to a worker,
// carrying the new base and the delivery's paths, so a conflict never idles in delivered.
// After maxMergeConflictReworks it holds the dossier on a human instead (K2, K7).
func (c command) reworkMergeConflict(d domain.Dossier, se domain.SideEffect) (domain.Dossier, error) {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return d, nil
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return d, err
	}
	prior := 0
	var predecessor *domain.Run
	for i := range runs {
		run := runs[i]
		if run.Role != domain.RunWorker || run.IntentRev != d.Intent.Rev {
			continue
		}
		if run.Provenance != nil && *run.Provenance == domain.RunFromRework {
			prior++
		}
		if run.Outcome != nil && *run.Outcome == domain.RunSucceeded &&
			(predecessor == nil || run.StartedAt.After(predecessor.StartedAt)) {
			predecessor = &runs[i]
		}
	}
	if prior >= maxMergeConflictReworks {
		return c.setWaiting(d, domain.WaitHuman, "merge_conflict_rework_limit")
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
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return d, err
	}
	var paths []string
	for _, target := range d.RepoTargets {
		paths = append(paths, target.PathsHint...)
	}
	if len(paths) == 0 {
		paths = []string{"(paths unavailable)"}
	}
	base := se.ResultRef
	if base == "" {
		base = "the current target tip (unavailable)"
	}
	pools, err := c.currentPools()
	if err != nil {
		return d, err
	}
	prevCommit, err := c.previousDeliveryCommit(d)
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
			"1) Rebase or cherry-pick the previous delivery commit %s onto %s (conflicts are in %s). "+
			"2) Resolve only the conflicts, keeping both sides' intent: your prior change and whatever "+
			"moved at %s; do not re-derive or redesign the change, and re-implement from scratch only if "+
			"the cherry-pick is impossible. 3) Run the named acceptance checks. 4) Commit the result.",
		prevCommit, base, strings.Join(paths, ", "), base)
	req := dispatch.EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework, Pools: pools,
		BriefOverride: finding,
		// A mechanical rebase is cheap to run compared to the original attempt it is
		// patching: no new design or implementation decisions are needed (dossier goal).
		LowestEffort: true,
	}
	if predecessor != nil && predecessor.SessionID != "" && predecessor.NodeID != "" {
		// Copy the delivering worker's session and node forward as a resume hint (SPEC
		// §8.7): the rebase is a delta on the same work, not a fresh attempt.
		req.ResumeSessionID, req.ResumeNodeID, req.ResumeRunID = predecessor.SessionID, predecessor.NodeID, predecessor.ID
		req.ResumeBriefDelta = fmt.Sprintf("Intent rev %d\n%s", d.Intent.Rev, finding)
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
func (c command) previousDeliveryCommit(d domain.Dossier) (string, error) {
	if c.s.cfg.CAS == nil || d.Delivery == nil || d.Delivery.ArtifactSHA256 == "" {
		return "", nil
	}
	hash := d.Delivery.ArtifactSHA256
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

// changedPathsByRun collects the changed-path set recorded on each run's completion for a
// dossier, keyed by run ID, in the chronological order runs completed (SPEC §4.10, K7).
func (c command) changedPathsByRun(dossierID domain.ID) ([]domain.ID, map[domain.ID][]string, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &dossierID, Kinds: []domain.EventKind{domain.EventRunCompleted},
	})
	if err != nil {
		return nil, nil, err
	}
	var order []domain.ID
	byRun := make(map[domain.ID][]string)
	for _, row := range rows {
		for _, change := range row.Detail.Changes {
			if change.Field != dispatch.ChangedPathsField {
				continue
			}
			var paths []string
			if err := json.Unmarshal(change.After, &paths); err != nil {
				return nil, nil, err
			}
			order = append(order, row.EntityID)
			byRun[row.EntityID] = paths
		}
	}
	return order, byRun, nil
}

// reworkRebaseKeepsReviewer reports whether the delivery just produced needs a fresh reviewer:
// it does unless that delivery's own run was itself a merge-conflict rebase rework whose
// changed-path set is identical to the delivery it replaced, in which case the rebase changed
// nothing outside the conflicting hunks and the review that already cleared those lines does not
// need to run again. Verifier and auditor are unaffected: they still run regardless. The match
// is on the run that produced the dossier's *current* delivery (the last
// changed-paths entry), never on an earlier rebase rework from a prior delivery in this intent
// rev: any later, ordinary rework (e.g. an L2-guided fix) that happens to reuse the same paths
// must still get a reviewer, or acceptance waits on one that is never queued.
func (c command) reworkRebaseKeepsReviewer(d domain.Dossier, runs []domain.Run) (bool, error) {
	order, byRun, err := c.changedPathsByRun(d.ID)
	if err != nil {
		return true, err
	}
	if len(order) == 0 {
		return true, nil
	}
	idx := len(order) - 1
	lastRunID := order[idx]
	var reworkRun *domain.Run
	for i := range runs {
		run := runs[i]
		if run.ID == lastRunID && run.Role == domain.RunWorker && run.IntentRev == d.Intent.Rev &&
			run.Provenance != nil && *run.Provenance == domain.RunFromRework &&
			run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			reworkRun = &run
		}
	}
	if reworkRun == nil || idx <= 0 {
		return true, nil
	}
	newPaths, prevPaths := slices.Clone(byRun[order[idx]]), slices.Clone(byRun[order[idx-1]])
	slices.Sort(newPaths)
	slices.Sort(prevPaths)
	return !slices.Equal(newPaths, prevPaths), nil
}
