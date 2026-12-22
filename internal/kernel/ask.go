package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

func hasText(s string) bool { return strings.TrimSpace(s) != "" }

func askDuration(kind domain.AskKind) time.Duration {
	switch kind {
	case domain.AskAuthorization, domain.AskIrreversibleRisk:
		return 24 * time.Hour
	case domain.AskProductTradeoff:
		return 48 * time.Hour
	case domain.AskFieldAcceptance:
		return 72 * time.Hour
	default:
		return 0
	}
}

func (s *service) OpenAsk(ctx context.Context, actor domain.Principal, req AskRequest) (domain.Ask, error) {
	if !canPlan(actor) && actor.Kind != domain.PrincipalRun && actor != l0 {
		return domain.Ask{}, ErrForbidden
	}
	duration := askDuration(req.Kind)
	if duration == 0 || !hasText(req.Question) || len(req.DossierIDs) == 0 {
		return domain.Ask{}, invalid("Ask requires a kind, question and applicable dossiers")
	}
	if req.TimeoutDefault == "" {
		req.TimeoutDefault = domain.TimeoutKeepWaiting
	}
	if req.TimeoutDefault != domain.TimeoutPark && req.TimeoutDefault != domain.TimeoutKeepWaiting && req.TimeoutDefault != domain.TimeoutRouteToDeputy {
		return domain.Ask{}, invalid("unsupported Ask timeout behavior")
	}
	if strings.HasPrefix(req.RootCauseKey, escalationPrefix) && !hasText(req.UniquelyHuman) {
		return domain.Ask{}, invalid("an escalation Ask requires uniquely_human: what only a human knows that would change the decision")
	}
	if strings.HasPrefix(req.RootCauseKey, spotCheckPrefix) ||
		strings.HasPrefix(req.RootCauseKey, deliverySpotCheckPrefix) ||
		strings.HasPrefix(req.RootCauseKey, consolidateIntentPrefix) {
		return domain.Ask{}, ErrForbidden
	}
	if req.Tier != "" && req.Tier.Rank() == 3 {
		return domain.Ask{}, invalid("unknown inbox tier")
	}
	options := append([]string{}, req.Options...)
	seen := make(map[string]bool)
	for _, option := range options {
		if !hasText(option) || seen[option] {
			return domain.Ask{}, invalid("Ask options must be distinct and nonempty")
		}
		seen[option] = true
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Ask, error) {
		ask := domain.Ask{
			Kind: req.Kind, Addressee: req.Addressee, DossierIDs: domain.OrderedIDs(req.DossierIDs),
			RootCauseKey: req.RootCauseKey, Question: req.Question, Options: options, UniquelyHuman: req.UniquelyHuman,
			Deadline: c.at.Add(duration), TimeoutDefault: req.TimeoutDefault, Tier: req.Tier,
			State: domain.AskOpen, OpenedAt: c.at,
		}
		if req.Deadline != nil {
			ask.Deadline = utc(*req.Deadline)
		}
		if !ask.Deadline.After(c.at) {
			return domain.Ask{}, invalid("Ask deadline must be in the future")
		}
		if ask.Tier == "" {
			ask.Tier = inbox.EffectiveAskTier(ask, c.at)
		}
		if err := c.validateEscalation(ask); err != nil {
			return domain.Ask{}, err
		}
		if err := c.prepareAsk(&ask); err != nil {
			return domain.Ask{}, err
		}
		return c.openAsk(ask)
	})
}

// escalationPrefix keys the human-context escalation (EVHI) of a held side effect. The kernel emits
// the Hold first and makes no model call; an agent then composes this Ask, which must name the
// held operation and say what only a human knows (uniquely_human). Its Options are the alternatives.
const escalationPrefix = "human_context_escalation:"

func (c command) validateEscalation(ask domain.Ask) error {
	op, ok := strings.CutPrefix(ask.RootCauseKey, escalationPrefix)
	if !ok {
		return nil
	}
	if len(ask.DossierIDs) != 1 {
		return invalid("an escalation Ask concerns exactly one dossier")
	}
	se, err := c.tx.SideEffect(c.ctx, domain.Hash(op))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err != nil || se.DossierID != ask.DossierIDs[0] || se.State != domain.SideEffectFenceRejected || se.HeldPredicate == "" {
		return invalid("an escalation Ask must answer a policy Hold on this dossier")
	}
	return nil
}

func (c command) prepareAsk(ask *domain.Ask) error {
	if strings.HasPrefix(ask.RootCauseKey, sideEffectAuthorizationPrefix) && c.actor != l0 {
		if c.actor.Kind != domain.PrincipalHuman || ask.Kind != domain.AskAuthorization || len(ask.DossierIDs) != 1 {
			return ErrForbidden
		}
		d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
		if err != nil {
			return err
		}
		if c.actor.ID != d.Owner || (ask.Addressee != "" && ask.Addressee != d.Owner) {
			return ErrForbidden
		}
	}
	if c.actor.Kind == domain.PrincipalRun {
		run, err := c.tx.Run(c.ctx, c.actor.ID)
		if err != nil {
			return err
		}
		if run.EndedAt != nil || run.DossierID == nil || len(ask.DossierIDs) != 1 || ask.DossierIDs[0] != *run.DossierID {
			return ErrForbidden
		}
		d, err := c.tx.Dossier(c.ctx, *run.DossierID)
		if err != nil {
			return err
		}
		if d.Intent.Rev != run.IntentRev || d.State == domain.DossierParked {
			return ErrForbidden
		}
	}
	var defaultOwner domain.ID
	for _, id := range ask.DossierIDs {
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		if domain.TerminalState(d.State) {
			return invalid("cannot open an Ask on a terminal dossier")
		}
		if ask.Addressee == "" && defaultOwner != "" && defaultOwner != d.Owner {
			return invalid("Ask for multiple owners requires an addressee")
		}
		defaultOwner = d.Owner
	}
	if ask.Addressee == "" {
		ask.Addressee = defaultOwner
	}
	if !hasText(string(ask.Addressee)) || ask.Addressee == l0.ID {
		return invalid("Ask requires a human addressee")
	}
	return nil
}

func sameQuestion(a, b domain.Ask) bool {
	return a.RootCauseKey == b.RootCauseKey && a.Addressee == b.Addressee &&
		a.Kind == b.Kind && a.Question == b.Question && slices.Equal(a.Options, b.Options)
}

func sameMergeAuthorizationAsk(a, b domain.Ask) bool {
	return a.Kind == domain.AskAuthorization && b.Kind == a.Kind && a.Addressee == b.Addressee &&
		strings.HasPrefix(a.RootCauseKey, sideEffectAuthorizationPrefix) && a.RootCauseKey == b.RootCauseKey &&
		slices.Equal(a.DossierIDs, b.DossierIDs)
}

func (c command) openAsk(ask domain.Ask) (domain.Ask, error) {
	if ask.RootCauseKey != "" {
		asks, err := c.tx.Asks(c.ctx, nil)
		if err != nil {
			return domain.Ask{}, err
		}
		for _, existing := range asks {
			if existing.State != domain.AskOpen {
				continue
			}
			if sameMergeAuthorizationAsk(ask, existing) {
				return existing, nil
			}
			if !c.at.Before(existing.Deadline) || existing.TimeoutDefault != ask.TimeoutDefault || !sameQuestion(existing, ask) {
				continue
			}
			joined := existing
			joined.DossierIDs = domain.OrderedIDs(append(slices.Clone(existing.DossierIDs), ask.DossierIDs...))
			if ask.Deadline.Before(joined.Deadline) {
				joined.Deadline = ask.Deadline
			}
			if ask.Tier.Rank() < joined.Tier.Rank() {
				joined.Tier = ask.Tier
			}
			if slices.Equal(joined.DossierIDs, existing.DossierIDs) &&
				joined.Deadline.Equal(existing.Deadline) && joined.Tier == existing.Tier {
				return existing, nil
			}
			ev := c.askEvent(joined, domain.EventAskOpened, "root_cause_aggregation")
			if err := c.tx.UpdateAsk(c.ctx, domain.AskOpen, joined, ev); err != nil {
				return domain.Ask{}, err
			}
			return joined, c.refreshAskDossiers(joined, "")
		}
	}
	return c.insertAsk(ask)
}

func (c command) insertAsk(ask domain.Ask) (domain.Ask, error) {
	ask.ID = c.s.ids.NewID()
	if err := c.tx.InsertAsk(c.ctx, ask, c.askEvent(ask, domain.EventAskOpened, "")); err != nil {
		return domain.Ask{}, err
	}
	// Pool sign-in challenges deliver the sign-in link directly in ReportLoginChallenge.
	if len(ask.DossierIDs) != 0 || !strings.HasPrefix(ask.RootCauseKey, loginAskRootCause("")) {
		if err := c.queueP0Push(domain.EntityAsk, ask.ID, domain.FirstIDPtr(ask.DossierIDs),
			ask.Addressee, inbox.EffectiveAskTier(ask, c.at), ask.Question); err != nil {
			return domain.Ask{}, err
		}
	}
	return ask, c.refreshAskDossiers(ask, "")
}

func (c command) askEvent(ask domain.Ask, kind domain.EventKind, reason string) domain.AuditRow {
	// domain.FirstIDPtr: a device-login authorization Ask (login.go) is pool-scoped, not
	// dossier-scoped, so DossierIDs can be empty, unlike every other Ask this package opens.
	ev := c.event(kind, domain.EntityAsk, ask.ID, domain.FirstIDPtr(ask.DossierIDs))
	ev.Detail.RelatedIDs = slices.Clone(ask.DossierIDs)
	ev.Detail.ReasonCode = reason
	return ev
}

func (c command) refreshAskDossiers(ask domain.Ask, skip domain.ID) error {
	for _, id := range ask.DossierIDs {
		if id == skip {
			continue
		}
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		d, err = c.refreshWait(d)
		if err != nil {
			return err
		}
		if err := c.touch(d); err != nil {
			return err
		}
	}
	return nil
}

// withdrawAsksOutlivedByCancel withdraws every open or timed-out Ask attached to
// cancelledID whose dossiers are now all terminal (confirmed or cancelled), so an
// ask such as "L2 unavailable … Retry the dossier?" does not outlive the dossier it
// was about. cancelledID has just been saved as cancelled by the caller, so it is
// skipped when refreshAskDossiers re-reads the ask's dossiers. skipAskID excludes one
// Ask the caller is already closing itself in this transaction (e.g. AnswerAsk cancelling
// a rework-cap Ask's own dossier), so this does not race it with a conflicting CAS.
func (c command) withdrawAsksOutlivedByCancel(cancelledID, skipAskID domain.ID) error {
	asks, err := c.tx.Asks(c.ctx, &cancelledID)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if ask.ID == skipAskID {
			continue
		}
		if ask.State != domain.AskOpen && ask.State != domain.AskTimedOut {
			continue
		}
		allTerminal := true
		for _, id := range ask.DossierIDs {
			if id == cancelledID {
				continue
			}
			d, err := c.tx.Dossier(c.ctx, id)
			if err != nil {
				return err
			}
			if !domain.TerminalState(d.State) {
				allTerminal = false
				break
			}
		}
		if !allTerminal {
			continue
		}
		if _, err := c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, cancelledID); err != nil {
			return err
		}
	}
	return nil
}

func waitingForAsk(asks []domain.Ask) bool {
	return blockingAsk(asks, "") != nil
}

// An empty dossier ID means the caller already scoped the Ask history.
func blockingAsk(asks []domain.Ask, dossierID domain.ID) *domain.Ask {
	for i := range asks {
		ask := &asks[i]
		if (dossierID != "" && !slices.Contains(ask.DossierIDs, dossierID)) || !domain.AskBlocksWork(*ask) {
			continue
		}
		if ask.State == domain.AskOpen {
			return ask
		}
		if ask.State == domain.AskTimedOut && ask.TimeoutDefault == domain.TimeoutKeepWaiting {
			superseded := slices.ContainsFunc(asks, func(other domain.Ask) bool {
				return (dossierID == "" || slices.Contains(other.DossierIDs, dossierID)) &&
					other.ID != ask.ID && ask.ClosedAt != nil && !other.OpenedAt.Before(*ask.ClosedAt) &&
					(sameQuestion(*ask, other) || sameMergeAuthorizationAsk(*ask, other)) &&
					(other.State == domain.AskAnswered || other.State == domain.AskWithdrawn)
			})
			if !superseded {
				return ask
			}
		}
	}
	return nil
}

func (c command) solicitedAsk(id, dossier domain.ID) (domain.Ask, error) {
	ask, err := c.tx.Ask(c.ctx, id)
	if err != nil {
		return domain.Ask{}, err
	}
	if c.actor.Kind != domain.PrincipalHuman || ask.Addressee != c.actor.ID || !slices.Contains(ask.DossierIDs, dossier) {
		return domain.Ask{}, ErrForbidden
	}
	if ask.State != domain.AskOpen || c.at.Before(ask.OpenedAt) || !c.at.Before(ask.Deadline) {
		return domain.Ask{}, store.ErrConflict
	}
	if ask.Kind == domain.AskAuthorization {
		return domain.Ask{}, authorizationAskVerdictError(ask.ID)
	}
	return ask, nil
}

func authorizationAskVerdictError(id domain.ID) error {
	return invalid(fmt.Sprintf("authorization Ask requires an option. To approve, run `teuet ask answer --ask %s --option approve`", id))
}

func (s *service) AnswerAsk(ctx context.Context, actor domain.Principal, req AskAnswer) (domain.Ask, error) {
	if actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3 {
		return domain.Ask{}, ErrForbidden
	}
	token := req.ActionToken
	req.ActionToken = ""
	mark, err := actionMark(token, req)
	if err != nil {
		return domain.Ask{}, err
	}
	return write(ctx, s, actor, func(c command) (domain.Ask, error) {
		ask, err := c.tx.Ask(ctx, req.AskID)
		if err != nil {
			return domain.Ask{}, err
		}
		grant, err := c.requireAnswerer(ask, req)
		if err != nil {
			return domain.Ask{}, err
		}
		if prior, err := c.priorAction(mark); prior != nil || err != nil {
			return ask, err
		}
		c.mark = mark
		c.answer = grant
		var option *string
		if req.Option != "" {
			option = &req.Option
		}
		deliverySpotCheck := strings.HasPrefix(ask.RootCauseKey, deliverySpotCheckPrefix)
		if ask.State == domain.AskAnswered && sameOptional(option, ask.AnswerOption) &&
			(sameOptional(req.VerdictID, ask.AnswerVerdict) || (deliverySpotCheck && option != nil && req.VerdictID == nil)) {
			return ask, nil
		}
		if ask.State != domain.AskOpen || !c.at.Before(ask.Deadline) || c.at.Before(ask.OpenedAt) {
			return domain.Ask{}, store.ErrConflict
		}
		if (option == nil && req.VerdictID == nil) || (option != nil && !slices.Contains(ask.Options, *option)) {
			return domain.Ask{}, invalid("Ask answer requires a listed option or applicable verdict")
		}
		if deliverySpotCheck {
			if option == nil || req.VerdictID != nil {
				return domain.Ask{}, invalid("delivery spot check requires approve or reject")
			}
			return c.answerDeliverySpotCheck(ask, domain.Decision(*option))
		}
		if req.VerdictID != nil {
			if err := c.validateAskVerdict(ask, *req.VerdictID); err != nil {
				return domain.Ask{}, err
			}
		}
		if err := c.answerVerdictSpotCheck(ask, option); err != nil {
			return domain.Ask{}, err
		}
		if option != nil {
			if opID, state, ok := irreversibleAskResolution(ask, *option); ok {
				if _, err := c.resolveSideEffect(opID, state, "", "ask_answered:"+*option); err != nil {
					return domain.Ask{}, err
				}
			}
		}
		// Resume and steer reactivate share reactivate: a retained delivery is
		// re-evaluated there even over the cap, and a new run is still refused.
		closed, err := c.closeAsk(ask, domain.AskAnswered, option, req.VerdictID, req.VerdictID == nil && grant == nil, "")
		if err != nil {
			return domain.Ask{}, err
		}
		// answerL3Hold runs after the Ask is already closed, not before: dispatch refuses to
		// queue a run while this dossier has an open Ask (SPEC §4.2), and a rework-cap or
		// wake-budget/escalate-intent retry's whole point is to queue one.
		if option != nil {
			if err := c.answerL3Hold(ask, *option); err != nil {
				return domain.Ask{}, err
			}
		}
		return closed, nil
	})
}

func (c command) validateAskVerdict(ask domain.Ask, id domain.ID) error {
	if ask.Kind == domain.AskAuthorization {
		return authorizationAskVerdictError(ask.ID)
	}
	for _, dossier := range ask.DossierIDs {
		d, err := c.tx.Dossier(c.ctx, dossier)
		if err != nil {
			return err
		}
		verdicts, err := c.tx.Verdicts(c.ctx, dossier)
		if err != nil {
			return err
		}
		for _, v := range verdicts {
			if v.ID == id && v.Principal == c.actor && v.Provenance == domain.VerdictHuman &&
				v.IntentRev == d.Intent.Rev && v.DeniedAt == nil && !v.CreatedAt.Before(ask.OpenedAt) {
				return nil
			}
		}
	}
	return invalid("verdict does not answer this Ask")
}

func (s *service) WithdrawAsk(ctx context.Context, actor domain.Principal, id domain.ID) (domain.Ask, error) {
	if !canPlan(actor) && actor != l0 {
		return domain.Ask{}, ErrForbidden
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Ask, error) {
		ask, err := c.tx.Ask(ctx, id)
		if err != nil {
			return domain.Ask{}, err
		}
		if actor != l0 && (actor.Kind != domain.PrincipalHuman || actor.ID != ask.Addressee) {
			rows, err := c.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskOpened}})
			if err != nil {
				return domain.Ask{}, err
			}
			openedByActor := slices.ContainsFunc(rows, func(ev domain.AuditRow) bool {
				return ev.EntityID == ask.ID && ev.Actor == actor && ev.Detail.ReasonCode == ""
			})
			if !openedByActor {
				return domain.Ask{}, ErrForbidden
			}
		}
		if ask.State == domain.AskWithdrawn {
			return ask, nil
		}
		if ask.State != domain.AskOpen {
			return domain.Ask{}, store.ErrConflict
		}
		return c.closeAsk(ask, domain.AskWithdrawn, nil, nil, false, "")
	})
}

// delegatedAnswerCode marks an ask.answered event an L3 recorded under an acceptance grant.
const delegatedAnswerCode = "l3_delegated_answer"

type delegatedAnswer struct {
	grant  domain.ID
	reason string
}

// requireAnswerer lets the Ask's addressee answer it. The L3 of that owner may choose
// rerun_check on a post-merge regression Ask: that runs the check again and decides nothing.
// It may choose the other options only under an acceptance grant that would let its approval
// confirm the item (SPEC §4.5); that answer is returned so it is recorded with the grant.
func (c command) requireAnswerer(ask domain.Ask, req AskAnswer) (*delegatedAnswer, error) {
	if c.actor.Kind == domain.PrincipalHuman {
		if c.actor.ID != ask.Addressee {
			return nil, ErrForbidden
		}
		return nil, nil
	}
	owner, err := resolveL3Owner(c.ctx, c.tx, c.actor, "", c.at)
	if err != nil {
		return nil, err
	}
	if owner != ask.Addressee || req.VerdictID != nil || !strings.HasPrefix(ask.RootCauseKey, postMergeRegressionRootCause) {
		return nil, ErrForbidden
	}
	if req.Option == postMergeRerunOption {
		return nil, nil
	}
	grant, err := c.answeringGrant(ask)
	if err != nil {
		return nil, err
	}
	if grant == "" {
		return nil, ErrForbidden
	}
	if !hasText(req.Reason) {
		return nil, invalid("an L3 answering under a grant must give a reason")
	}
	return &delegatedAnswer{grant: grant, reason: strings.TrimSpace(req.Reason)}, nil
}

// answeringGrant finds, among the acting L3's own grants, one that would let its approval
// confirm the Ask's item; "" when there is none.
func (c command) answeringGrant(ask domain.Ask) (domain.ID, error) {
	if len(ask.DossierIDs) != 1 {
		return "", nil
	}
	d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
	if err != nil {
		return "", err
	}
	effects, err := c.tx.SideEffects(c.ctx, &d.ID)
	if err != nil {
		return "", err
	}
	risk := domain.DeriveRisk(d, hasIrreversibleEffect(effects))
	grants, err := c.tx.Grants(c.ctx, &c.actor.ID)
	if err != nil {
		return "", err
	}
	for _, grant := range grants {
		if ok, err := c.grantAccepts(grant, c.actor.ID, d, risk, c.at); err != nil || ok {
			return grant.ID, err
		}
	}
	return "", nil
}

// answerL3Hold applies the dossier-level consequence of answering a rework-cap, wake-budget,
// or escalate-intent L3 hold Ask (SPEC §4.2, §4.5): these are the owner's only channel while
// the dossier sits on a silent WaitL3 hold, so the answer must act, not just record (dossier
// goal id-U2HCKQ2SJ7B5XP2A6VCVAOFDVD). Every other Ask kind is unaffected.
func (c command) answerL3Hold(ask domain.Ask, option string) error {
	if len(ask.DossierIDs) != 1 {
		return nil
	}
	switch {
	case strings.HasPrefix(ask.RootCauseKey, reworkCapAskPrefix):
		return c.answerReworkCapAsk(ask.ID, ask.DossierIDs[0], option)
	case strings.HasPrefix(ask.RootCauseKey, l2WakeBudgetAskPrefix), strings.HasPrefix(ask.RootCauseKey, escalateIntentAskPrefix):
		if option != "retry" {
			return nil
		}
		d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
		if err != nil {
			return err
		}
		return c.answerL3HoldRetry(d)
	case strings.HasPrefix(ask.RootCauseKey, postMergeRegressionRootCause):
		return c.answerPostMergeRegression(ask, option)
	case strings.HasPrefix(ask.RootCauseKey, fixForwardNoNewTestAskPrefix):
		if option != "acknowledge" {
			return nil
		}
		d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
		if err != nil {
			return err
		}
		// Acknowledging only clears the hold: there is no new test to run, so nothing is
		// re-dispatched (unlike answerL3HoldRetry). The owner's next move is an Approve
		// verdict (acceptEscalated) or a goal_acceptance steer that adds a genuinely new check.
		_, err = c.setWaiting(d, domain.WaitNone, "fix_forward_acknowledged")
		return err
	default:
		return nil
	}
}

// answerReworkCapAsk applies a rework-cap Ask's answer (fleet.go escalateReworkCap):
// "retry" clears the hold and runs one more attempt on the existing approach, same as a
// wake-budget or escalate-intent retry (answerL3HoldRetry); "cancel" cancels the dossier
// through the same effect the "cancel" steer command takes (lifecycle.go SteerCancel), since
// this Ask is the owner's only channel while rework is capped.
func (c command) answerReworkCapAsk(askID, dossierID domain.ID, option string) error {
	d, err := c.tx.Dossier(c.ctx, dossierID)
	if err != nil {
		return err
	}
	switch option {
	case "retry":
		return c.answerL3HoldRetry(d)
	case "cancel":
		return c.cancelReworkCapDossier(d, askID)
	default:
		return nil
	}
}

// cancelReworkCapDossier cancels a dossier whose owner declined to retry a spent rework
// budget: revoke its runs, move it to cancelled, and withdraw any other Ask that only
// applied while it was live, mirroring the "cancel" steer effect (lifecycle.go SteerCancel,
// SPEC §2.6). askID is this rework-cap Ask's own id: AnswerAsk closes it itself right after,
// so it is excluded here to avoid racing that with a conflicting CAS.
func (c command) cancelReworkCapDossier(d domain.Dossier, askID domain.ID) error {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return nil
	}
	if err := c.revokeRuns(d.ID, "cancelled"); err != nil {
		return err
	}
	next := d
	next.State, next.ParkReason = domain.DossierCancelled, nil
	saved, err := c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "cancelled"})
	if err != nil {
		return err
	}
	return c.withdrawAsksOutlivedByCancel(saved.ID, askID)
}

func (c command) closeAsk(ask domain.Ask, state domain.AskState, option *string, verdict *domain.ID, humanAction bool, skip domain.ID) (domain.Ask, error) {
	return c.closeAskWithReason(ask, state, option, verdict, humanAction, skip, "")
}

func (c command) closeAskWithReason(ask domain.Ask, state domain.AskState, option *string, verdict *domain.ID, humanAction bool, skip domain.ID, reason string) (domain.Ask, error) {
	previous := ask.State
	ask.State, ask.AnswerOption, ask.AnswerVerdict = state, option, verdict
	at := later(c.at, ask.OpenedAt)
	ask.ClosedAt = &at
	kind := domain.EventAskAnswered
	if state == domain.AskWithdrawn {
		kind = domain.EventAskWithdrawn
	}
	ev := c.askEvent(ask, kind, reason)
	ev.Detail.HumanIntervention = humanAction
	ev.Detail.Action = c.mark
	if c.answer != nil {
		ev.Detail.ReasonCode = delegatedAnswerCode
		ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, c.answer.grant)
		ev.Detail.Changes, _ = fieldChange[any](nil, "reason", nil, c.answer.reason)
	}
	if verdict != nil {
		ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, *verdict)
	}
	if err := c.tx.UpdateAsk(c.ctx, previous, ask, ev); err != nil {
		return domain.Ask{}, err
	}
	return ask, c.refreshAskDossiers(ask, skip)
}

// withdrawReworkCapAsk withdraws any open or timed-out rework-cap Ask on dossierID with
// reason once the hold is resolved or the item is confirmed, cancelled, or folded (SPEC §4.5).
func (c command) withdrawReworkCapAsk(dossierID domain.ID, reason string) error {
	asks, err := c.tx.Asks(c.ctx, &dossierID)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if (ask.State != domain.AskOpen && ask.State != domain.AskTimedOut) ||
			!strings.HasPrefix(ask.RootCauseKey, reworkCapAskPrefix) {
			continue
		}
		if _, err := c.closeAskWithReason(ask, domain.AskWithdrawn, nil, nil, false, dossierID, reason); err != nil {
			return err
		}
	}
	return nil
}
