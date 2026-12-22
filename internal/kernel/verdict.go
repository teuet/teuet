package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) RecordVerdict(ctx context.Context, actor domain.Principal, req VerdictRequest) (domain.Verdict, error) {
	if !authenticated(actor) {
		return domain.Verdict{}, ErrForbidden
	}
	if !relayedVerdict(req.Provenance) {
		if req.OnBehalfOf != nil || req.SourceMsgID != "" || req.Quote != "" || req.GrantRef != "" {
			return domain.Verdict{}, ErrForbidden
		}
		switch req.Provenance {
		case domain.VerdictHuman:
			if actor.Kind != domain.PrincipalHuman {
				return domain.Verdict{}, ErrForbidden
			}
		case domain.VerdictAgent:
			if actor.Kind != domain.PrincipalRun || req.AskID != nil || req.ResolvesConflictID != nil {
				return domain.Verdict{}, ErrForbidden
			}
		default:
			return domain.Verdict{}, ErrForbidden
		}
	}
	switch req.Decision {
	case domain.DecisionApprove, domain.DecisionReject, domain.DecisionModify:
	default:
		return domain.Verdict{}, invalid("unknown verdict decision")
	}
	if req.Severity != nil {
		switch *req.Severity {
		case domain.SeverityP0, domain.SeverityP1, domain.SeverityP2, domain.SeverityP3:
		default:
			return domain.Verdict{}, invalid("unknown verdict severity")
		}
	}
	if strings.HasPrefix(req.IdempotencyKey, dispatch.ReviewDispositionCode+":") || !hasText(req.IdempotencyKey) || !validHash(req.ArtifactSHA256) {
		return domain.Verdict{}, invalid("verdict requires an idempotency key and artifact hash")
	}
	// Verify at most once even when the ledger retries a serializable write.
	var once sync.Once
	var verified bool
	verify := func(at time.Time) bool {
		once.Do(func() {
			if s.cfg.VerifyMessage != nil {
				ok, err := s.cfg.VerifyMessage(ctx, *req.OnBehalfOf, req.SourceMsgID, req.Quote, at)
				verified = err == nil && ok
			}
		})
		return verified
	}
	v, err := plannerWrite(ctx, s, actor, func(c command) (domain.Verdict, error) {
		return c.recordVerdict(req, verify)
	})
	if err == nil && v.ID == "" {
		return domain.Verdict{}, ErrForbidden
	}
	return v, err
}

func verdictReferences(req VerdictRequest) (code string, refs []domain.ID) {
	if req.AskID != nil {
		code = "ask_answer"
		refs = append(refs, *req.AskID)
	}
	if req.ResolvesConflictID != nil {
		code = strings.TrimPrefix(code+"_conflict_resolution", "_")
		refs = append(refs, *req.ResolvesConflictID)
	}
	return code, refs
}

func (c command) recordVerdict(req VerdictRequest, verify func(time.Time) bool) (domain.Verdict, error) {
	existing, err := c.tx.VerdictByKey(c.ctx, c.actor.ID, req.IdempotencyKey)
	if err == nil {
		return existing, c.replayVerdict(existing, req)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return domain.Verdict{}, err
	}
	d, err := c.tx.Dossier(c.ctx, req.DossierID)
	if err != nil {
		return domain.Verdict{}, err
	}
	var delegatedAcceptance bool
	if relayedVerdict(req.Provenance) {
		onBehalfOf, accepted, err := c.verifyVerdict(req, d, verify)
		if errors.Is(err, ErrForbidden) {
			ev := c.event(domain.EventVerdictRejectedProvenance, domain.EntityDossier, d.ID, &d.ID)
			ev.Detail.ReasonCode = string(req.Provenance)
			return domain.Verdict{}, c.tx.AppendEvent(c.ctx, ev)
		}
		if err != nil {
			return domain.Verdict{}, err
		}
		req.OnBehalfOf, delegatedAcceptance = onBehalfOf, accepted
	}
	if req.IntentRev != d.Intent.Rev {
		if req.Provenance == domain.VerdictHumanRelayed && req.Decision == domain.DecisionApprove {
			return domain.Verdict{}, fmt.Errorf("relayed approval targets intent revision %d, current is %d: %w", req.IntentRev, d.Intent.Rev, store.ErrConflict)
		}
		return domain.Verdict{}, store.ErrConflict
	}
	if domain.TerminalState(d.State) {
		return domain.Verdict{}, invalid("terminal dossier")
	}
	if req.Provenance == domain.VerdictHumanRelayed && req.Decision == domain.DecisionApprove {
		if err := c.checkRelayedApprovalBinding(d, req); err != nil {
			return domain.Verdict{}, err
		}
	}
	links, err := c.tx.ArtifactLinks(c.ctx, d.ID)
	if err != nil {
		return domain.Verdict{}, err
	}
	var linked, agentOutput, ownArtifact bool
	for _, link := range links {
		if link.IntentRev != d.Intent.Rev || link.ArtifactSHA256 != req.ArtifactSHA256 {
			continue
		}
		linked = true
		if link.RunID != nil {
			agentOutput = true
			ownArtifact = ownArtifact || *link.RunID == c.actor.ID
		}
	}
	if !linked {
		return domain.Verdict{}, invalid("verdict artifact is outside the current intent")
	}
	if req.Provenance == domain.VerdictAgent {
		if err := c.authorizeAgentVerdict(d, req.ArtifactSHA256, ownArtifact); err != nil {
			return domain.Verdict{}, err
		}
	}
	var ask domain.Ask
	var round domain.AuditRow
	if req.AskID != nil {
		ask, err = c.solicitedAsk(*req.AskID, d.ID)
		if err != nil {
			return domain.Verdict{}, err
		}
		if strings.HasPrefix(ask.RootCauseKey, deliverySpotCheckPrefix) {
			round, err = c.deliverySpotCheckRound(ask, d)
			if err != nil {
				return domain.Verdict{}, err
			}
			if req.ArtifactSHA256 != d.Delivery.ArtifactSHA256 ||
				(req.Decision != domain.DecisionApprove && req.Decision != domain.DecisionReject) {
				return domain.Verdict{}, invalid("delivery spot check requires approve or reject on the sampled artifact")
			}
		}
	}
	v := domain.Verdict{
		ID: c.s.ids.NewID(), DossierID: d.ID, IntentRev: req.IntentRev, ArtifactSHA256: req.ArtifactSHA256,
		Decision: req.Decision, Severity: req.Severity, Reason: req.Reason, ProductionScenario: req.ProductionScenario,
		Provenance: req.Provenance, Principal: c.actor, OnBehalfOf: req.OnBehalfOf,
		SourceMsgID: req.SourceMsgID, Quote: req.Quote, GrantRef: req.GrantRef, Unsolicited: req.AskID == nil,
		IdempotencyKey: req.IdempotencyKey, CreatedAt: c.at,
	}
	ev := c.event(domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID)
	ev.Detail.ArtifactHashes = []domain.Hash{v.ArtifactSHA256}
	ev.Detail.ReasonCode, ev.Detail.RelatedIDs = verdictReferences(req)
	if round.EventID != "" && v.Decision == domain.DecisionApprove {
		ev.Detail.ReasonCode = deliverySpotCheckApproval + ev.Detail.ReasonCode
	}
	ev.Detail.HumanIntervention = v.Provenance == domain.VerdictHuman || v.Provenance == domain.VerdictHumanRelayed
	ev.Detail.ActiveCorrection = ev.Detail.HumanIntervention && agentOutput && v.Unsolicited &&
		(v.Decision == domain.DecisionReject || v.Decision == domain.DecisionModify)
	if err := c.tx.InsertVerdict(c.ctx, v, ev); err != nil {
		return domain.Verdict{}, err
	}
	if req.ResolvesConflictID != nil {
		if c.s.steering == nil {
			return domain.Verdict{}, invalid("steering is unavailable")
		}
		if err := c.s.steering.ResolveByVerdict(c.ctx, c.tx, *req.ResolvesConflictID, v); err != nil {
			return domain.Verdict{}, err
		}
	}
	if req.AskID != nil {
		var option *string
		if round.EventID != "" {
			opt := string(v.Decision)
			option = &opt
		}
		if _, err := c.closeAsk(ask, domain.AskAnswered, option, &v.ID, false, d.ID); err != nil {
			return domain.Verdict{}, err
		}
	}
	if round.EventID == "" && v.Decision == domain.DecisionApprove &&
		d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev && v.ArtifactSHA256 == d.Delivery.ArtifactSHA256 &&
		(v.Provenance == domain.VerdictHuman || v.Provenance == domain.VerdictHumanRelayed || v.Provenance == domain.VerdictL3Delegated) {
		var reopened bool
		if d.State == domain.DossierRunning {
			d, reopened, err = c.reopenReview(d, v)
		}
		if err == nil && !reopened {
			if d.WaitingOn == domain.WaitL3 && (v.Provenance != domain.VerdictL3Delegated || delegatedAcceptance) {
				merged, mergedErr := c.mergedDelivery(d)
				if mergedErr != nil {
					return domain.Verdict{}, mergedErr
				}
				if merged && d.State != domain.DossierDelivered {
					d, err = c.confirmMergedRework(d, v)
				} else {
					d, err = c.acceptEscalated(d)
				}
			} else {
				d, err = c.evaluateAcceptance(d)
			}
		}
	} else {
		d, err = c.evaluateAcceptance(d)
	}
	if err != nil {
		return domain.Verdict{}, err
	}
	if req.AskID != nil {
		d, err = c.refreshWait(d)
		if err != nil {
			return domain.Verdict{}, err
		}
	}
	if round.EventID != "" {
		if err := c.touch(d); err != nil {
			return domain.Verdict{}, err
		}
		return v, c.advanceSpotCheckRound(round)
	}
	if v.Decision == domain.DecisionApprove && round.EventID == "" {
		if v.OpenReason, err = c.openReason(d); err != nil {
			return domain.Verdict{}, err
		}
	}
	if v.Provenance == domain.VerdictHumanRelayed && sampleRelayedVerdict(v.ID) {
		_, err := c.openAsk(domain.Ask{
			Kind: domain.AskFieldAcceptance, Addressee: *v.OnBehalfOf, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: spotCheckPrefix + string(v.ID), Question: "Confirm the verdict relayed in your name.",
			Options: []string{"confirm", "deny"}, Deadline: c.at.Add(domain.RelayedDenyWindow),
			TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxFYI, State: domain.AskOpen, OpenedAt: c.at,
		})
		return v, err
	}
	return v, c.touch(d)
}

// checkRelayedApprovalBinding keeps a relayed human approval bound to the current
// intent revision and delivered artifact, and prevents the same source message from
// carrying over across intent revisions or artifacts of the same item (SPEC §4.5).
func (c command) checkRelayedApprovalBinding(d domain.Dossier, req VerdictRequest) error {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || req.ArtifactSHA256 != d.Delivery.ArtifactSHA256 {
		return fmt.Errorf("relayed approval artifact %s does not match current delivery: %w", req.ArtifactSHA256, store.ErrConflict)
	}
	verdicts, err := c.tx.Verdicts(c.ctx, d.ID)
	if err != nil {
		return err
	}
	for _, prior := range verdicts {
		if prior.Provenance == domain.VerdictHumanRelayed && prior.Decision == domain.DecisionApprove &&
			prior.SourceMsgID == req.SourceMsgID &&
			(prior.IntentRev != req.IntentRev || prior.ArtifactSHA256 != req.ArtifactSHA256) {
			return fmt.Errorf("source message %q already backed an approval of item %s for intent revision %d and artifact %s: %w",
				req.SourceMsgID, d.ID, prior.IntentRev, prior.ArtifactSHA256, store.ErrConflict)
		}
	}
	return nil
}

// reopenReview returns an item whose review round ended without an explicit rejection
// back to delivered so one fresh review of the same delivery can run. It applies to
// merged and unmerged deliveries alike; the approval allows the review rather than
// replacing it (SPEC §4.5).
func (c command) reopenReview(d domain.Dossier, v domain.Verdict) (domain.Dossier, bool, error) {
	if c.s.cfg.Dispatch == nil {
		return d, false, nil
	}
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil {
		return d, false, err
	}
	if active := activeWorkerRun(review.Runs, d.Intent.Rev); active != nil {
		return domain.Dossier{}, false, fmt.Errorf("worker run %s is already active on this item: %w", active.ID, store.ErrConflict)
	}
	if review.Cleared || review.ExplicitRejection || review.Inconclusive == 0 {
		return d, false, nil
	}
	if d.WaitingOn != domain.WaitL2 && d.WaitingOn != domain.WaitL3 {
		return d, false, nil
	}
	laterWorker, err := c.laterWorkerLeased(d, review.Runs)
	if err != nil || laterWorker {
		return d, false, err
	}
	acc, err := c.acceptanceWithReview(d, review)
	if err != nil || acc.probeFailed {
		return d, false, err
	}
	triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
	if err != nil {
		return domain.Dossier{}, false, err
	}
	var pending bool
	var claimed []domain.ID
	for _, w := range triggers {
		if w.DossierID != d.ID {
			continue
		}
		if w.ConsumedByRunID == nil {
			pending = true
		} else if w.IntentRev == d.Intent.Rev {
			claimed = append(claimed, *w.ConsumedByRunID)
		}
	}
	if pending || len(claimed) > 0 {
		ev := c.event(domain.EventReworkDecided, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ReasonCode = dispatch.ReviewReopenedCode
		ev.Detail.RelatedIDs = domain.OrderedIDs(append(claimed, v.ID))
		if err := c.tx.ResolvePendingWakeTriggers(c.ctx, d.ID, ev); err != nil {
			return domain.Dossier{}, false, err
		}
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return domain.Dossier{}, false, err
	}
	for _, ask := range asks {
		if ask.State != domain.AskOpen ||
			(!strings.HasPrefix(ask.RootCauseKey, reworkCapAskPrefix) &&
				!strings.HasPrefix(ask.RootCauseKey, l2WakeBudgetAskPrefix)) {
			continue
		}
		if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, &v.ID, false, ""); err != nil {
			return domain.Dossier{}, false, err
		}
	}
	next := d
	next.State = domain.DossierDelivered
	next.WaitingOn = domain.WaitNone
	d, err = c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{
		ReasonCode:     dispatch.ReviewReopenedCode,
		ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256},
		RelatedIDs:     []domain.ID{v.ID},
	})
	if err != nil {
		return domain.Dossier{}, false, err
	}
	d, err = c.reconcileDelivery(d, nil)
	return d, true, err
}

func (c command) laterWorkerLeased(d domain.Dossier, runs []domain.Run) (bool, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &d.ID,
		Kinds:     []domain.EventKind{domain.EventDossierStateChanged, domain.EventRunLeased},
	})
	if err != nil {
		return false, err
	}
	workers := make(map[domain.ID]bool, len(runs))
	for _, run := range runs {
		if run.Role == domain.RunWorker && run.IntentRev == d.Intent.Rev && run.ShadowProposalID == nil {
			workers[run.ID] = true
		}
	}
	seenDelivery := false
	for _, ev := range rows {
		if ev.Kind == domain.EventDossierStateChanged && len(ev.Detail.ArtifactHashes) == 1 &&
			(ev.Detail.ReasonCode == "run_receipt" || ev.Detail.ReasonCode == "observed_commit") {
			seenDelivery = ev.Detail.ArtifactHashes[0] == d.Delivery.ArtifactSHA256
			continue
		}
		if seenDelivery && ev.Kind == domain.EventRunLeased && workers[ev.EntityID] {
			return true, nil
		}
	}
	return false, nil
}

// acceptEscalated is L3's "this is fine, proceed" for a delivery held at
// WaitL3: it releases the hold on the same intent rev and artifact, then lets
// the normal acceptance, publish, and confirm path run. Rework stays a
// goal_acceptance steer.
func (c command) acceptEscalated(d domain.Dossier) (domain.Dossier, error) {
	if d.WaitingOn == domain.WaitL3 && d.State == domain.DossierDelivered && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		next := d
		next.WaitingOn = domain.WaitNone
		var err error
		if d, err = c.save(d, next, domain.EventDossierWaitingChanged, domain.EventDetail{ReasonCode: "l3_accepted"}); err != nil {
			return domain.Dossier{}, err
		}
	}
	d, err := c.evaluateAcceptance(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.reconcileDelivery(d, nil)
}

// fixForwardNoNewTestAskPrefix marks the L3 hold Ask openFixForwardFinding opens (SPEC §4.5): like reworkCapAskPrefix and the wake-budget/escalate-intent prefixes, it is
// informational evidence for an already-WaitL3 dossier, so waitingForAsk must not read it
// back as WaitHuman (domain.AskBlocksWork carries the exemption).
const fixForwardNoNewTestAskPrefix = domain.FixForwardNoNewTestAskPrefix

// fixForwardHasNoNewTest reports whether next's required command checks (probe or mutation)
// add nothing beyond prior's: every spec next requires was already required by prior. A
// reject or goal_acceptance steer on a dossier whose delivery already merged, under this
// condition, cannot possibly prove anything new by reworking -- the same checks already
// passed against the merged commit and would just pass again (SPEC §4.5).
func fixForwardHasNoNewTest(prior, next []domain.Check) bool {
	landed := make(map[domain.Check]bool, len(prior))
	for _, check := range prior {
		if check.Required && check.Kind.IsCommand() {
			landed[domain.Check{Kind: check.Kind, Spec: check.Spec}] = true
		}
	}
	for _, check := range next {
		if !check.Required || !check.Kind.IsCommand() {
			continue
		}
		if !landed[domain.Check{Kind: check.Kind, Spec: check.Spec}] {
			return false
		}
	}
	return true
}

// openFixForwardFinding is the reject/goal_acceptance-steer-side counterpart of
// confirmMergedRework and acceptEscalated: a human reject, or a goal_acceptance steer, on a
// delivery that already merged, whose acceptance still names only checks already proved
// against that merged commit, is held on WaitL3 with an owner-facing finding instead of being
// sent back into a rework loop the probe can only pass again (SPEC §4.5). The
// dossier's state and Intent are left exactly as the caller already set them: only the wait
// and the Ask change.
func (c command) openFixForwardFinding(d domain.Dossier) (domain.Dossier, error) {
	next, err := c.setWaiting(d, domain.WaitL3, "fix_forward_no_new_test")
	if err != nil {
		return domain.Dossier{}, err
	}
	key := fixForwardNoNewTestAskPrefix + string(d.ID) + ":" + string(d.Delivery.ArtifactSHA256)
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return domain.Dossier{}, err
	}
	if slices.ContainsFunc(asks, func(a domain.Ask) bool { return a.RootCauseKey == key && a.State == domain.AskOpen }) {
		return next, nil
	}
	question := fmt.Sprintf(
		"fix-forward has no new failing test: delivery %s for %q already merged, and its "+
			"acceptance still names only checks already proved against that commit, so another "+
			"rework cannot prove anything new. Add a check that fails on the merged code (a "+
			"goal_acceptance steer), or approve to accept the merge as is.",
		d.Delivery.ArtifactSHA256, d.Intent.Goal)
	prev := c.actor
	c.actor = l0
	_, err = c.openAsk(domain.Ask{
		Kind: domain.AskProductTradeoff, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: key, Question: question, Options: []string{"acknowledge"},
		Deadline: c.at.Add(askDuration(domain.AskProductTradeoff)), TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: c.at,
	})
	c.actor = prev
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.tx.Dossier(c.ctx, next.ID)
}

// mergedDelivery reports whether the dossier's current delivery already carries a committed
// merge side effect: proof the artifact landed on its target repository regardless of what the
// dossier's own acceptance bookkeeping says afterward (SPEC §4.5).
func (c command) mergedDelivery(d domain.Dossier) (bool, error) {
	if d.Delivery == nil {
		return false, nil
	}
	effects, err := c.tx.SideEffects(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
		return se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted &&
			se.IntentRev == d.Delivery.IntentRev && domain.ValidOID(se.ResultRef)
	}), nil
}

// confirmMergedRework settles a dossier the rework cap parked on WaitL3 after an already-merged
// delivery was mistakenly sent back into rework (SPEC §4.5): the human approve names
// the merged artifact, so it confirms outright instead of leaving the owner with a rework-cap
// Ask whose only options are a retry that produces no new commit or a cancel that hides live
// work. It revokes the rework runs the escalation left behind, closes the rework-cap Ask as
// superseded by this verdict, and confirms through the same path (events/outbox) an ordinary
// delivered confirm takes (K3).
func (c command) confirmMergedRework(d domain.Dossier, v domain.Verdict) (domain.Dossier, error) {
	if c.s.cfg.Dispatch != nil {
		review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
		if err != nil || !review.Cleared {
			return d, err
		}
	}
	revokeReason := "confirmed"
	if v.Provenance == domain.VerdictL3Delegated {
		revokeReason = "merged_rework_accepted"
	}
	if err := c.revokeRuns(d.ID, revokeReason); err != nil {
		return domain.Dossier{}, err
	}
	if err := c.supersedeReworkCapAsk(d.ID, v.ID); err != nil {
		return domain.Dossier{}, err
	}
	next := d
	next.State = domain.DossierDelivered
	var err error
	if d, err = c.save(d, next, domain.EventDossierStateChanged,
		domain.EventDetail{ReasonCode: "merged_rework_accepted", RelatedIDs: []domain.ID{v.ID}}); err != nil {
		return domain.Dossier{}, err
	}
	if v.Provenance == domain.VerdictL3Delegated {
		return c.acceptEscalated(d)
	}
	evidence := domain.EventDetail{ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256}, RelatedIDs: []domain.ID{v.ID}}
	return c.confirmDelivery(d, domain.ConfirmHuman, evidence)
}

// supersedeReworkCapAsk closes the dossier's open rework-cap Ask (SPEC §4.5), if any, as
// answered by this verdict: a dossier the kernel is about to confirm outright has nothing left
// for the owner to decide, so the Ask asking them to retry or cancel no longer applies.
func (c command) supersedeReworkCapAsk(dossierID, verdictID domain.ID) error {
	asks, err := c.tx.Asks(c.ctx, &dossierID)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if ask.State != domain.AskOpen || !strings.HasPrefix(ask.RootCauseKey, reworkCapAskPrefix) {
			continue
		}
		if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, &verdictID, false, ""); err != nil {
			return err
		}
	}
	return nil
}

func (c command) authorizeAgentVerdict(d domain.Dossier, hash domain.Hash, ownArtifact bool) error {
	r, err := c.tx.Run(c.ctx, c.actor.ID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if r.DossierID == nil || *r.DossierID != d.ID || r.IntentRev != d.Intent.Rev || r.ShadowProposalID != nil ||
		(r.Role != domain.RunReviewer && r.Role != domain.RunVerifier) ||
		(r.Outcome != nil && *r.Outcome != domain.RunSucceeded) || d.State == domain.DossierParked {
		return ErrForbidden
	}
	currentDelivery := d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev && d.Delivery.ArtifactSHA256 == hash
	if !ownArtifact && !currentDelivery {
		return ErrForbidden
	}
	return nil
}

func (c command) replayVerdict(v domain.Verdict, req VerdictRequest) error {
	if v.Principal != c.actor || v.DossierID != req.DossierID || v.IntentRev != req.IntentRev ||
		v.ArtifactSHA256 != req.ArtifactSHA256 || v.Decision != req.Decision || !sameOptional(v.Severity, req.Severity) ||
		v.Reason != req.Reason || v.ProductionScenario != req.ProductionScenario || v.Provenance != req.Provenance ||
		(req.Provenance != domain.VerdictL3Delegated || req.OnBehalfOf != nil) && !sameOptional(v.OnBehalfOf, req.OnBehalfOf) ||
		v.SourceMsgID != req.SourceMsgID || v.Quote != req.Quote || v.GrantRef != req.GrantRef {
		return verdictKeyConflict()
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &v.DossierID, Kinds: []domain.EventKind{domain.EventVerdictRecorded}})
	if err != nil {
		return err
	}
	code, refs := verdictReferences(req)
	for _, ev := range rows {
		if ev.EntityID == v.ID && strings.TrimPrefix(ev.Detail.ReasonCode, deliverySpotCheckApproval) == code &&
			slices.Equal(ev.Detail.RelatedIDs, refs) {
			return nil
		}
	}
	return verdictKeyConflict()
}

func verdictKeyConflict() error {
	return fmt.Errorf("idempotency key already recorded a different verdict; pass a new --idempotency-key or repeat the original request exactly: %w", store.ErrConflict)
}

type acceptanceDecision struct {
	review         dispatch.DeliveryReviewStatus
	basis          domain.ConfirmBasis
	failed         bool
	blockingReview bool
	probeFailed    bool
	humanOwed      bool   // a required human check has no approving decision
	missing        string // the first thing still owed before the item closes; empty when nothing is
	evidence       domain.EventDetail
	rejection      *domain.Verdict // rejection to carry into the rework brief
	// retryChecks lists required post-merge probe checks whose latest result is their first
	// failure since the delivery merged: L0 owes them one flake-check retry, not rework.
	retryChecks []domain.ID
	// regressions lists required post-merge probe checks that failed again after that retry:
	// the merge stands, the item stays delivered, and L3 decides on a fix-forward item.
	regressions []postMergeRegression
	// preMergeRetryChecks lists required pre-merge probe checks whose latest result is their
	// first failure on this delivery: L0 owes them one re-run before rework (SPEC §4.5, pre-merge leg).
	preMergeRetryChecks []domain.ID
	// flakyChecks lists required pre-merge probe checks that failed once on this delivery and
	// then passed on L0's one re-run: the check is marked flaky for L3 instead of reworking.
	flakyChecks []domain.ID
	// flakyReceipts carries, per flaky check id, the probe receipt ids (the earlier failure and
	// the passing re-run) that the flaky note and confirm evidence both cite.
	flakyReceipts map[domain.ID][]domain.ID
	// samePublishedTreeSkip reports whether a post-merge verifier was skipped because the merge
	// fast-forwarded to the exact tree the pre-merge verifier already checked (dossier goal #2);
	// evaluateAcceptance notes this decision on the audit trail.
	samePublishedTreeSkip bool
}

// postMergeRegression is one required check that failed twice in a row on a delivery already
// merged (SPEC §4.5). It never sends the item back to rework.
type postMergeRegression struct {
	CheckID  domain.ID
	ProbeID  domain.ID
	Severity domain.Severity
}

// Acceptance facts are read in durable event order, which also breaks ties when
// several pieces of evidence share the same command timestamp.
func (c command) acceptance(d domain.Dossier) (acceptanceDecision, error) {
	var review dispatch.DeliveryReviewStatus
	var err error
	if c.s.cfg.Dispatch != nil {
		review, err = dispatch.DeliveryReview(c.ctx, c.tx, d)
	} else {
		review.Verdicts, err = c.tx.Verdicts(c.ctx, d.ID)
	}
	if err != nil {
		return acceptanceDecision{}, err
	}
	return c.acceptanceWithReview(d, review)
}

func (c command) acceptanceWithReview(d domain.Dossier, review dispatch.DeliveryReviewStatus) (acceptanceDecision, error) {
	verdicts := review.Verdicts
	probes, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return acceptanceDecision{}, err
	}
	verdictByID := make(map[domain.ID]domain.Verdict)
	for _, v := range verdicts {
		if v.IntentRev == d.Intent.Rev && v.ArtifactSHA256 == d.Delivery.ArtifactSHA256 && v.DeniedAt == nil {
			verdictByID[v.ID] = v
		}
	}
	probeByID := make(map[domain.ID]domain.ProbeResult)
	for _, p := range probes {
		if p.IntentRev == d.Intent.Rev && p.DeliverySHA256 == d.Delivery.ArtifactSHA256 {
			probeByID[p.ID] = p
		}
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventVerdictRecorded, domain.EventProbeRecorded},
	})
	if err != nil {
		return acceptanceDecision{}, err
	}
	var publishedRuns map[domain.ID]bool
	samePublishedTree := false
	if c.s.cfg.Dispatch != nil {
		publishedRuns, samePublishedTree, err = publishedProbeBasis(c.ctx, c.tx, d)
		if err != nil {
			return acceptanceDecision{}, err
		}
	}
	disposedRegressions, err := c.disposedPostMergeRegressions(d)
	if err != nil {
		return acceptanceDecision{}, err
	}
	effects, err := c.tx.SideEffects(c.ctx, &d.ID)
	if err != nil {
		return acceptanceDecision{}, err
	}
	risk := domain.DeriveRisk(d, hasIrreversibleEffect(effects))
	var human domain.Verdict
	var blockingReview domain.Verdict
	var reviewReject *domain.Verdict
	probe := make(map[domain.ID]domain.ProbeResult)
	publishedProbe := make(map[domain.ID]domain.ProbeResult)
	publishedFails := make(map[domain.ID]int)
	testedCommit := make(map[domain.ID]string)
	preMergeFailIDs := make(map[domain.ID][]domain.ID)
	for _, ev := range rows {
		if v, ok := verdictByID[ev.EntityID]; ev.Kind == domain.EventVerdictRecorded && ev.Detail.ReasonCode != spotCheckConfirmed &&
			!strings.HasPrefix(ev.Detail.ReasonCode, deliverySpotCheckApproval) && ok {
			switch v.Provenance {
			case domain.VerdictHuman, domain.VerdictHumanRelayed:
				if v.Decision == domain.DecisionApprove || v.Decision == domain.DecisionReject {
					human = v
				}
			case domain.VerdictL3Delegated:
				if v.Decision == domain.DecisionReject {
					human = v
				} else if v.Decision == domain.DecisionApprove {
					allowed, err := c.verdictGrantsAcceptance(v, d, risk)
					if err != nil {
						return acceptanceDecision{}, err
					}
					if allowed {
						human = v
					}
				}
			case domain.VerdictAgent:
				if dispatch.BlockingReviewFinding(v) {
					blockingReview = v
				}
				if ev.Detail.ReasonCode == dispatch.ReviewDispositionCode && review.Matches[v.Principal.ID] &&
					v.Decision == domain.DecisionReject && hasText(v.Reason) {
					reviewReject = &v
				}
			}
		}
		if p, ok := probeByID[ev.EntityID]; ev.Kind == domain.EventProbeRecorded && ok {
			testedCommit[p.ID] = auditTestedCommit(ev)
			if publishedRuns[p.RunID] {
				publishedProbe[p.CheckID] = p
				if p.Result == domain.VerificationFail {
					publishedFails[p.CheckID]++
				}
			} else {
				probe[p.CheckID] = p
				if p.Result == domain.VerificationFail {
					preMergeFailIDs[p.CheckID] = append(preMergeFailIDs[p.CheckID], p.ID)
				}
			}
		}
	}
	result := acceptanceDecision{
		review:                review,
		rejection:             reviewReject,
		evidence:              domain.EventDetail{ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256}},
		flakyReceipts:         make(map[domain.ID][]domain.ID),
		samePublishedTreeSkip: samePublishedTree,
	}
	if human.Decision == domain.DecisionReject || blockingReview.ID != "" {
		result.failed = true
		if human.Decision == domain.DecisionReject {
			result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, human.ID)
			result.rejection = &human
		}
		if blockingReview.ID != "" {
			result.blockingReview = true
			result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, blockingReview.ID)
		}
		return result, nil
	}
	if review.Failed {
		result.failed, result.blockingReview = true, true
		return result, nil
	}
	miss := func(what string) {
		if result.missing == "" {
			result.missing = what
		}
	}
	if c.s.cfg.Dispatch != nil && !review.Cleared {
		miss("the review")
	}
	var required, needHuman, declaredHuman, pending, command bool
	for _, check := range d.Intent.Acceptance {
		if check.Kind == domain.CheckMutation && probe[check.ID].ID == "" {
			pending = true
		}
		if !check.Required {
			continue
		}
		required = true
		command = command || (check.Kind.IsCommand() && hasText(check.Spec))
		switch check.Kind {
		case domain.CheckHuman, domain.CheckSpotCheck:
			needHuman, declaredHuman = true, true
		case domain.CheckProbe, domain.CheckMutation:
			p := probe[check.ID]
			postMerge := check.Kind == domain.CheckProbe && publishedRuns != nil && !samePublishedTree
			if postMerge {
				p = publishedProbe[check.ID]
			}
			if p.ID != "" {
				result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, p.ID)
				result.evidence.ArtifactHashes = append(result.evidence.ArtifactHashes, p.EvidenceSHA256)
				if oid := testedCommit[p.ID]; oid != "" && p.Result == domain.VerificationPass {
					raw, _ := json.Marshal(oid)
					result.evidence.Changes = append(result.evidence.Changes, domain.FieldChange{Field: domain.TestedCommitField, After: raw})
				}
			}
			disposedRegression := false
			switch {
			case p.Result == domain.VerificationFail && postMerge:
				switch {
				case disposedRegressions[check.ID]:
					// The owner already answered the post_merge_regression Ask for this check
					// (no_action or file_fix_forward): the merge stands either way, and the
					// disposition, not another retry or a second Ask, is this check's evidence.
					disposedRegression = true
				case publishedFails[check.ID] <= 1:
					// First failure since this delivery merged: a flake check, not rework. The
					// merge already happened and stands; L0 owes the check one retry.
					result.retryChecks = append(result.retryChecks, check.ID)
				default:
					// The retry failed too: a real post-merge regression. The item stays
					// delivered; L3, not L0, decides whether to file a fix-forward item.
					result.regressions = append(result.regressions, postMergeRegression{
						CheckID: check.ID, ProbeID: p.ID, Severity: domain.PostMergeRegressionSeverity(risk),
					})
				}
			case p.Result == domain.VerificationFail:
				if len(preMergeFailIDs[check.ID]) <= 1 {
					// First failure on this delivery: a flake check, not rework. L0 owes the
					// check one re-run before it costs a rework (SPEC §4.5).
					result.preMergeRetryChecks = append(result.preMergeRetryChecks, check.ID)
				} else {
					// The re-run failed too: a real failure. Both receipts already sit in
					// result.evidence.RelatedIDs (the current one above, the earlier one here).
					result.failed = true
					result.probeFailed = true
					result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, preMergeFailIDs[check.ID][:len(preMergeFailIDs[check.ID])-1]...)
				}
			case !postMerge && len(preMergeFailIDs[check.ID]) > 0:
				// Passed after one or more pre-merge failures on this same delivery: the earlier
				// failure was a flake. Proceed normally, keep both receipts, and flag the check
				// for L3 instead of reworking.
				result.flakyChecks = append(result.flakyChecks, check.ID)
				result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, preMergeFailIDs[check.ID]...)
				result.flakyReceipts[check.ID] = append([]domain.ID{p.ID}, preMergeFailIDs[check.ID]...)
			}
			if p.Result != domain.VerificationPass && !disposedRegression {
				pending = true
				miss("required check " + string(check.ID))
			}
		default:
			pending = true
			miss("required check " + string(check.ID))
		}
	}
	// A scoped regression (SPEC §4.11) already failed twice on the delivery and passed on the
	// base, so like a failed required check it reworks the item without another re-run.
	if p := probe[domain.ScopedCheckID]; p.Result == domain.VerificationFail {
		result.failed, result.probeFailed = true, true
		result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, p.ID)
		result.evidence.ArtifactHashes = append(result.evidence.ArtifactHashes, p.EvidenceSHA256)
	}
	// The risk floor: fleet work on code, config, or anything irreversible owes a passing required
	// command check; weight and declared checks can raise the evidence required, never lower it.
	// A human's own commit has no verifier to owe it, so its approval confirms it (T4). The floor
	// never adds a human: who is involved is policy, and the policy already gated the effect (§9.10).
	if risk.Class != domain.RiskDocsMechanical && !command {
		own, err := c.ownDelivery(d)
		if err != nil {
			return acceptanceDecision{}, err
		}
		pending = pending || !own
		if !own {
			miss("a required command check")
		}
	}
	needHuman = needHuman || !required
	if needHuman && human.Decision != domain.DecisionApprove {
		miss("the human check")
	}
	result.humanOwed = declaredHuman && human.Decision != domain.DecisionApprove
	if result.failed || pending || (needHuman && human.Decision != domain.DecisionApprove) {
		return result, nil
	}
	if needHuman {
		result.basis = domain.ConfirmHuman
		result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, human.ID)
		if human.Provenance == domain.VerdictL3Delegated && human.GrantRef != "" {
			result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, domain.ID(human.GrantRef))
		}
	} else {
		result.basis = domain.ConfirmProbe
	}
	return result, nil
}

// openReason says why an approved item is not closed: its state and wait when it is not
// delivered, otherwise the first thing acceptance still owes. Empty once it is confirmed.
func (c command) openReason(d domain.Dossier) (string, error) {
	switch {
	case d.State == domain.DossierConfirmed:
		return "", nil
	case d.State != domain.DossierDelivered || d.Delivery == nil:
		if d.WaitingOn == domain.WaitNone {
			return "item is " + string(d.State), nil
		}
		return fmt.Sprintf("item is %s, waiting on %s", d.State, d.WaitingOn), nil
	}
	acc, err := c.acceptance(d)
	if err != nil {
		return "", err
	}
	if acc.missing == "" {
		return "the delivery is not yet ready to close", nil
	}
	return "waiting for " + acc.missing, nil
}

func (c command) evaluateAcceptance(d domain.Dossier) (domain.Dossier, error) {
	if d.State != domain.DossierDelivered || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return d, nil
	}
	result, err := c.acceptance(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	return c.applyAcceptance(d, result)
}

func (c command) applyAcceptance(d domain.Dossier, result acceptanceDecision) (domain.Dossier, error) {
	var err error
	ready := false
	if !result.failed && result.basis != "" {
		ready, err = c.confirmationReadyWithReview(d, result.basis, result.review)
		if err != nil {
			return domain.Dossier{}, err
		}
	}
	if result.samePublishedTreeSkip {
		if err := c.noteDecision(d, reasonPostMergeVerifierSkippedSameTree); err != nil {
			return domain.Dossier{}, err
		}
	}
	if len(result.retryChecks) > 0 || len(result.preMergeRetryChecks) > 0 {
		if err := c.scheduleProbeRetry(d); err != nil {
			return domain.Dossier{}, err
		}
	}
	if len(result.regressions) > 0 {
		if d, err = c.notePostMergeRegressions(d, result.regressions); err != nil {
			return domain.Dossier{}, err
		}
	}
	next := d
	if result.failed {
		if result.rejection != nil && result.rejection.Provenance != domain.VerdictAgent {
			// A plain human reject carries no intent change, so the acceptance it is rejected
			// against is exactly what already passed to get this delivery merged: another
			// rework cannot be proven by it, the same required checks would just pass again
			// (SPEC §4.5). Hold on WaitL3 with a finding instead of looping into
			// rework the probe can only pass by coincidence or never fail at all.
			merged, err := c.mergedDelivery(d)
			if err != nil {
				return domain.Dossier{}, err
			}
			if merged {
				return c.openFixForwardFinding(d)
			}
		}
		next.State = domain.DossierRunning
		if result.rejection != nil {
			next.Approach = rejectReworkNote(*result.rejection, d.Delivery.ArtifactSHA256)
		}
		if err := c.observeAcceptance(d, false); err != nil {
			return domain.Dossier{}, err
		}
		result.evidence.ReasonCode = "acceptance_failed"
		if err := c.revokeRuns(d.ID, "acceptance_failed"); err != nil {
			return domain.Dossier{}, err
		}
		saved, err := c.save(d, next, domain.EventDossierStateChanged, result.evidence)
		if err != nil {
			return domain.Dossier{}, err
		}
		if c.s.fleetMode() && c.s.cfg.Coord != nil {
			switch {
			case result.blockingReview:
				if err := c.noteWakeTrigger(saved, domain.WakeReviewBlock, "review round ended without publication approval"); err != nil {
					return domain.Dossier{}, err
				}
			case result.probeFailed:
				if err := c.noteWakeTrigger(saved, domain.WakeAcceptanceFailure, "required acceptance probe failed"); err != nil {
					return domain.Dossier{}, err
				}
			}
		}
		return saved, nil
	}
	if result.basis == "" {
		return c.syncWait(d)
	}
	if !ready {
		return d, nil
	}
	// Mark a flaky check only once the delivery is actually about to confirm: an open Ask before
	// then would block reconcileDelivery's merge scheduling (waitingForAsk), stalling a delivery
	// the flake itself does not hold up.
	if len(result.flakyChecks) > 0 {
		if d, err = c.notePreMergeFlakes(d, result.flakyChecks, result.flakyReceipts); err != nil {
			return domain.Dossier{}, err
		}
	}
	return c.confirmDelivery(d, result.basis, result.evidence)
}

const (
	postMergeRegressionRootCause = domain.PostMergeRegressionAskPrefix
	// postMergeRerunOption queues one more verification of the merged delivery and decides
	// nothing, so the owner's L3 may choose it (AnswerAsk).
	postMergeRerunOption = "rerun_check"
)

// notePostMergeRegressions opens one Ask per check that failed twice in a row after its delivery
// already merged (SPEC §4.5): the merge stands, the item stays delivered, and it is L3
// — not L0 — who decides whether a fix-forward item is filed. Dedupes on RootCauseKey so a repeat
// evaluation of the same delivery never opens the same Ask twice.
func (c command) notePostMergeRegressions(d domain.Dossier, regressions []postMergeRegression) (domain.Dossier, error) {
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return domain.Dossier{}, err
	}
	for _, reg := range regressions {
		key := postMergeRegressionKey(reg.CheckID, d.Delivery.ArtifactSHA256, reg.ProbeID)
		if slices.ContainsFunc(asks, func(a domain.Ask) bool { return a.RootCauseKey == key }) {
			continue
		}
		tier := domain.InboxFYI
		switch reg.Severity {
		case domain.SeverityP0:
			tier = domain.InboxP0
		case domain.SeverityP1:
			tier = domain.InboxP1
		}
		question := fmt.Sprintf(
			"Required check %s failed again on the merged delivery after one retry. The merge "+
				"already landed and stays; this dossier stays delivered. Run the check again, or file a fix-forward item?",
			reg.CheckID)
		prev := c.actor
		c.actor = l0
		_, err := c.openAsk(domain.Ask{
			Kind: domain.AskProductTradeoff, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: key, Question: question, Options: []string{postMergeRerunOption, "file_fix_forward", "no_action"},
			Deadline: c.at.Add(askDuration(domain.AskProductTradeoff)), TimeoutDefault: domain.TimeoutKeepWaiting,
			Tier: tier, State: domain.AskOpen, OpenedAt: c.at,
		})
		c.actor = prev
		if err != nil {
			return domain.Dossier{}, err
		}
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// withdrawRegressionAsks closes every open post_merge_regression Ask of d for checkID as
// obsolete once that check passes: the system withdraws them, the owner answered nothing.
func (c command) withdrawRegressionAsks(d domain.Dossier, checkID domain.ID) error {
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		id, _, _, ok := parsePostMergeRegressionKey(ask.RootCauseKey)
		if !ok || id != checkID || (ask.State != domain.AskOpen && ask.State != domain.AskTimedOut) {
			continue
		}
		if _, err := c.closeAskWithReason(ask, domain.AskWithdrawn, nil, nil, false, d.ID, "obsolete"); err != nil {
			return err
		}
	}
	return nil
}

// postMergeRegressionKey identifies one post_merge_regression Ask and its disposition: the
// check that regressed, the delivery it regressed on, and the probe receipt that is its
// evidence. Parsed back by parsePostMergeRegressionKey.
func postMergeRegressionKey(checkID domain.ID, sha domain.Hash, probeID domain.ID) string {
	return fmt.Sprintf("%s%s:%s:%s", postMergeRegressionRootCause, checkID, sha, probeID)
}

// parsePostMergeRegressionKey recovers the check, delivery, and probe receipt a
// post_merge_regression Ask's RootCauseKey names (postMergeRegressionKey's inverse).
func parsePostMergeRegressionKey(key string) (checkID domain.ID, sha domain.Hash, probeID domain.ID, ok bool) {
	rest, ok := strings.CutPrefix(key, postMergeRegressionRootCause)
	if !ok {
		return "", "", "", false
	}
	parts := strings.SplitN(rest, ":", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return domain.ID(parts[0]), domain.Hash(parts[1]), domain.ID(parts[2]), true
}

// disposedPostMergeRegressions reports, per required check, whether the owner has already
// answered that check's post_merge_regression Ask for d's current delivery (SPEC §4.5): acceptance then treats the check's failing post-merge evidence as resolved
// instead of leaving the delivery pending forever behind a closed Ask.
func (c command) disposedPostMergeRegressions(d domain.Dossier) (map[domain.ID]bool, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventPostMergeRegressionDisposed},
	})
	if err != nil {
		return nil, err
	}
	disposed := make(map[domain.ID]bool, len(rows))
	for _, ev := range rows {
		checkID, sha, _, ok := parsePostMergeRegressionKey(ev.Detail.ReasonCode)
		if ok && sha == d.Delivery.ArtifactSHA256 {
			disposed[checkID] = true
		}
	}
	return disposed, nil
}

// answerPostMergeRegression applies the owner's answer to a post_merge_regression Ask (SPEC
// §4.5). rerun_check records nothing and only queues a verification of the merged delivery.
// Either other option, no_action or file_fix_forward, records an audited
// disposition of the failed post-merge evidence (K3: same transaction as the Ask's own
// answered state change) so acceptance stops treating that check as pending and the merged
// delivery can reach confirmed on its other evidence; the merge itself never reopens.
// file_fix_forward additionally files one follow-up work item under the same KR, naming the
// failing check and the probe evidence, so the regression stays tracked without reworking the
// item that already merged. Dedupes on the Ask's own RootCauseKey, so answering twice -- even
// past AnswerAsk's own idempotent replay of an identical request -- never files a second item.
func (c command) answerPostMergeRegression(ask domain.Ask, option string) error {
	checkID, sha, probeID, ok := parsePostMergeRegressionKey(ask.RootCauseKey)
	if !ok || len(ask.DossierIDs) != 1 {
		return nil
	}
	d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
	if err != nil {
		return err
	}
	if option == postMergeRerunOption {
		// No disposition: a pass confirms the item as usual, another failure opens a new
		// Ask keyed by the new probe receipt.
		return c.scheduleProbeRetry(d)
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventPostMergeRegressionDisposed},
	})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(rows, func(ev domain.AuditRow) bool { return ev.Detail.ReasonCode == ask.RootCauseKey }) {
		return nil
	}
	related := []domain.ID{probeID}
	if option == "file_fix_forward" {
		item, err := c.fileFixForwardWorkItem(d, checkID, sha, probeID)
		if err != nil {
			return err
		}
		related = append(related, item.ID)
	}
	ev := c.event(domain.EventPostMergeRegressionDisposed, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode = ask.RootCauseKey
	ev.Detail.RelatedIDs = related
	if ev.Detail.Changes, err = fieldChange[any](nil, "disposition", nil, option); err != nil {
		return err
	}
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return err
	}
	fresh, err := c.tx.Dossier(c.ctx, d.ID)
	if err != nil {
		return err
	}
	_, err = c.evaluateAcceptance(fresh)
	return err
}

// fileFixForwardWorkItem opens the one follow-up dossier a file_fix_forward answer owes (SPEC
// §4.5): a new item under the same KR that depends on nothing, naming the
// check that regressed and the probe evidence it regressed against, so the regression is
// tracked without reopening the delivery that already merged.
func (c command) fileFixForwardWorkItem(d domain.Dossier, checkID domain.ID, sha domain.Hash, probeID domain.ID) (domain.Dossier, error) {
	prev := c.actor
	c.actor = l0
	defer func() { c.actor = prev }()
	goal := fmt.Sprintf(
		"Fix forward: required check %s regressed on merged delivery %s (post-merge probe %s)",
		checkID, sha, probeID)
	return c.createDossier(domain.DossierDraft{
		KRID: d.KRID, Owner: d.Owner, Intent: domain.IntentDraft{Goal: goal},
	})
}

const preMergeProbeFlakeRootCause = "pre_merge_probe_flaky:"

// notePreMergeFlakes records one audit event per required pre-merge probe check that failed once
// on this delivery and then passed on L0's one re-run (SPEC §4.5, pre-merge leg): the
// delivery proceeds normally, and the check is flagged as a finding for L3 to fix the test. This
// is a passive record, not an Ask: nothing about a flaky test needs anyone's decision, and only an
// open Ask gates waitingForAsk or reaches the owner's Needs-you list (domain.AttentionItem.
// NeedsOwner), so the mark must never become one. Dedupes per (dossier, check id) against the
// dossier's own audit trail, so a repeat evaluation of the same delivery never records the same
// check twice.
func (c command) notePreMergeFlakes(d domain.Dossier, checks []domain.ID, receipts map[domain.ID][]domain.ID) (domain.Dossier, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeFlakyNoted}})
	if err != nil {
		return domain.Dossier{}, err
	}
	noted := make(map[string]bool, len(rows))
	for _, row := range rows {
		noted[row.Detail.ReasonCode] = true
	}
	for _, checkID := range checks {
		key := preMergeProbeFlakeRootCause + string(checkID)
		if noted[key] {
			continue
		}
		ev := c.event(domain.EventProbeFlakyNoted, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ReasonCode = key
		ev.Detail.RelatedIDs = receipts[checkID]
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return domain.Dossier{}, err
		}
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// syncWait refreshes a delivered dossier's wait when acceptance evidence moved it, such as a human
// approval that still leaves probes pending.
func (c command) syncWait(d domain.Dossier) (domain.Dossier, error) {
	wait, err := c.waiting(d)
	if err != nil || wait == d.WaitingOn || isFleetWait(d.WaitingOn) {
		return d, err
	}
	return c.refreshWait(d)
}

func (c command) confirmationReady(d domain.Dossier, basis domain.ConfirmBasis) (bool, error) {
	var review dispatch.DeliveryReviewStatus
	if c.s.cfg.Dispatch != nil {
		var err error
		review, err = dispatch.DeliveryReview(c.ctx, c.tx, d)
		if err != nil {
			return false, err
		}
	}
	return c.confirmationReadyWithReview(d, basis, review)
}

func (c command) confirmationReadyWithReview(d domain.Dossier, basis domain.ConfirmBasis, review dispatch.DeliveryReviewStatus) (bool, error) {
	if c.s.cfg.Dispatch != nil {
		if review.Failed {
			return false, nil
		}
		published, err := dispatch.DeliveryPublished(c.ctx, c.tx, d, review)
		if err != nil {
			return false, err
		}
		if !review.Cleared || !published {
			// A human's own delivery is confirmed by their approval, whatever repository the dossier targets.
			if basis != domain.ConfirmHuman {
				return false, nil
			}
			own, err := c.ownDelivery(d)
			if err != nil || !own {
				return false, err
			}
		}
	}
	return c.readyForDelivery(d)
}

func (c command) confirmDelivery(d domain.Dossier, basis domain.ConfirmBasis, evidence domain.EventDetail) (domain.Dossier, error) {
	if err := c.observeAcceptance(d, true); err != nil {
		return domain.Dossier{}, err
	}
	next := d
	next.State, next.ConfirmedAt, next.ConfirmBasis = domain.DossierConfirmed, &c.at, &basis
	evidence.ReasonCode = "acceptance_satisfied"
	// A running auditor is let finish rather than revoked: confirm only settles the
	// delivery's acceptance state, and the audit is a separate, non-blocking review whose
	// findings still land on this dossier once it reports (SPEC §5.2).
	if err := c.revokeRunsWhere(d.ID, "confirmed", func(run domain.Run) bool {
		return run.Role == domain.RunAuditor
	}); err != nil {
		return domain.Dossier{}, err
	}
	next, err := c.save(d, next, domain.EventDossierStateChanged, evidence)
	if err != nil {
		return domain.Dossier{}, err
	}
	if err := c.withdrawReworkCapAsk(next.ID, "obsolete"); err != nil {
		return domain.Dossier{}, err
	}
	return next, c.reconcileDependents(d.ID)
}

// ownDelivery reports whether the current delivery is a human's own commit: one observed on an
// ordinary branch rather than produced by a fleet run, so no worker wrote it and no verifier ran it.
func (c command) ownDelivery(d domain.Dossier) (bool, error) {
	links, err := c.tx.ArtifactLinks(c.ctx, d.ID)
	if err != nil {
		return false, err
	}
	for _, link := range links {
		if link.IntentRev != d.Intent.Rev || link.ArtifactSHA256 != d.Delivery.ArtifactSHA256 || link.ObservationID == nil {
			continue
		}
		observation, err := c.tx.Observation(c.ctx, *link.ObservationID)
		if err != nil {
			return false, err
		}
		if !domain.IsFleetBranch(observation.Ref) {
			return true, nil
		}
	}
	return false, nil
}

// hasIrreversibleEffect reports whether the ledger holds an irreversible effect that was not
// fence-rejected. It asks the one reversibility classifier: SideEffect.Irreversible marks every
// fenced effect, including a staged-reversible protected merge, so it cannot answer this.
func hasIrreversibleEffect(effects []domain.SideEffect) bool {
	return slices.ContainsFunc(effects, func(e domain.SideEffect) bool {
		return reversibilityOf(e.Action, e.Target) == domain.Irreversible && e.State != domain.SideEffectFenceRejected
	})
}
