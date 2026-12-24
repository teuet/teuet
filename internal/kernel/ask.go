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
	if req.Work != nil {
		if req.RootCauseKey != "" {
			return domain.Ask{}, invalid("work request sets its own root cause")
		}
		return plannerWrite(ctx, s, actor, func(c command) (domain.Ask, error) {
			ask, w, err := c.prepareWorkRequest(req)
			if err != nil {
				return domain.Ask{}, err
			}
			changes, err := fieldChange[any](nil, workRequestField, nil, w)
			if err != nil {
				return domain.Ask{}, err
			}
			return c.insertAskWithChanges(ask, changes)
		})
	}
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
	for _, prefix := range reservedAskRootCausePrefixes {
		if strings.HasPrefix(req.RootCauseKey, prefix) {
			return domain.Ask{}, fmt.Errorf("%w: Ask root cause prefix %q is reserved for the kernel", ErrForbidden, prefix)
		}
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

// reservedAskRootCausePrefixes lists every Ask RootCauseKey prefix under which the kernel
// itself opens an Ask, because L0 also uses these keys to detect duplicates, not only in the
// answer or wait path. Callers of OpenAsk may not use them; only L0 opens them via
// command.openAsk.
//
// Two kernel-handled prefixes stay out of this list because callers open them legitimately
// and validateEscalation / prepareAsk enforce their rules:
//   - human_context_escalation: (escalationPrefix)
//   - side_effect_authorization: (sideEffectAuthorizationPrefix)
var reservedAskRootCausePrefixes = []string{
	commentAsk,
	domain.RelayedSpotCheckAskPrefix,
	domain.ReworkCapAskPrefix,
	domain.L2WakeBudgetAskPrefix,
	domain.EscalateIntentAskPrefix,
	domain.PlatformRefusedAskPrefix,
	domain.UnknownModelAskPrefix,
	domain.PostMergeRegressionAskPrefix,
	domain.ExternalChangeAskPrefix,
	domain.WorkRequestAskPrefix,
	domain.WorkRequestBackAskPrefix,
	outcomeUnknownAskPrefix,
	loginAskRootCausePrefix,
	nodeUpgradeAvailableAskPrefix,
	nodeUpgradeRollbackAskPrefix,
	l3AttentionAskPrefix,
	mergeScopeAskPrefix,
	mergeRetryLimitAskPrefix,
	l2UnavailableAskPrefix,
}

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
	return c.insertAskWithChanges(ask, nil)
}

func (c command) insertAskWithChanges(ask domain.Ask, changes []domain.FieldChange) (domain.Ask, error) {
	ask.ID = c.s.ids.NewID()
	ev := c.askEvent(ask, domain.EventAskOpened, "")
	ev.Detail.Changes = changes
	if err := c.tx.InsertAsk(c.ctx, ask, ev); err != nil {
		return domain.Ask{}, err
	}
	if supervisorQuestion(ask) {
		asks := []domain.Ask{ask}
		if err := routeAsks(c.ctx, c.tx, asks, c.at); err != nil {
			return domain.Ask{}, err
		}
		if asks[0].OwnerReason != "" {
			route := c
			route.actor = l0
			routed, err := route.transferAsk(ask, asks[0].OwnerReason)
			if err != nil {
				return domain.Ask{}, err
			}
			ask = routed
		} else {
			ask = asks[0]
		}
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

// withdrawEndedAsks withdraws every open or timed-out Ask whose items have all ended. The caller
// names the item it just ended. Without one, the sweep applies the rule to every Ask opened before
// its items ended. An Ask opened later is about what the end left behind and stays. So does a
// relayed spot check, and an Ask about a side effect whose outcome is unknown.
func (c command) withdrawEndedAsks(ended *domain.ID) error {
	asks, err := c.tx.Asks(c.ctx, ended)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if (ask.State != domain.AskOpen && ask.State != domain.AskTimedOut) || len(ask.DossierIDs) == 0 ||
			strings.HasPrefix(ask.RootCauseKey, domain.RelayedSpotCheckAskPrefix) ||
			strings.HasPrefix(ask.RootCauseKey, domain.WorkRequestBackAskPrefix) {
			continue
		}
		outlived, err := c.askOutlived(ask, ended == nil)
		if err != nil {
			return err
		}
		if !outlived {
			continue
		}
		// The items have ended, so none has a wait to refresh or activity to record.
		if _, err := c.recordClosedAsk(ask, domain.AskWithdrawn, nil, nil, false, "obsolete"); err != nil {
			return err
		}
	}
	return nil
}

// askOutlived reports whether every item of ask has ended and no side effect it asks about has an
// unknown outcome. For the sweep, the Ask must also be older than the end of its last item.
func (c command) askOutlived(ask domain.Ask, sweep bool) (bool, error) {
	predates := !sweep
	for _, id := range ask.DossierIDs {
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil || !domain.TerminalState(d.State) {
			return false, err
		}
		effects, err := c.tx.SideEffects(c.ctx, &d.ID)
		if err != nil || slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
			return se.State == domain.SideEffectOutcomeUnknown && strings.Contains(ask.RootCauseKey, string(se.OpID))
		}) {
			return false, err
		}
		if !predates {
			at, err := c.endedAt(d)
			if err != nil {
				return false, err
			}
			predates = ask.OpenedAt.Before(at)
		}
	}
	return predates, nil
}

// endedAt returns when the ended item d was confirmed or cancelled. Nothing follows an end, so
// that is its last state change; the zero time means the ledger does not say.
func (c command) endedAt(d domain.Dossier) (time.Time, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil || len(rows) == 0 {
		return time.Time{}, err
	}
	return rows[len(rows)-1].At, nil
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
		if ask.State == domain.AskTimedOut && ask.TimeoutDefault == domain.TimeoutKeepWaiting &&
			!strings.HasPrefix(ask.RootCauseKey, domain.WorkRequestAskPrefix) {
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
		if req.ToOwner {
			if actor.Kind != domain.PrincipalL3 && (c.planner == nil || c.planner.Mode != domain.L3Hosted) {
				return domain.Ask{}, ErrForbidden
			}
			owner, err := resolveL3Owner(ctx, c.tx, actor, "", c.at)
			if err != nil {
				return domain.Ask{}, err
			}
			if owner != ask.Addressee {
				return domain.Ask{}, ErrForbidden
			}
			if !hasText(req.Reason) || req.Option != "" || req.VerdictID != nil || token != "" {
				return domain.Ask{}, invalid("--to-owner requires a reason and no answer or action token")
			}
			asks := []domain.Ask{ask}
			if err := routeAsks(ctx, c.tx, asks, c.at); err != nil {
				return domain.Ask{}, err
			}
			if asks[0].SupervisorSince == nil {
				return domain.Ask{}, store.ErrConflict
			}
			return c.transferAsk(ask, strings.TrimSpace(req.Reason))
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
		if ask.State == domain.AskAnswered && sameOptional(option, ask.AnswerOption) && sameOptional(req.VerdictID, ask.AnswerVerdict) {
			return ask, nil
		}
		if strings.HasPrefix(ask.RootCauseKey, commentAsk) && slices.Contains([]string{"continue", "ask owner", "park"}, req.Option) {
			if err := c.requireCommentTarget(ask); err != nil {
				return domain.Ask{}, err
			}
		}
		if ask.State != domain.AskOpen || !c.at.Before(ask.Deadline) || c.at.Before(ask.OpenedAt) {
			return domain.Ask{}, store.ErrConflict
		}
		if (option == nil && req.VerdictID == nil) || (option != nil && !slices.Contains(ask.Options, *option)) {
			return domain.Ask{}, invalid("Ask answer requires a listed option or applicable verdict")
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
		var skip domain.ID
		if option != nil && domain.WorkRequestAsk(ask) {
			c.work, err = c.prepareWorkRequestAnswer(ask, req)
			if err != nil {
				return domain.Ask{}, err
			}
			if c.work != nil && c.work.createdID != nil && c.work.forDossier != nil {
				skip = c.work.forDossier.ID
			}
		}
		// Resume and steer reactivate share reactivate: a retained delivery is
		// re-evaluated there even over the cap, and a new run is still refused.
		closed, err := c.closeAsk(ask, domain.AskAnswered, option, req.VerdictID, req.VerdictID == nil && grant == nil, skip)
		if err != nil {
			return domain.Ask{}, err
		}
		if c.work != nil {
			if err := c.finishWorkRequestAnswer(closed, c.work); err != nil {
				return domain.Ask{}, err
			}
			closed.AnswerSummary = c.work.summary
		}
		// The Ask is closed first: dispatch queues no run while a blocking Ask is open.
		if option != nil {
			if err := c.applyAnswer(ask, *option, req.Reason); err != nil {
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
// It may answer retry on an escalate_intent or l2_wake_budget_exhausted Ask with its own
// token (it can end that hold with a steer anyway). It may choose the other options on a post-merge regression Ask, or retry on a rework_cap
// or platform_refused Ask (at most twice per goal revision), only under an acceptance grant that would let its
// approval confirm the item (SPEC §4.5); that answer is returned so it is recorded with the grant.
func (c command) requireWorkRequestNotTransferred(ask domain.Ask) error {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskRoutedToOwner}})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return row.EntityID == ask.ID && row.Actor != l0
	}) {
		return fmt.Errorf("%w: work request was transferred to %s and requires their answer", ErrForbidden, ask.Addressee)
	}
	return nil
}

func (c command) requireAnswerer(ask domain.Ask, req AskAnswer) (*delegatedAnswer, error) {
	if c.actor.Kind == domain.PrincipalHuman {
		if c.actor.ID != ask.Addressee {
			return nil, ErrForbidden
		}
		if c.planner != nil && domain.WorkRequestAsk(ask) {
			if err := c.requireWorkRequestNotTransferred(ask); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	owner, err := resolveL3Owner(c.ctx, c.tx, c.actor, "", c.at)
	if err != nil {
		return nil, err
	}
	if owner != ask.Addressee || req.VerdictID != nil {
		return nil, ErrForbidden
	}
	needsGrant := retryNeedsGrant(ask.RootCauseKey)
	switch {
	case domain.WorkRequestAsk(ask):
		return nil, c.requireWorkRequestNotTransferred(ask)
	case strings.HasPrefix(ask.RootCauseKey, commentAsk) && !strings.Contains(ask.RootCauseKey, ":owner:"):
		if req.Option != "park" {
			return nil, nil
		}
		return nil, ErrForbidden
	case isEscalated(ask.RootCauseKey):
		if req.Option != "retry" {
			return nil, ErrForbidden
		}
		return nil, c.checkL3RetryLimit(ask)
	case strings.HasPrefix(ask.RootCauseKey, domain.PostMergeRegressionAskPrefix):
		if req.Option == postMergeRerunOption {
			return nil, nil
		}
	case needsGrant:
		if req.Option != "retry" {
			return nil, ErrForbidden
		}
	default:
		return nil, ErrForbidden
	}
	grant, err := c.answeringGrant(ask)
	if err != nil {
		return nil, err
	}
	if grant == "" {
		return nil, fmt.Errorf("%w: missing acceptance grant; use --to-owner to transfer a question with the supervisor", ErrForbidden)
	}
	if !hasText(req.Reason) {
		return nil, invalid("an L3 answering under a grant must give a reason")
	}
	if needsGrant {
		if err := c.checkL3RetryLimit(ask); err != nil {
			return nil, err
		}
	}
	return &delegatedAnswer{grant: grant, reason: strings.TrimSpace(req.Reason)}, nil
}

// isEscalated reports whether the question says the item was escalated to the L3, which
// may answer its retry with its own token.
func isEscalated(key string) bool {
	return strings.HasPrefix(key, domain.EscalateIntentAskPrefix) || strings.HasPrefix(key, domain.L2WakeBudgetAskPrefix)
}

// retryNeedsGrant reports whether the L3 may answer retry only under a grant that would let its
// approval confirm the item.
func retryNeedsGrant(key string) bool {
	return strings.HasPrefix(key, domain.ReworkCapAskPrefix) || strings.HasPrefix(key, domain.PlatformRefusedAskPrefix)
}

func (c command) checkL3RetryLimit(ask domain.Ask) error {
	retries, err := c.l3ReworkRetries(ask.DossierIDs[0])
	if err != nil {
		return err
	}
	if retries >= 2 {
		return invalid("an L3 may retry an item at most twice per goal revision; the person has to decide or the goal has to change")
	}
	return nil
}

// l3ReworkRetries counts how many rework_cap, platform_refused, escalate_intent and l2_wake_budget_exhausted
// Ask retries an L3 has recorded for dossierID in its current goal revision.
func (c command) l3ReworkRetries(dossierID domain.ID) (int, error) {
	asks, err := c.tx.Asks(c.ctx, &dossierID)
	if err != nil {
		return 0, err
	}
	retryAsk := make(map[domain.ID]bool)
	for _, ask := range asks {
		if (retryNeedsGrant(ask.RootCauseKey) || isEscalated(ask.RootCauseKey)) &&
			ask.AnswerOption != nil && *ask.AnswerOption == "retry" {
			retryAsk[ask.ID] = true
		}
	}
	if len(retryAsk) == 0 {
		return 0, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		DossierID: &dossierID,
		Kinds:     []domain.EventKind{domain.EventAskAnswered, domain.EventIntentRevised, domain.EventDossierReopened},
	})
	if err != nil {
		return 0, err
	}
	count := 0
	for _, row := range rows {
		switch row.Kind {
		case domain.EventIntentRevised, domain.EventDossierReopened:
			count = 0
		case domain.EventAskAnswered:
			if row.Actor.Kind == domain.PrincipalL3 && retryAsk[row.EntityID] {
				count++
			}
		}
	}
	return count, nil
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
	grants, err := c.tx.Grants(c.ctx, &c.actor.ID)
	if err != nil {
		return "", err
	}
	for _, grant := range grants {
		if ok, err := c.grantAccepts(grant, c.actor.ID, d, c.at); err != nil || ok {
			return grant.ID, err
		}
	}
	return "", nil
}

// applyAnswer applies what an answered hold, operation or post-merge regression Ask means for
// its item (SPEC §4.5, §4.10). Every other Ask only records its answer.
func (c command) applyAnswer(ask domain.Ask, option, reason string) error {
	_, _, probeID, regression := parsePostMergeRegressionKey(ask.RootCauseKey)
	external := strings.HasPrefix(ask.RootCauseKey, domain.ExternalChangeAskPrefix)
	comments := strings.HasPrefix(ask.RootCauseKey, commentAsk)
	stopped := option == "deny" && strings.HasPrefix(ask.RootCauseKey, sideEffectAuthorizationPrefix) ||
		option == "park" && strings.HasPrefix(ask.RootCauseKey, outcomeUnknownAskPrefix)
	if len(ask.DossierIDs) != 1 || (!regression && !external && !comments && !stopped && !domain.HoldAsk(ask)) {
		return nil
	}
	d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
	switch {
	case err != nil || (!regression && domain.TerminalState(d.State)):
	case comments:
		return c.answerCommentAsk(d, ask, option, reason)
	case stopped:
		if d.Operation() != "" && d.State != domain.DossierParked {
			_, err = c.park(d, domain.ParkReason{Kind: domain.ParkSteer, Text: "The owner stopped the operation on " + d.Operation()}, domain.EventDetail{ReasonCode: "ask_answered:" + option})
		}
	case external && option == "acknowledge":
	case option == "park":
		_, err = c.park(d, domain.ParkReason{Kind: domain.ParkSteer, Text: "External change withdrawn by the owner"}, domain.EventDetail{ReasonCode: "ask_answered:park"})
	case regression && d.State == domain.DossierParked:
		// L2 stopped the item. The answer settles the check, so it continues.
		if _, err = c.reactivate(d, domain.EventDetail{ReasonCode: "ask_answered:" + option}); err == nil {
			err = c.applyAnswer(ask, option, reason)
		}
	case regression && option == postMergeRerunOption:
		// No disposition: a pass confirms the item, another failure opens a new Ask.
		err = c.scheduleProbeRetry(d)
	case regression:
		// The disposition stands in for the failed check; the merge stands.
		ev := c.event(domain.EventPostMergeRegressionDisposed, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ReasonCode, ev.Detail.RelatedIDs = ask.RootCauseKey, []domain.ID{probeID}
		if ev.Detail.Changes, err = fieldChange[any](nil, "disposition", nil, option); err != nil {
			return err
		}
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return err
		}
		_, err = c.settle(d, "")
	case option == "retry":
		err = c.retryHeld(d)
	case option == "cancel":
		_, err = c.cancel(d, domain.EventDetail{ReasonCode: "cancelled"})
	}
	return err
}

func (c command) closeAsk(ask domain.Ask, state domain.AskState, option *string, verdict *domain.ID, humanAction bool, skip domain.ID) (domain.Ask, error) {
	return c.closeAskWithReason(ask, state, option, verdict, humanAction, skip, "")
}

func (c command) closeAskWithReason(ask domain.Ask, state domain.AskState, option *string, verdict *domain.ID, humanAction bool, skip domain.ID, reason string) (domain.Ask, error) {
	ask, err := c.recordClosedAsk(ask, state, option, verdict, humanAction, reason)
	if err != nil {
		return domain.Ask{}, err
	}
	return ask, c.refreshAskDossiers(ask, skip)
}

// recordClosedAsk writes the end of ask and its event, and leaves its items alone.
func (c command) recordClosedAsk(ask domain.Ask, state domain.AskState, option *string, verdict *domain.ID, humanAction bool, reason string) (domain.Ask, error) {
	previous := ask.State
	ask.State = state
	if state == domain.AskAnswered { // a withdrawn Ask has no answer; its event names the verdict
		ask.AnswerOption, ask.AnswerVerdict = option, verdict
	}
	at := later(c.at, ask.OpenedAt)
	ask.ClosedAt = &at
	kind := domain.EventAskAnswered
	if state == domain.AskWithdrawn {
		kind = domain.EventAskWithdrawn
	}
	ev := c.askEvent(ask, kind, reason)
	ev.Detail.HumanIntervention = humanAction
	ev.Detail.Action = c.mark
	if c.answer != nil && state == domain.AskAnswered {
		ev.Detail.ReasonCode = delegatedAnswerCode
		ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, c.answer.grant)
		ev.Detail.Changes, _ = fieldChange[any](nil, "reason", nil, c.answer.reason)
	}
	if c.work != nil && state == domain.AskAnswered {
		ev.Detail.Changes = append(ev.Detail.Changes, c.work.changes...)
		if c.work.createdID != nil {
			ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, *c.work.createdID)
		}
	}
	if verdict != nil {
		ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, *verdict)
	}
	return ask, c.tx.UpdateAsk(c.ctx, previous, ask, ev)
}

// closeHoldAsks withdraws the Asks that explain an L3 hold of the item once the hold has ended:
// with the verdict that ended it, otherwise as obsolete.
func (c command) closeHoldAsks(id domain.ID, verdict *domain.ID) error {
	reason := "obsolete"
	if verdict != nil {
		reason = ""
	}
	asks, err := c.tx.Asks(c.ctx, &id)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if !domain.HoldAsk(ask) || (ask.State != domain.AskOpen && ask.State != domain.AskTimedOut) {
			continue
		}
		if _, err := c.closeAskWithReason(ask, domain.AskWithdrawn, nil, verdict, false, id, reason); err != nil {
			return err
		}
	}
	return nil
}
