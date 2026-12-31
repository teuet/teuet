package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	workRequestField   = "work_request"
	answerSummaryField = "answer_summary"
)

func (c command) prepareWorkRequest(req AskRequest) (domain.Ask, domain.WorkRequest, error) {
	if !canPlan(c.actor) {
		return domain.Ask{}, domain.WorkRequest{}, ErrForbidden
	}
	requester := c.actor.ID
	w := *req.Work
	w.Requester = requester
	var (
		addressee  = req.Addressee
		dossierIDs []domain.ID
		key        string
		question   string
		options    []string
	)
	if w.BackDossierID != "" {
		if w.ForDossierID != "" || hasText(w.Goal) || len(w.Checks) > 0 || hasText(w.Title) {
			return domain.Ask{}, domain.WorkRequest{}, invalid("--back cannot be combined with --for, --goal, --title, or --check")
		}
		w.Reason = strings.TrimSpace(redact(w.Reason))
		if w.Reason == "" {
			return domain.Ask{}, domain.WorkRequest{}, invalid("--back requires a reason")
		}
		back, err := c.tx.Dossier(c.ctx, w.BackDossierID)
		if err != nil {
			return domain.Ask{}, domain.WorkRequest{}, err
		}
		if back.State != domain.DossierDelivered && back.State != domain.DossierConfirmed {
			return domain.Ask{}, domain.WorkRequest{}, invalid("can only send back a delivered or confirmed item")
		}
		if addressee == "" {
			addressee = back.Owner
		} else if addressee != back.Owner {
			return domain.Ask{}, domain.WorkRequest{}, invalid("addressee must be the item's owner")
		}
		if addressee == requester {
			return domain.Ask{}, domain.WorkRequest{}, invalid("cannot request work from yourself")
		}
		key = domain.AboutWorkBack.Key(string(back.ID) + ":" + string(requester))
		if err := c.requireNoOpenWorkRequest(key, addressee, back.DisplayTitle()); err != nil {
			return domain.Ask{}, domain.WorkRequest{}, err
		}
		dossierIDs = []domain.ID{back.ID}
		options = []string{"change", "open_item", "explain"}
		question = fmt.Sprintf("%s reports that %s's item %q (%s) did not meet what was needed: %s",
			c.actor, addressee, back.DisplayTitle(), back.Handle.Handle, w.Reason)
	} else {
		if !memberID(addressee) {
			return domain.Ask{}, domain.WorkRequest{}, invalid("work request requires a target member")
		}
		if addressee == requester {
			return domain.Ask{}, domain.WorkRequest{}, invalid("cannot request work from yourself")
		}
		w.Goal = strings.TrimSpace(redact(w.Goal))
		if w.Goal == "" {
			return domain.Ask{}, domain.WorkRequest{}, invalid("work request requires a goal")
		}
		w.Title = strings.TrimSpace(redact(w.Title))
		w.Checks = redactChecks(w.Checks)
		var forDossier *domain.Dossier
		if w.ForDossierID != "" {
			d, err := c.tx.Dossier(c.ctx, w.ForDossierID)
			if err != nil {
				return domain.Ask{}, domain.WorkRequest{}, err
			}
			if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
				return domain.Ask{}, domain.WorkRequest{}, err
			}
			if domain.TerminalState(d.State) {
				return domain.Ask{}, domain.WorkRequest{}, invalid("cannot request work for a terminal item")
			}
			if d.Owner == addressee {
				return domain.Ask{}, domain.WorkRequest{}, invalid("cannot request work from the item's own owner")
			}
			key = domain.AboutWorkRequest.Key(string(d.ID) + ":" + string(addressee))
			if err := c.requireNoOpenWorkRequest(key, addressee, d.DisplayTitle()); err != nil {
				return domain.Ask{}, domain.WorkRequest{}, err
			}
			forDossier = &d
			dossierIDs = []domain.ID{d.ID}
		} else {
			key = domain.AboutWorkRequest.Key(string(requester) + ":" + string(addressee) + ":" + string(c.s.ids.NewID()))
		}
		options = []string{"accept", "refuse"}
		question = workRequestQuestion(c.actor, addressee, forDossier, w)
	}
	deadline := c.at.Add(askDuration(domain.AskProductTradeoff))
	if req.Deadline != nil {
		deadline = utc(*req.Deadline)
	}
	if !deadline.After(c.at) {
		return domain.Ask{}, domain.WorkRequest{}, invalid("Ask deadline must be in the future")
	}
	ask := domain.Ask{
		Kind: domain.AskProductTradeoff, Addressee: addressee, DossierIDs: dossierIDs,
		RootCauseKey: key, Question: question, Options: options,
		Deadline: deadline, TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1,
		State: domain.AskOpen, OpenedAt: c.at,
	}
	return ask, w, nil
}

func (c command) requireNoOpenWorkRequest(key string, addressee domain.ID, title string) error {
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(asks, func(a domain.Ask) bool { return a.State == domain.AskOpen && a.RootCauseKey == key }) {
		return fmt.Errorf("%w: an open request to %s for %q already exists", store.ErrConflict, addressee, title)
	}
	return nil
}

func redactChecks(checks []domain.Check) []domain.Check {
	if len(checks) == 0 {
		return nil
	}
	out := slices.Clone(checks)
	for i := range out {
		out[i].Spec = strings.TrimSpace(redact(out[i].Spec))
	}
	return out
}

func sameChecks(a, b []domain.Check) bool {
	return slices.EqualFunc(a, b, func(x, y domain.Check) bool {
		return x.Kind == y.Kind && x.Spec == y.Spec && x.Required == y.Required && x.FailOnBase == y.FailOnBase && x.Final == y.Final && x.BeforeLanding == y.BeforeLanding
	})
}

func formatChecks(checks []domain.Check) string {
	if len(checks) == 0 {
		return "none"
	}
	parts := make([]string, len(checks))
	for i, ch := range checks {
		meta := "optional"
		if ch.Required {
			meta = "required"
		}
		if ch.Kind != "" {
			meta += " " + string(ch.Kind)
		}
		if ch.FailOnBase {
			meta += ", fail-on-base"
		}
		if ch.Final {
			meta += ", final"
		}
		if ch.BeforeLanding {
			meta += ", before landing"
		}
		if ch.Spec != "" {
			parts[i] = fmt.Sprintf("%s (%s)", ch.Spec, meta)
		} else {
			parts[i] = meta
		}
	}
	return strings.Join(parts, "; ")
}

func workRequestQuestion(requester domain.Principal, addressee domain.ID, forDossier *domain.Dossier, w domain.WorkRequest) string {
	text := fmt.Sprintf("%s asks %s for work: %s", requester, addressee, w.Goal)
	if forDossier != nil {
		text = fmt.Sprintf("%s asks %s for work needed by %q (%s): %s",
			requester, addressee, forDossier.DisplayTitle(), forDossier.Handle.Handle, w.Goal)
	}
	if len(w.Checks) > 0 {
		text += "\nChecks: " + formatChecks(w.Checks)
	}
	return text
}

func workRequestFromAudit(row domain.AuditRow) (domain.WorkRequest, bool, error) {
	for _, ch := range row.Detail.Changes {
		if ch.Field == workRequestField {
			var w domain.WorkRequest
			if err := json.Unmarshal(ch.After, &w); err != nil {
				return domain.WorkRequest{}, false, err
			}
			return w, true, nil
		}
	}
	return domain.WorkRequest{}, false, nil
}

func workRequestOf(ctx context.Context, r store.Reader, askID domain.ID) (domain.WorkRequest, bool, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{EntityID: &askID, Kinds: []domain.EventKind{domain.EventAskOpened}})
	if err != nil {
		return domain.WorkRequest{}, false, err
	}
	for _, row := range rows {
		if w, ok, err := workRequestFromAudit(row); ok || err != nil {
			return w, ok, err
		}
	}
	return domain.WorkRequest{}, false, nil
}

// workRequesters names who made each open request for work.
func workRequesters(ctx context.Context, r store.Reader, asks []domain.Ask) (map[domain.ID]domain.ID, error) {
	var ids []domain.ID
	for _, ask := range asks {
		if ask.State == domain.AskOpen && domain.WorkRequestAsk(ask) {
			ids = append(ids, ask.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{EntityIDs: ids, Kinds: []domain.EventKind{domain.EventAskOpened}})
	if err != nil {
		return nil, err
	}
	out := map[domain.ID]domain.ID{}
	for _, row := range rows {
		if w, ok, err := workRequestFromAudit(row); err == nil && ok && w.Requester != "" {
			out[row.EntityID] = w.Requester
		}
	}
	return out, nil
}

type workAnswerResult struct {
	summary    string
	changes    []domain.FieldChange
	createdID  *domain.ID
	forDossier *domain.Dossier
	requester  domain.ID
}

func (c command) prepareWorkRequestAnswer(ask domain.Ask, req AskAnswer) (*workAnswerResult, error) {
	if !domain.WorkRequestAsk(ask) {
		return nil, nil
	}
	w, ok, err := workRequestOf(c.ctx, c.tx, ask.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, invalid("work request details not found")
	}
	res := &workAnswerResult{requester: w.Requester}
	if ask.Is(domain.AboutWorkBack) {
		reason := strings.TrimSpace(redact(req.Reason))
		if req.Option == "explain" && reason == "" {
			return nil, invalid("explaining a returned item requires a reason")
		}
		back, err := c.tx.Dossier(c.ctx, w.BackDossierID)
		if err != nil {
			return nil, err
		}
		res.summary = fmt.Sprintf("%s answered %s's report on %q (%s): %s",
			c.actor, w.Requester, back.DisplayTitle(), back.Handle.Handle, req.Option)
		if reason != "" {
			res.summary += " — " + reason
			res.changes, _ = fieldChange(res.changes, "reason", "", reason)
		}
		res.changes, _ = fieldChange(res.changes, answerSummaryField, "", res.summary)
		return res, nil
	}
	var forDossier *domain.Dossier
	if w.ForDossierID != "" {
		d, err := c.tx.Dossier(c.ctx, w.ForDossierID)
		if err != nil {
			return nil, err
		}
		forDossier = &d
		res.forDossier = forDossier
	}
	subject := fmt.Sprintf("%s's request", w.Requester)
	if forDossier != nil {
		subject = fmt.Sprintf("%s's request for %q (%s)", w.Requester, forDossier.DisplayTitle(), forDossier.Handle.Handle)
	}
	if req.Option == "refuse" {
		if req.KRID != "" || hasText(req.Goal) || len(req.Checks) > 0 {
			return nil, invalid("refusing a work request does not take --kr, --goal, or --check")
		}
		reason := strings.TrimSpace(redact(req.Reason))
		if reason == "" {
			return nil, invalid("refusing a work request requires a reason")
		}
		res.summary = fmt.Sprintf("%s refused %s: %s", c.actor, subject, reason)
		res.changes, _ = fieldChange(res.changes, "reason", "", reason)
		res.changes, _ = fieldChange(res.changes, answerSummaryField, "", res.summary)
		return res, nil
	}
	if req.Option != "accept" {
		return nil, invalid("work request answer must be accept or refuse")
	}
	if req.KRID == "" {
		return nil, invalid("accepting a work request requires --kr")
	}
	kr, err := c.tx.KeyResult(c.ctx, req.KRID)
	if err != nil {
		return nil, err
	}
	if kr.Owner != "" && kr.Owner != ask.Addressee {
		return nil, fmt.Errorf("%w: key result %s belongs to %s", ErrForbidden, kr.Handle.Handle, kr.Owner)
	}
	goal := w.Goal
	goalChanged := false
	if g := strings.TrimSpace(redact(req.Goal)); g != "" && g != w.Goal {
		goal = g
		goalChanged = true
		res.changes, _ = fieldChange(res.changes, "goal", w.Goal, goal)
	}
	checks, checksChanged := w.Checks, false
	if len(req.Checks) > 0 {
		if next := redactChecks(req.Checks); !sameChecks(next, w.Checks) {
			checks, checksChanged = next, true
			res.changes, _ = fieldChange(res.changes, "checks", formatChecks(w.Checks), formatChecks(checks))
		}
	}
	title := w.Title
	if goalChanged {
		title = ""
	}
	var targets []domain.RepoTarget
	if forDossier != nil {
		targets = slices.Clone(forDossier.RepoTargets)
	}
	created, err := c.createDossier(domain.DossierDraft{
		KRID: req.KRID, Owner: ask.Addressee,
		Intent:      domain.IntentDraft{Title: title, Goal: goal, Acceptance: checks},
		RepoTargets: targets,
	})
	if err != nil {
		return nil, err
	}
	res.createdID = &created.ID
	res.changes, _ = fieldChange(res.changes, "created_dossier_id", "", string(created.ID))
	var diffs []string
	if goalChanged {
		diffs = append(diffs, fmt.Sprintf("Goal: %q -> %q", w.Goal, goal))
	}
	if checksChanged {
		diffs = append(diffs, fmt.Sprintf("Checks: %s -> %s", formatChecks(w.Checks), formatChecks(checks)))
	}
	if len(diffs) > 0 {
		res.summary = fmt.Sprintf("%s accepted %s with changes and opened %q (%s). %s.",
			c.actor, subject, created.DisplayTitle(), created.Handle.Handle, strings.Join(diffs, ". "))
	} else {
		res.summary = fmt.Sprintf("%s accepted %s and opened %q (%s).",
			c.actor, subject, created.DisplayTitle(), created.Handle.Handle)
	}
	res.changes, _ = fieldChange(res.changes, answerSummaryField, "", res.summary)
	return res, nil
}

func (c command) finishWorkRequestAnswer(ask domain.Ask, res *workAnswerResult) error {
	if res == nil {
		return nil
	}
	if res.createdID != nil && res.forDossier != nil && !domain.TerminalState(res.forDossier.State) {
		d, err := c.tx.Dossier(c.ctx, res.forDossier.ID)
		if err != nil {
			return err
		}
		next := d
		next.DependsOn = domain.OrderedIDs(append(slices.Clone(d.DependsOn), *res.createdID))
		if _, err := c.dependencyDepth(d.ID, next.DependsOn); err != nil {
			return err
		}
		detail := domain.EventDetail{
			ReasonCode: "work_request_accepted",
			RelatedIDs: []domain.ID{*res.createdID, ask.ID},
		}
		if _, err := c.save(d, next, domain.EventDependencyChanged, detail); err != nil {
			return err
		}
	}
	return c.notifyMember(res.requester, domain.EntityAsk, ask.ID+":answered:"+res.requester, domain.FirstIDPtr(ask.DossierIDs), res.summary)
}

func workRequestTimeoutMessage(ctx context.Context, r store.Reader, ask domain.Ask, w domain.WorkRequest) string {
	reqTitle := w.Title
	if reqTitle == "" && w.Goal != "" {
		reqTitle = domain.DerivedTitle(w.Goal)
	}
	if w.BackDossierID != "" {
		if d, err := r.Dossier(ctx, w.BackDossierID); err == nil {
			return fmt.Sprintf("No answer from %s in time on %s's report for %q (%s). Nothing was changed for %s.",
				ask.Addressee, w.Requester, d.DisplayTitle(), d.Handle.Handle, ask.Addressee)
		}
	}
	if w.ForDossierID != "" {
		if d, err := r.Dossier(ctx, w.ForDossierID); err == nil {
			return fmt.Sprintf("No answer from %s in time on %s's request for %q (%s) (%q). Nothing was accepted for %s.",
				ask.Addressee, w.Requester, d.DisplayTitle(), d.Handle.Handle, reqTitle, ask.Addressee)
		}
	}
	return fmt.Sprintf("No answer from %s in time on %s's request (%q). Nothing was accepted for %s.",
		ask.Addressee, w.Requester, reqTitle, ask.Addressee)
}

// workReminderWindow outlasts any quiet hours. Older answers are not announced any more, so a sweep
// never reads the history of requests that are done.
const workReminderWindow = 48 * time.Hour

// sweepWorkRequestReminders queues the notices that quiet hours held back.
func (c command) sweepWorkRequestReminders() error {
	if c.s.cfg.Notifier == nil {
		return nil
	}
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	since := c.at.Add(-workReminderWindow)
	var pending []domain.Ask
	for _, ask := range asks {
		if (ask.State == domain.AskTimedOut || ask.State == domain.AskAnswered) && domain.WorkRequestAsk(ask) &&
			ask.ClosedAt != nil && ask.ClosedAt.After(since) {
			pending = append(pending, ask)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		Kinds: []domain.EventKind{domain.EventInboxPushRequested}, Window: domain.TimeRange{From: since},
	})
	if err != nil {
		return err
	}
	// A notice is named <ask>:<timeout or answered>:<requester>, and an Ask has one requester.
	queued := map[string]bool{}
	for _, row := range rows {
		if ask, rest, ok := strings.Cut(string(row.EntityID), ":"); ok && row.EntityKind == domain.EntityAsk {
			end, _, _ := strings.Cut(rest, ":")
			queued[ask+":"+end] = true
		}
	}
	for _, ask := range pending {
		name := string(ask.ID) + ":timeout"
		if ask.State == domain.AskAnswered {
			name = string(ask.ID) + ":answered"
		}
		if queued[name] {
			continue
		}
		w, ok, err := workRequestOf(c.ctx, c.tx, ask.ID)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		var msg string
		if ask.State == domain.AskTimedOut {
			msg = workRequestTimeoutMessage(c.ctx, c.tx, ask, w)
		} else if msg, err = askAnswerSummary(c.ctx, c.tx, ask.ID); err != nil {
			return err
		} else if msg == "" {
			continue
		}
		if err := c.notifyMember(w.Requester, domain.EntityAsk, domain.ID(name)+":"+w.Requester, domain.FirstIDPtr(ask.DossierIDs), msg); err != nil {
			return err
		}
	}
	return nil
}

// workAnswerSummaries reads the summaries of answered requests, of one Ask when only is set.
func workAnswerSummaries(ctx context.Context, r store.Reader, only *domain.ID) (map[domain.ID]string, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{EntityID: only, Kinds: []domain.EventKind{domain.EventAskAnswered}})
	if err != nil {
		return nil, err
	}
	out := map[domain.ID]string{}
	for _, row := range rows {
		for _, ch := range row.Detail.Changes {
			if ch.Field == answerSummaryField {
				var s string
				if json.Unmarshal(ch.After, &s) == nil {
					out[row.EntityID] = s
				}
			}
		}
	}
	return out, nil
}

func attachWorkSummaries(ctx context.Context, r store.Reader, asks []domain.Ask) error {
	if !slices.ContainsFunc(asks, func(a domain.Ask) bool {
		return a.State == domain.AskAnswered && domain.WorkRequestAsk(a)
	}) {
		return nil
	}
	summaries, err := workAnswerSummaries(ctx, r, nil)
	if err != nil {
		return err
	}
	for i := range asks {
		if s := summaries[asks[i].ID]; s != "" {
			asks[i].AnswerSummary = s
		}
	}
	return nil
}

func askAnswerSummary(ctx context.Context, r store.Reader, askID domain.ID) (string, error) {
	summaries, err := workAnswerSummaries(ctx, r, &askID)
	return summaries[askID], err
}
