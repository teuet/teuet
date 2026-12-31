package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) RecordVerdict(ctx context.Context, actor domain.Principal, req VerdictRequest) (domain.Verdict, error) {
	if !authenticated(actor) {
		return domain.Verdict{}, forbidden("a verdict needs a valid credential; sign in first")
	}
	if !relayedVerdict(req.Provenance) {
		if req.OnBehalfOf != nil || req.SourceMsgID != "" || req.Quote != "" || req.GrantRef != "" {
			return domain.Verdict{}, forbidden("--on-behalf-of, --source-msg-id, --quote and --grant go only with --provenance human-relayed or l3-delegated")
		}
		switch req.Provenance {
		case domain.VerdictHuman:
			if actor.Kind != domain.PrincipalHuman {
				return domain.Verdict{}, forbidden("only a person records a human verdict; a supervisor passes --provenance human-relayed or l3-delegated")
			}
		case domain.VerdictAgent:
			if actor.Kind != domain.PrincipalRun || req.AskID != nil {
				return domain.Verdict{}, forbidden("only a run records an agent verdict, and it names no Ask")
			}
		default:
			return domain.Verdict{}, forbidden("the provenance is unknown; use human, human-relayed or l3-delegated")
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
	var relay domain.MessageRelay
	if req.OnBehalfOf != nil {
		relay = domain.MessageRelay{OnBehalfOf: *req.OnBehalfOf, SourceMsgID: req.SourceMsgID, Quote: req.Quote}
	}
	verify := s.messageVerifier(ctx, relay)
	var refused error
	v, err := write(ctx, s, actor, func(c command) (domain.Verdict, error) {
		if err := c.authorizePlan(req.Provenance == domain.VerdictHuman); err != nil {
			return domain.Verdict{}, err
		}
		refused = nil
		return c.recordVerdict(req, verify, &refused)
	})
	if err == nil && refused != nil {
		return domain.Verdict{}, refused
	}
	return v, err
}

func messageVerificationRefused(err error) error {
	if err == nil {
		return ErrForbidden
	}
	if errors.Is(err, ErrForbidden) {
		return err
	}
	return fmt.Errorf("%v: %w", err, ErrForbidden)
}

func verdictReferences(req VerdictRequest) (code string, refs []domain.ID) {
	if req.AskID != nil {
		code = "ask_answer"
		refs = append(refs, *req.AskID)
	}
	return code, refs
}

// recordVerdict sets refused when the authority behind the verdict fails: the transaction then
// commits only the audit row of the refusal.
func (c command) recordVerdict(req VerdictRequest, verify func(time.Time) (bool, error), refused *error) (domain.Verdict, error) {
	existing, err := c.tx.VerdictByKey(c.ctx, c.actor.ID, req.IdempotencyKey)
	if err == nil {
		if err := c.replayVerdict(existing, req); err != nil {
			return existing, err
		}
		if existing.Decision == domain.DecisionApprove {
			d, err := c.tx.Dossier(c.ctx, existing.DossierID)
			if err != nil {
				return domain.Verdict{}, err
			}
			if existing.IntentRev == d.Intent.Rev &&
				(d.Delivery == nil || (d.Delivery.IntentRev == existing.IntentRev && d.Delivery.ArtifactSHA256 == existing.ArtifactSHA256)) {
				if existing.OpenReason, err = c.openAfterApproval(d, existing); err != nil {
					return domain.Verdict{}, err
				}
			}
		}
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return domain.Verdict{}, err
	}
	d, err := c.tx.Dossier(c.ctx, req.DossierID)
	if err != nil {
		return domain.Verdict{}, err
	}
	if relayedVerdict(req.Provenance) {
		if req.Provenance == domain.VerdictL3Delegated && req.Decision == domain.DecisionApprove && req.GrantRef == "" {
			grant, err := c.actingGrant(d)
			if err != nil {
				return domain.Verdict{}, err
			}
			req.GrantRef = string(grant)
		}
		onBehalfOf, err := c.verifyVerdict(req, d, verify)
		// A grant carries a delegated verdict; relayed words only reach the supervisor's own items.
		if err == nil && req.Provenance == domain.VerdictHumanRelayed {
			err = c.requireMayDecide(d)
		}
		if errors.Is(err, ErrForbidden) {
			*refused = err
			ev := c.event(domain.EventVerdictRejectedProvenance, domain.EntityDossier, d.ID, &d.ID)
			ev.Detail.ReasonCode = string(req.Provenance)
			return domain.Verdict{}, c.tx.AppendEvent(c.ctx, ev)
		}
		if err != nil {
			return domain.Verdict{}, err
		}
		req.OnBehalfOf = onBehalfOf
	} else if req.Provenance == domain.VerdictHuman {
		if err := c.requireMayDecide(d); err != nil {
			return domain.Verdict{}, err
		}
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
	if req.AskID != nil {
		ask, err = c.solicitedAsk(*req.AskID, d.ID)
		if err != nil {
			return domain.Verdict{}, err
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
	ev.Detail.HumanIntervention = v.Provenance == domain.VerdictHuman || v.Provenance == domain.VerdictHumanRelayed
	ev.Detail.ActiveCorrection = ev.Detail.HumanIntervention && agentOutput && v.Unsolicited &&
		(v.Decision == domain.DecisionReject || v.Decision == domain.DecisionModify)
	seen, err := c.replacesReview(d, v)
	if err != nil {
		return domain.Verdict{}, err
	}
	if seen {
		ev.Detail.ReasonCode = dispatch.SeenByL3Code
	}
	if err := c.tx.InsertVerdict(c.ctx, v, ev); err != nil {
		return domain.Verdict{}, err
	}
	if seen {
		if err := c.withdrawReviews(d); err != nil {
			return domain.Verdict{}, err
		}
	}
	if req.AskID != nil {
		if _, err := c.closeAsk(ask, domain.AskAnswered, nil, &v.ID, false, d.ID); err != nil {
			return domain.Verdict{}, err
		}
	}
	if d, err = c.settle(d, v.ID, nil, false); err != nil {
		return domain.Verdict{}, err
	}
	if req.AskID != nil {
		d, err = c.refreshWait(d)
		if err != nil {
			return domain.Verdict{}, err
		}
	}
	if v.Decision == domain.DecisionApprove {
		if v.OpenReason, err = c.openAfterApproval(d, v); err != nil {
			return domain.Verdict{}, err
		}
	}
	if v.Provenance == domain.VerdictHumanRelayed && sampleRelayedVerdict(v.ID) {
		_, err := c.openAsk(domain.Ask{
			Kind: domain.AskFieldAcceptance, Addressee: *v.OnBehalfOf, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: domain.AboutVerdictCheck.Key(string(v.ID)), Question: "Confirm the verdict relayed in your name.",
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

// settle applies acceptance, releases dependents at publication or confirmation, and queues the work still owed.
func (c command) settle(d domain.Dossier, decision domain.ID, pools []domain.PoolSnapshot, mergeReceipt bool) (domain.Dossier, error) {
	d, err := c.evaluateAcceptance(d, decision)
	if err != nil {
		return domain.Dossier{}, err
	}
	if mergeReceipt {
		if err := c.resolveOperationalAlert(domain.AlertNotice, mergeRetryNotice(d), "merge_succeeded"); err != nil {
			return d, err
		}
		if d.State == domain.DossierDelivered {
			released, err := dispatch.DependencyRelease(c.ctx, c.tx, d, false)
			if err != nil {
				return d, err
			}
			if released != "" {
				if err := c.reconcileDependents(d.ID); err != nil {
					return d, err
				}
			}
		}
	}
	return c.reconcileDelivery(d, pools)
}

// returnToDelivered takes an item out of rework and ends that rework's wakes and hold Asks.
func (c command) returnToDelivered(d domain.Dossier, reason string, verdict *domain.ID, related ...domain.ID) (domain.Dossier, error) {
	detail := domain.EventDetail{ReasonCode: reason, ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256}, RelatedIDs: related}
	if verdict != nil {
		detail.RelatedIDs = append(detail.RelatedIDs, *verdict)
	}
	if err := c.endWakes(d, detail.RelatedIDs); err != nil {
		return domain.Dossier{}, err
	}
	if err := c.closeHoldAsks(d.ID, verdict); err != nil {
		return domain.Dossier{}, err
	}
	next := d
	next.State, next.WaitingOn = domain.DossierDelivered, domain.WaitNone
	if reason == dispatch.DeliveryRestatedCode && d.Delivery.IntentRev != d.Intent.Rev {
		next.Delivery = &domain.Delivery{ArtifactSHA256: d.Delivery.ArtifactSHA256, IntentRev: d.Intent.Rev, DeliveredAt: c.at}
	}
	return c.save(d, next, domain.EventDossierStateChanged, detail)
}

// repeatable returns the acceptance of an item in rework because a required check failed on its
// delivery, or nil. A scoped regression the goal does not declare never is.
func (c command) repeatable(d domain.Dossier) (*acceptanceDecision, error) {
	if d.State != domain.DossierRunning || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil, nil
	}
	acc, err := c.acceptance(d)
	if err != nil || acc.workerActive || acc.scopedRegression || !acc.probeFailed && len(acc.retryChecks) == 0 {
		return nil, err
	}
	return &acc, nil
}

// repeatFailedChecks handles the explicit rerun_check answer.
func (c command) repeatFailedChecks(d domain.Dossier) (domain.Dossier, bool, error) {
	acc, err := c.repeatable(d)
	if err != nil || acc == nil {
		return d, false, err
	}
	if d, err = c.returnToDelivered(d, dispatch.ChecksRepeatedCode, nil); err != nil {
		return d, false, err
	}
	d, err = c.settle(d, "", nil, false)
	return d, true, err
}

// endWakes ends all wakes of d, including one a coordinator has claimed. related names why.
func (c command) endWakes(d domain.Dossier, related []domain.ID) error {
	triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
	if err != nil {
		return err
	}
	ended, pending := slices.Clone(related), false
	for _, w := range triggers {
		if w.DossierID != d.ID {
			continue
		}
		if w.ConsumedByRunID == nil {
			pending = true
		} else if w.IntentRev == d.Intent.Rev {
			pending, ended = true, append(ended, *w.ConsumedByRunID)
		}
	}
	if !pending {
		return nil
	}
	// A coordinator that already claimed a wake recognizes this code when it reports late.
	ev := c.event(domain.EventReworkDecided, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode, ev.Detail.RelatedIDs = dispatch.ReviewReopenedCode, domain.OrderedIDs(ended)
	return c.tx.ResolvePendingWakeTriggers(c.ctx, d.ID, ev)
}

// mergedDelivery reports whether every target of the item carries its current delivery (SPEC
// §4.5). It reads at the revision of the delivery, which a held goal steer leaves behind.
func (c command) mergedDelivery(d domain.Dossier) (bool, error) {
	if d.Delivery == nil {
		return false, nil
	}
	d.Intent.Rev = d.Delivery.IntentRev
	return dispatch.DeliveryLanded(c.ctx, c.tx, d)
}

func (c command) authorizeAgentVerdict(d domain.Dossier, hash domain.Hash, ownArtifact bool) error {
	r, err := c.tx.Run(c.ctx, c.actor.ID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if r.DossierID == nil || *r.DossierID != d.ID || r.IntentRev != d.Intent.Rev || r.Kind == domain.KindShadow || r.CommentReview() ||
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
		v.SourceMsgID != req.SourceMsgID || v.Quote != req.Quote ||
		v.GrantRef != req.GrantRef && (req.Provenance != domain.VerdictL3Delegated || req.GrantRef != "") {
		return verdictKeyConflict()
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &v.DossierID, Kinds: []domain.EventKind{domain.EventVerdictRecorded}})
	if err != nil {
		return err
	}
	code, refs := verdictReferences(req)
	for _, ev := range rows {
		if ev.EntityID == v.ID && (ev.Detail.ReasonCode == code || ev.Detail.ReasonCode == dispatch.SeenByL3Code) && slices.Equal(ev.Detail.RelatedIDs, refs) {
			return nil
		}
	}
	return verdictKeyConflict()
}

func verdictKeyConflict() error {
	return fmt.Errorf("idempotency key already recorded a different verdict; pass a new --idempotency-key or repeat the original request exactly: %w", store.ErrConflict)
}

const firstAcceptancePatch = "first_acceptance_patch"

type acceptanceDecision struct {
	review         dispatch.DeliveryReviewStatus
	human          domain.Verdict // latest decision with authority to accept or reject
	dismissed      []domain.ID    // audit findings of the item that were dismissed
	workerActive   bool           // a worker run of this revision has not ended
	workerSince    bool           // a worker run of this revision was leased after this delivery, in ledger order
	basis          domain.ConfirmBasis
	failed         bool
	blockingReview bool
	failedBefore   bool // acceptance already failed in this goal revision
	directPatch    bool // the current rework was queued by L0
	probeFailed    bool
	// baseCheckFailed reports a failed required check that compares the delivery with its base.
	baseCheckFailed bool
	repeated        bool      // the failed checks ran again on this delivery
	restated        bool      // a worker already returned this delivery unchanged
	repeatWorker    domain.ID // the worker whose unchanged answer reopened the checks
	// scopedRegression reports a failed scoped check that the goal does not require (SPEC §4.11).
	scopedRegression bool
	missing          string // the first thing still owed before the item closes; empty when nothing is
	evidence         domain.EventDetail
	rejection        *domain.Verdict // rejection to carry into the rework brief
	// retryChecks lists required checks whose latest result is their first failure on this
	// delivery: L0 owes them one re-run before rework (SPEC §4.5).
	retryChecks []domain.ID
	// flakyChecks lists required checks that failed once on this delivery and
	// then passed on L0's one re-run: the check is marked flaky for L3 instead of reworking.
	flakyChecks []domain.ID
	// flakyReceipts carries, per flaky check id, the probe receipt ids (the earlier failure and
	// the passing re-run) that the flaky note and confirm evidence both cite.
	flakyReceipts map[domain.ID][]domain.ID
}

// Acceptance facts are read in durable event order, which also breaks ties when
// several pieces of evidence share the same command timestamp.
func (c command) acceptance(d domain.Dossier) (acceptanceDecision, error) {
	var review dispatch.DeliveryReviewStatus
	var err error
	review, err = dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil {
		return acceptanceDecision{}, err
	}
	probes, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return acceptanceDecision{}, err
	}
	verdictByID := make(map[domain.ID]domain.Verdict)
	for _, v := range review.Verdicts {
		if v.IntentRev == d.Intent.Rev && v.ArtifactSHA256 == d.Delivery.ArtifactSHA256 && v.DeniedAt == nil {
			verdictByID[v.ID] = v
		}
	}
	probeByID := make(map[domain.ID]domain.ProbeResult)
	retainedProbeByID := make(map[domain.ID]domain.ProbeResult)
	for _, p := range probes {
		if p.IntentRev != d.Intent.Rev {
			continue
		}
		if p.DeliverySHA256 == d.Delivery.ArtifactSHA256 {
			probeByID[p.ID] = p
		} else if review.RetainedFrom != "" && p.DeliverySHA256 == review.RetainedFrom {
			retainedProbeByID[p.ID] = p
		}
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{
			domain.EventVerdictRecorded, domain.EventProbeRecorded,
			domain.EventFindingDismissed,
			domain.EventDossierStateChanged, domain.EventIntentRevised, domain.EventDossierReopened,
			domain.EventReworkDecided,
		},
	})
	if err != nil {
		return acceptanceDecision{}, err
	}
	publishedRuns, err := dispatch.PublishedVerifierRuns(c.ctx, c.tx, d)
	if err != nil {
		return acceptanceDecision{}, err
	}
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return acceptanceDecision{}, err
	}
	publisherTargets, err := dispatch.PublisherVerificationTargets(c.ctx, c.tx, d, review.Matches)
	if err != nil {
		return acceptanceDecision{}, err
	}
	verifyPublished := len(publisherTargets) > 0 && !d.Bundled()
	risk := domain.DeriveRisk(d, domain.HasIrreversibleEffect(effects))
	var human domain.Verdict
	var dismissed []domain.ID
	reviewers := make(map[domain.ID]bool)
	for _, run := range review.Runs {
		if run.Role == domain.RunReviewer && review.Matches[run.ID] {
			reviewers[run.ID] = true
		}
	}
	var reviewReject *domain.Verdict
	probe := make(map[domain.ID]domain.ProbeResult)
	retainedProbe := make(map[domain.ID]domain.ProbeResult)
	publishedProbe := make(map[domain.ID]domain.ProbeResult)
	testedCommit := make(map[domain.ID]string)
	failIDs := make(map[domain.ID][]domain.ID)
	publishedFailIDs := make(map[domain.ID][]domain.ID)
	repeated, restated := false, false
	var repeatWorker, replayWorker domain.ID
	failedBefore := false
	priorResults := make(map[domain.ID]domain.VerificationResult)
	for _, ev := range rows {
		switch ev.Kind {
		case domain.EventIntentRevised, domain.EventDossierReopened:
			failedBefore = false
		case domain.EventDossierStateChanged:
			failedBefore = failedBefore || ev.Detail.ReasonCode == "acceptance_failed"
		}
		if dispatch.DeliveryEvent(ev) {
			repeated, restated, repeatWorker, replayWorker = false, false, "", ""
			clear(priorResults)
			if previous := dispatch.ChecksReplayedFrom(ev); previous != "" && ev.Detail.ArtifactHashes[0] == d.Delivery.ArtifactSHA256 {
				replayWorker = ev.Detail.RelatedIDs[0]
				clear(retainedProbe)
				clear(retainedProbeByID)
				for _, p := range probes {
					if p.IntentRev == d.Intent.Rev && p.DeliverySHA256 == previous {
						priorResults[p.CheckID] = p.Result
					}
				}
			}
		}
		unchanged := ev.Kind == domain.EventDossierStateChanged && ev.Detail.ReasonCode == dispatch.DeliveryRestatedCode &&
			slices.Contains(ev.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256)
		if unchanged || dispatch.ChecksRepeatedEvent(ev, d.Delivery.ArtifactSHA256) {
			// Open failed checks again and keep passes. Earlier failures still count.
			repeated = true
			repeatWorker = ""
			clear(priorResults)
			if len(ev.Detail.RelatedIDs) > 0 {
				repeatWorker = ev.Detail.RelatedIDs[0]
				restated = true
			}
			maps.DeleteFunc(probe, func(_ domain.ID, p domain.ProbeResult) bool { return p.Result != domain.VerificationPass })
			maps.DeleteFunc(publishedProbe, func(_ domain.ID, p domain.ProbeResult) bool { return p.Result != domain.VerificationPass })
		}

		if ev.Kind == domain.EventFindingDismissed {
			dismissed = append(dismissed, ev.EntityID)
		}
		if v, ok := verdictByID[ev.EntityID]; ev.Kind == domain.EventVerdictRecorded && ev.Detail.ReasonCode != spotCheckConfirmed && ok {
			switch v.Provenance {
			case domain.VerdictHuman, domain.VerdictHumanRelayed:
				if v.Decision == domain.DecisionApprove || v.Decision == domain.DecisionReject {
					human = v
				}
			case domain.VerdictL3Delegated:
				if v.Decision == domain.DecisionReject {
					human = v
				} else if v.Decision == domain.DecisionApprove {
					allowed, err := c.verdictGrantsAcceptance(v, d)
					if err != nil {
						return acceptanceDecision{}, err
					}
					if allowed {
						human = v
					}
				}
			case domain.VerdictAgent:
				if reviewers[v.Principal.ID] && v.Principal.Kind == domain.PrincipalRun &&
					(v.Decision == domain.DecisionModify ||
						v.Decision == domain.DecisionReject && ev.Detail.ReasonCode == dispatch.ReviewDispositionCode) {
					reviewReject = &v
				}
			}
		}
		if p, ok := probeByID[ev.EntityID]; ev.Kind == domain.EventProbeRecorded && ok {
			testedCommit[p.ID] = auditTestedCommit(ev)
			latest, failures := probe, failIDs
			if publishedRuns[p.RunID] {
				latest, failures = publishedProbe, publishedFailIDs
			}
			latest[p.CheckID] = p
			if p.Result == domain.VerificationFail {
				failures[p.CheckID] = append(failures[p.CheckID], p.ID)
			}
		} else if p, ok := retainedProbeByID[ev.EntityID]; ev.Kind == domain.EventProbeRecorded && ok {
			retainedProbe[p.CheckID] = p
		}
	}
	result := acceptanceDecision{
		review:        review,
		failedBefore:  failedBefore,
		directPatch:   firstAcceptancePatchPending(rows),
		human:         human,
		dismissed:     dismissed,
		repeated:      repeated,
		restated:      restated,
		repeatWorker:  repeatWorker,
		workerActive:  activeWorkerRun(review.Runs, d.Intent.Rev) != nil,
		rejection:     reviewReject,
		evidence:      domain.EventDetail{ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256}},
		flakyReceipts: make(map[domain.ID][]domain.ID),
	}
	result.workerSince = slices.ContainsFunc(review.Runs, func(run domain.Run) bool {
		return run.Role == domain.RunWorker && run.IntentRev == d.Intent.Rev && run.Kind != domain.KindShadow && review.Matches[run.ID]
	})
	if human.Decision == domain.DecisionReject {
		result.failed = true
		result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, human.ID)
		result.rejection = &human
		return result, nil
	}
	if review.Failed {
		result.failed, result.blockingReview = true, true
		if reviewReject != nil {
			result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, reviewReject.ID)
		}
		return result, nil
	}
	miss := func(what string) {
		if result.missing == "" {
			result.missing = what
		}
	}
	if !review.Cleared {
		miss("the review")
	}
	var required, needHuman, pending, command bool
	for _, check := range d.Intent.Acceptance {
		if check.Kind == domain.CheckMutation && probe[check.ID].ID == "" && retainedProbe[check.ID].ID == "" {
			pending = true
		}
		if !check.Required {
			continue
		}
		required = true
		command = command || (check.Kind.IsCommand() && hasText(check.Spec))
		switch check.Kind {
		case domain.CheckReview:
		case domain.CheckProbe, domain.CheckMutation:
			p, failures := probe[check.ID], failIDs[check.ID]
			if check.Kind == domain.CheckProbe && verifyPublished {
				p, failures = publishedProbe[check.ID], publishedFailIDs[check.ID]
			} else if check.Kind == domain.CheckMutation && p.ID == "" && retainedProbe[check.ID].ID != "" &&
				retainedProbe[check.ID].Result == domain.VerificationPass {
				p = retainedProbe[check.ID]
			}
			if p.ID != "" {
				result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, p.ID)
				result.evidence.ArtifactHashes = append(result.evidence.ArtifactHashes, p.EvidenceSHA256)
				if oid := testedCommit[p.ID]; oid != "" && p.Result == domain.VerificationPass {
					raw, _ := json.Marshal(oid)
					result.evidence.Changes = append(result.evidence.Changes, domain.FieldChange{Field: domain.TestedCommitField, After: raw})
				}
			}
			switch {
			case p.Result == domain.VerificationFail:
				result.baseCheckFailed = result.baseCheckFailed || check.ReadsBase()
				replayFailed := priorResults[check.ID] == domain.VerificationFail
				if _, final := domain.WakeCheckFailed.CountFailures(failures, 0); !final && !check.Final && !check.BeforeLanding && (!repeated || restated && repeatWorker != "") && !replayFailed {
					// First failure on this delivery: a flake check, not rework. L0 owes the
					// check one re-run before it costs a rework (SPEC §4.5).
					result.retryChecks = append(result.retryChecks, check.ID)
				} else {
					result.failed = true
					result.probeFailed = true
					if replayFailed {
						result.repeated, result.repeatWorker = true, replayWorker
					}
					if len(failures) > 1 {
						result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, failures[:len(failures)-1]...)
					}
				}
			case len(failures) > 0:
				// Passed after one or more failures on this same delivery: proceed normally and
				// keep both receipts. On the same commit the earlier failure was a flake, which
				// flags the check for L3; on the branch tip a later commit repaired it.
				result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, failures...)
				if at := testedCommit[p.ID]; at == "" || at == testedCommit[failures[len(failures)-1]] {
					result.flakyChecks = append(result.flakyChecks, check.ID)
					result.flakyReceipts[check.ID] = append([]domain.ID{p.ID}, failures...)
				}
			}
			if p.Result != domain.VerificationPass {
				pending = true
				miss("required check " + string(check.ID))
			}
		default: // human, or a kind an older list still carries
			needHuman = true
		}
	}
	for _, p := range []domain.ProbeResult{probe[domain.ScopedCheckID], publishedProbe[domain.ScopedCheckID]} {
		if p.Result == domain.VerificationInconclusive {
			pending = true
			if p.ScopedTimeout != nil {
				miss("scoped Go tests reached their time limit")
			} else {
				miss("required check " + string(domain.ScopedCheckID))
			}
		}
	}
	// A scoped regression already failed twice on the delivery and was absent on the base. Only a
	// branch that went on after the landing gives a required one another run, on its tip.
	followed := false
	if slices.Contains(result.retryChecks, domain.ScopedCheckID) {
		if followed, err = c.landingFollowed(d); err != nil {
			return acceptanceDecision{}, err
		}
	}
	if p := probe[domain.ScopedCheckID]; p.Result == domain.VerificationFail && !followed {
		result.failed, result.probeFailed = true, true
		if priorResults[p.CheckID] == domain.VerificationFail {
			result.repeated, result.repeatWorker = true, replayWorker
		}
		result.scopedRegression = !slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
			return check.ID == domain.ScopedCheckID && check.Required
		})
		result.evidence.RelatedIDs = append(result.evidence.RelatedIDs, p.ID)
		result.evidence.ArtifactHashes = append(result.evidence.ArtifactHashes, p.EvidenceSHA256)
	}
	if result.failed {
		result.rejection = review.Repair // the author gets what the reviewer could not repair
	}
	// The risk floor: fleet work on code, config, or anything irreversible owes a passing required
	// command check; weight and declared checks can raise the evidence required, never lower it.
	// A human's own commit has no verifier to owe it, so its approval confirms it (T4). The floor
	// never adds a human: who is involved is policy, and the policy already gated the effect (§9.10).
	reviewOnly := !command && slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
		return check.Kind == domain.CheckReview && check.Required
	})
	if risk.Class != domain.RiskDocsMechanical && !command && !reviewOnly {
		own, err := c.ownDelivery(d)
		if err != nil {
			return acceptanceDecision{}, err
		}
		pending = pending || !own
		if !own {
			miss(missingCommandCheck)
		}
	}
	needHuman = needHuman || !required
	if needHuman && human.Decision != domain.DecisionApprove {
		miss(missingApproval)
	}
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

// missingCommandCheck is what acceptance owes when the risk floor applies and no check can meet it.
const missingCommandCheck = "a required command check"

// missingApproval is what acceptance owes when only a person's decision is left.
const missingApproval = "the human check"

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
		if landed, err := c.mergedDelivery(d); err != nil {
			return "", err
		} else if d.HasMerge() && !landed {
			return "waiting for the merge", nil
		}
		return "the delivery is not yet ready to close", nil
	}
	if acc.missing == missingCommandCheck {
		return fmt.Sprintf(`waiting for %s; an approval cannot replace it. Add one, and repeat the checks that stay: `+
			`teuet steer %s --scope goal_acceptance --check '{"id":"check-1","kind":"probe","spec":"<command>","required":true}'`,
			acc.missing, d.ID), nil
	}
	return "waiting for " + acc.missing, nil
}

// evaluateAcceptance applies the table of SPEC §4.5; the first matching row wins. decision is the
// verdict or dismissed finding this transaction recorded, "" for every other caller, so that an
// old decision never acts again.
func (c command) evaluateAcceptance(d domain.Dossier, decision domain.ID) (domain.Dossier, error) {
	if (d.State != domain.DossierRunning && d.State != domain.DossierDelivered) ||
		d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return d, nil
	}
	acc, err := c.acceptance(d)
	if err != nil {
		return domain.Dossier{}, err
	}
	full := acc.human.ID == decision && acc.human.Decision == domain.DecisionApprove
	if d.State == domain.DossierRunning {
		approved := slices.ContainsFunc(acc.review.Verdicts, func(v domain.Verdict) bool {
			return v.ID == decision && v.Decision == domain.DecisionApprove && v.Provenance != domain.VerdictAgent &&
				v.ArtifactSHA256 == d.Delivery.ArtifactSHA256
		})
		held := d.WaitingOn == domain.WaitL2 || d.WaitingOn == domain.WaitL3
		unconcluded := (!acc.review.Cleared || acc.review.Seen != nil) && !acc.review.ExplicitRejection && acc.review.Inconclusive > 0
		switch {
		case approved && acc.workerActive:
			return domain.Dossier{}, fmt.Errorf("a worker run is already active on this item: %w", store.ErrConflict)
		case approved && held && unconcluded && !acc.workerSince && !acc.probeFailed:
			if d, err = c.returnToDelivered(d, dispatch.ReviewReopenedCode, &decision); err != nil || acc.review.Seen == nil {
				return d, err
			}
			return c.evaluateAcceptance(d, decision) // no review is left that would close the item
		}
		return d, nil // the rework goes on, whatever has landed
	}
	if acc.failed {
		// A landing that has begun ends first, so the rework starts from what it left.
		if publishing, err := c.publishing(d); err != nil || publishing {
			return d, err
		}
	}
	if d.WaitingOn == domain.WaitL3 && (full || slices.Contains(acc.dismissed, decision)) {
		if full {
			if err := c.closeHoldAsks(d.ID, &decision); err != nil {
				return domain.Dossier{}, err
			}
		}
		if d, err = c.setWaiting(d, domain.WaitNone, "l3_accepted"); err != nil {
			return domain.Dossier{}, err
		}
	}
	return c.applyAcceptance(d, acc)
}

// applyAcceptance is the delivered part of the table.
func (c command) applyAcceptance(d domain.Dossier, result acceptanceDecision) (domain.Dossier, error) {
	if !result.repeated && (result.probeFailed || len(result.retryChecks) > 0) {
		stopped, err := dispatch.OnTrial(c.ctx, c.tx, d)
		if err != nil {
			return domain.Dossier{}, err
		}
		if stopped != nil {
			return c.leaveTrial(d, *stopped, true)
		}
	}
	var err error
	ready := false
	if !result.failed && result.basis != "" {
		ready, err = c.confirmationReadyWithReview(d, result.basis, result.review)
		if err != nil {
			return domain.Dossier{}, err
		}
	}
	if !result.failed && len(result.retryChecks) > 0 {
		if err := c.scheduleProbeRetry(d); err != nil {
			return domain.Dossier{}, err
		}
	}
	next := d
	if result.failed {
		next.State = domain.DossierRunning
		if result.rejection != nil {
			next.Approach = rejectReworkNote(*result.rejection, d)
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
		// The question whether this delivery may merge ends with it, or it would hold the rework.
		effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
		if err != nil {
			return domain.Dossier{}, err
		}
		for _, se := range effects {
			if awaitingSideEffectAuthorization(se, d) {
				if err := c.withdrawEffectAsks(se, domain.AboutAuthorization); err != nil {
					return domain.Dossier{}, err
				}
			}
		}
		if saved, err = c.tx.Dossier(c.ctx, d.ID); err != nil {
			return domain.Dossier{}, err
		}
		switch {
		case result.blockingReview:
			return c.routeAcceptanceFailure(saved, result, domain.WakeReviewBlock, "review round ended without publication approval")
		case result.probeFailed:
			if result.repeatWorker != "" {
				message, err := c.workerLastMessage(domain.Run{ID: result.repeatWorker, DossierID: &saved.ID})
				if err != nil {
					return domain.Dossier{}, err
				}
				ev := ruleEvent{domain.WakeWorkerStopped, result.repeatWorker,
					"A required check failed again after the worker kept the patch unchanged. Its last message: " + message}
				return c.applyRule(saved, ev, nil)
			}
			if result.repeated {
				if _, atCap := dispatch.Failures(domain.WakeAcceptanceFailure, saved, nil); !atCap {
					return c.holdForSupervisor(saved, domain.AboutEscalation, "The required check failed again after being reopened")
				}
			}
			return c.routeAcceptanceFailure(saved, result, domain.WakeAcceptanceFailure, "required acceptance probe failed")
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
	// then would block reconcileDelivery's merge scheduling, stalling a delivery
	// the flake itself does not hold up.
	if len(result.flakyChecks) > 0 {
		if d, err = c.noteFlakyChecks(d, result.flakyChecks, result.flakyReceipts); err != nil {
			return domain.Dossier{}, err
		}
	}
	return c.confirmDelivery(d, result.basis, result.evidence)
}

// routeAcceptanceFailure gives the first failed delivery back to its writer when ordinary
// rework can start. The existing wake path owns subsequent failures and supervisor holds.
func (c command) routeAcceptanceFailure(d domain.Dossier, result acceptanceDecision, cause domain.WakeCause, detail string) (domain.Dossier, error) {
	_, atCap := dispatch.Failures(cause, d, nil)
	if result.failedBefore || result.repeated || atCap || d.Operation() != "" ||
		(cause == domain.WakeReviewBlock && result.rejection == nil) ||
		d.WaitingOn == domain.WaitL2 || d.WaitingOn == domain.WaitL3 || d.WaitingOn == domain.WaitHuman || d.WaitingOn == domain.WaitBudget {
		return d, c.noteWakeTrigger(d, cause, detail)
	}
	facts, err := dispatch.WaitFacts(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	switches, err := c.l2Switches()
	if err != nil {
		return d, err
	}
	off, err := c.l2OffFor(d, switches)
	if err != nil {
		return d, err
	}
	if off != "" || d.Hold(domain.RunWorker, facts).WaitingOn != domain.WaitNone {
		return d, c.noteWakeTrigger(d, cause, detail)
	}
	failure := domain.FailureOther
	var runIDs []domain.ID
	if writer := dispatch.LastLeasedWorker(result.review.Runs); writer != nil && writer.IntentRev == d.Intent.Rev {
		runIDs = []domain.ID{writer.ID}
	}
	c.actor = l0
	d, err = c.appendAttempt(d, domain.Attempt{
		Approach: d.Approach, RunIDs: runIDs, ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256},
		Verification: domain.Verification{Result: domain.VerificationFail},
		FailureClass: &failure, CountsAgainstBudget: failure.ConsumesBudget(),
		RouterStateVer: dispatch.RouterStateVer,
	}, string(failure))
	if err != nil {
		return d, err
	}
	ev := c.event(domain.EventReworkDecided, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.ReasonCode = firstAcceptancePatch
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return d, err
	}
	return c.resumeWorkerWithApproach(d, domain.RunFromRework, firstAcceptancePatchBrief(d))
}

func firstAcceptancePatchBrief(d domain.Dossier) string {
	const answer = "If the check or review is wrong, contradicts the goal, or fails on the base too, leave the delivery unchanged and explain why with evidence."
	return strings.TrimSpace(answer + "\n" + d.Approach)
}

func firstAcceptancePatchPending(rows []domain.AuditRow) bool {
	for _, row := range slices.Backward(rows) {
		switch row.Kind {
		case domain.EventReworkDecided:
			return row.Detail.ReasonCode == firstAcceptancePatch
		case domain.EventIntentRevised, domain.EventDossierReopened:
			return false
		}
		if dispatch.DeliveryEvent(row) || dispatch.DeliveryWithdrawn(row) {
			return false
		}
	}
	return false
}

const flakyCheckRootCause = "pre_merge_probe_flaky:"

// noteFlakyChecks records one audit event per required check that failed once
// on this delivery and then passed on L0's one re-run (SPEC §4.5): the
// delivery proceeds normally, and the check is flagged as a finding for L3 to fix the test. This
// is a passive record, not an Ask: nothing about a flaky test needs anyone's decision, and only an
// open Ask holds dispatch or reaches the person first (domain.Ask.NeedsPerson), so the mark must never become one. Dedupes per (dossier, check id) against the
// dossier's own audit trail, so a repeat evaluation of the same delivery never records the same
// check twice.
func (c command) noteFlakyChecks(d domain.Dossier, checks []domain.ID, receipts map[domain.ID][]domain.ID) (domain.Dossier, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeFlakyNoted}})
	if err != nil {
		return domain.Dossier{}, err
	}
	noted := make(map[string]bool, len(rows))
	for _, row := range rows {
		noted[row.Detail.ReasonCode] = true
	}
	for _, checkID := range checks {
		key := flakyCheckRootCause + string(checkID)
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
	if d.WaitingOn.Fleet() {
		return d, nil
	}
	if d.WaitingOn == domain.WaitExternal {
		row, err := c.lastRecordedWait(d.ID)
		if err != nil || row != nil && row.Detail.ReasonCode == domain.ScopedBaseRed {
			// The verifier clears this wait when it queues against a different base.
			return d, err
		}
	}
	return c.refreshWait(d)
}

func (c command) confirmationReady(d domain.Dossier, basis domain.ConfirmBasis) (bool, error) {
	var review dispatch.DeliveryReviewStatus
	var err error
	review, err = dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil {
		return false, err
	}
	return c.confirmationReadyWithReview(d, basis, review)
}

func (c command) confirmationReadyWithReview(d domain.Dossier, basis domain.ConfirmBasis, review dispatch.DeliveryReviewStatus) (bool, error) {
	if review.Failed || d.WaitingOn == domain.WaitL2 || d.WaitingOn == domain.WaitL3 {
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
	} else if passed, err := dispatch.DeliveryChecksPass(c.ctx, c.tx, d); err != nil || !passed {
		return false, err // the landing did not wait for the verifier run
	}
	return c.unblocked(d, domain.RunMerge)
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
	if err := c.withdrawEndedAsks(&next.ID); err != nil {
		return domain.Dossier{}, err
	}
	return next, c.reconcileDependents(d.ID)
}

// ownDelivery reports whether the current delivery is a human's own commit: one observed on an
// ordinary branch rather than produced by a fleet run, so no worker wrote it and no verifier ran it.
// Content changed on the external system is nobody's own commit, wherever it was observed since.
func (c command) ownDelivery(d domain.Dossier) (bool, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil || dispatch.DeliveredOutside(rows) {
		return false, err
	}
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
