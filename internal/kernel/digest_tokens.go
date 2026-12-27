package kernel

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func (c command) tokenWaste() (metrics.TokenWaste, error) {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return metrics.TokenWaste{}, err
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	return metrics.NewTokenWaste(dossiers, runs, c.at), err
}

func (c command) tokenWasteReadings() ([]metrics.TokenWasteReading, error) {
	waste, err := c.tokenWaste()
	if err != nil {
		return nil, err
	}
	since, err := c.closedItemsRuleStart()
	if err != nil {
		return nil, err
	}
	usage, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}})
	if err != nil {
		return nil, err
	}
	return append(waste.Readings(since), waste.SupervisorReadings(usage)...), nil
}

// sweepTokenWaste reconciles the hourly detector and its answered alerts.
func (c command) sweepTokenWaste() error {
	readings, err := c.tokenWasteReadings()
	if err != nil {
		return err
	}
	existing, err := c.tx.Alerts(c.ctx, nil)
	if err != nil {
		return err
	}
	type scope struct {
		root  string
		owner domain.ID
	}
	latest := map[scope]domain.Alert{}
	accepted := map[scope][]domain.Alert{}
	for _, alert := range existing {
		if alert.Kind != domain.AlertTokenWaste {
			continue
		}
		key := scope{alert.RootCauseKey, alert.Addressee}
		if alert.State == domain.AlertResolved && alert.Answer != nil && alert.Answer.Option == "accepted" {
			accepted[key] = append(accepted[key], alert)
		}
		prior := latest[key]
		if prior.ID == "" || alert.State == domain.AlertOpen ||
			prior.State != domain.AlertOpen && !alert.OpenedAt.Before(prior.OpenedAt) {
			latest[key] = alert
		}
	}
	var desired []domain.Alert
	for _, reading := range readings {
		key := scope{reading.RootCauseKey, reading.Addressee}
		current := latest[key]
		if reading.Message != "" && (current.Answer == nil || current.State == domain.AlertResolved && current.Answer.Option == "accepted") {
			var covered domain.Alert
			for _, candidate := range accepted[key] {
				if acceptanceCovers(candidate, reading) && (covered.ID == "" || !candidate.Answer.At.Before(covered.Answer.At)) {
					covered = candidate
				}
			}
			if covered.ID != "" && (current.State != domain.AlertOpen || !acceptanceExceeded(covered.Answer, reading)) {
				current = covered
			}
		}
		next, err := c.followTokenWaste(current, reading)
		if err != nil {
			return err
		}
		if next.Message != "" {
			desired = append(desired, next)
		}
	}
	return audit.ReconcileAlerts(c.ctx, c.tx, c.s.ids, domain.AlertTokenWaste, desired, c.at)
}

func acceptanceCovers(alert domain.Alert, reading metrics.TokenWasteReading) bool {
	return alert.Answer.Cause == reading.Cause && !slices.ContainsFunc(reading.DossierIDs, func(id domain.ID) bool {
		return !slices.Contains(alert.DossierIDs, id)
	})
}

func acceptanceExceeded(answer *domain.AlertAnswer, reading metrics.TokenWasteReading) bool {
	// Require a 25% relative increase above the answer's baseline.
	return reading.Value != nil && answer.Baseline != nil && *reading.Value > *answer.Baseline*1.25
}

func (c command) followTokenWaste(current domain.Alert, reading metrics.TokenWasteReading) (domain.Alert, error) {
	next := reading.Alert
	answer := current.Answer
	unknown := reading.Value == nil
	if current.State == domain.AlertOpen {
		if next.Message != "" {
			next.Message, next.Answer = current.Message, answer
			if answer != nil {
				next.Message = tokenWasteFollowup(next.Message, unknown || answer.Baseline == nil)
			}
		} else if answer != nil && unknown {
			current.Message = tokenWasteFollowup(current.Message, true)
			return current, nil
		}
		return next, nil
	}
	if answer == nil {
		if strings.HasPrefix(current.RootCauseKey, metrics.SupervisorTokensRoot) {
			return domain.Alert{}, nil // the unanswered condition cleared after its one notice
		}
		return next, nil
	}

	if answer.Option == "accepted" {
		if next.Message == "" {
			return next, nil
		}
		if !acceptanceCovers(current, reading) {
			return next, nil
		}
		if !unknown && answer.Baseline == nil {
			copy := *answer
			copy.Baseline = reading.Value
			current.Answer = &copy
			return domain.Alert{}, c.recordTokenWaste(current, domain.AlertResolved, domain.EventInboxAggregated, "baseline")
		}
		if !acceptanceExceeded(answer, reading) {
			return domain.Alert{}, nil
		}
	} else {
		if c.at.Before(answer.At.Add(audit.TokenWasteWindow)) {
			return domain.Alert{}, nil
		}
		// Once the change has improved the measure, the answer covers that day's
		// window. A different cause or a full window of newer data is a new alert.
		if answer.ImprovedAt != nil && !strings.HasPrefix(current.RootCauseKey, metrics.SupervisorTokensRoot) &&
			(reading.Cause != answer.Cause || !c.at.Before(answer.ImprovedAt.Add(audit.TokenWasteWindow))) {
			return next, nil
		}
		improved := !unknown && answer.Baseline != nil && *reading.Value < *answer.Baseline
		if improved {
			if answer.ImprovedAt == nil {
				copy := *answer
				copy.ImprovedAt = &c.at
				current.Answer = &copy
				if err := c.recordTokenWaste(current, domain.AlertResolved, domain.EventInboxAggregated, "improved"); err != nil {
					return domain.Alert{}, err
				}
			}
			return domain.Alert{}, nil
		}
		if !unknown && next.Message == "" || answer.ImprovedAt != nil && unknown {
			return domain.Alert{}, nil
		}
	}

	if next.Message != "" {
		current.Message, current.DossierIDs = next.Message, next.DossierIDs
	}
	current.Message = tokenWasteFollowup(current.Message, unknown || answer.Baseline == nil)
	current.State, current.OpenedAt, current.ResolvedAt = domain.AlertOpen, c.at, nil
	return current, c.recordTokenWaste(current, domain.AlertResolved, domain.EventAlertOpened, "recheck")
}

func tokenWasteFollowup(message string, unknown bool) string {
	const prefix = "Follow-up unknown (insufficient measurements). "
	message = strings.TrimPrefix(message, prefix)
	if unknown {
		return prefix + message
	}
	return message
}

func (c command) recordTokenWaste(alert domain.Alert, before domain.AlertState, event domain.EventKind, reason string) error {
	ev := c.event(event, domain.EntityAlert, alert.ID, domain.FirstIDPtr(alert.DossierIDs))
	ev.Detail.RelatedIDs = alert.DossierIDs
	ev.Detail.ReasonCode = metrics.TokenWasteRoot + reason
	ev.Detail.Action = c.mark
	if alert.Answer != nil && reason != "recheck" {
		changes, err := fieldChange(nil, "answer", nil, alert.Answer)
		if err != nil {
			return err
		}
		ev.Detail.Changes = changes
	}
	return c.tx.UpdateAlert(c.ctx, before, alert, ev)
}

func (s *service) AnswerAlert(ctx context.Context, actor domain.Principal, req AlertAnswerRequest) (domain.Alert, error) {
	if !canPlan(actor) {
		return domain.Alert{}, ErrForbidden
	}
	reason := redact(strings.TrimSpace(req.Reason))
	if req.AlertID == "" || (req.Option != "changed" && req.Option != "accepted") ||
		reason == "" || len([]rune(reason)) > domain.ReasonMax || strings.ContainsFunc(reason, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return domain.Alert{}, invalid("alert answer requires changed or accepted and a one-sentence reason on one line")
	}
	token := req.ActionToken
	req.ActionToken = ""
	mark, err := actionMark(token, req)
	if err != nil {
		return domain.Alert{}, err
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Alert, error) {
		alert, err := c.tx.Alert(ctx, req.AlertID)
		if err != nil {
			return domain.Alert{}, err
		}
		if alert.Kind != domain.AlertTokenWaste || alert.Addressee != actor.ID {
			return domain.Alert{}, ErrForbidden
		}
		if prior, err := c.priorAction(mark); prior != nil || err != nil {
			return alert, err
		}
		c.mark = mark
		if alert.State != domain.AlertOpen {
			if a := alert.Answer; a != nil && a.By == actor && a.Reason == reason && a.Option == req.Option {
				return alert, nil
			}
			return domain.Alert{}, store.ErrConflict
		}
		readings, err := c.tokenWasteReadings()
		if err != nil {
			return domain.Alert{}, err
		}
		answer := &domain.AlertAnswer{Option: req.Option, Reason: reason, By: actor, At: c.at}
		for _, reading := range readings {
			if reading.RootCauseKey == alert.RootCauseKey && reading.Addressee == alert.Addressee {
				answer.Baseline, answer.Cause = reading.Value, reading.Cause
				break
			}
		}
		alert.Answer = answer
		alert.State, alert.ResolvedAt = domain.AlertResolved, &c.at
		return alert, c.recordTokenWaste(alert, domain.AlertOpen, domain.EventAlertResolved, req.Option)
	})
}

// closedItemsRuleStart returns when the token_waste rule for closed items took effect. The first
// sweep records it, so an upgrade opens nothing about items that closed before.
func (c command) closedItemsRuleStart() (time.Time, error) {
	started, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDetectorStarted}})
	if err != nil {
		return time.Time{}, err
	}
	if len(started) > 0 {
		return started[0].At, nil
	}
	return c.at, c.tx.AppendEvent(c.ctx, c.event(domain.EventDetectorStarted, domain.EntityAlert, "token_waste:closed_items", nil))
}
