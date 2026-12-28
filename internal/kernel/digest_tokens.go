package kernel

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func (c command) tokenWaste() ([]domain.TokenWasteShare, error) {
	day := c.at.Add(-audit.TokenWasteWindow)
	runs, err := c.tx.TokenWasteRuns(c.ctx, c.at.Add(-metrics.TokenWasteBaseline), day, c.at)
	if err != nil {
		return nil, err
	}
	ids := map[domain.ID]bool{}
	for _, r := range runs {
		if r.DossierID != nil {
			ids[*r.DossierID] = true
		}
	}
	dossiers, err := c.tx.DossiersByID(c.ctx, slices.Collect(maps.Keys(ids)))
	if err != nil {
		return nil, err
	}
	usage, err := metrics.TokenWasteUsage(c.ctx, c.tx, c.at)
	if err != nil {
		return nil, err
	}
	return metrics.MeasureTokenWaste(dossiers, runs, usage, c.at), nil
}

type tokenWasteReading struct {
	domain.Alert
	Value *float64
	Cause string
}

func wasteReading(s domain.TokenWasteShare) tokenWasteReading {
	r := tokenWasteReading{Alert: domain.Alert{Kind: domain.AlertTokenWaste, RootCauseKey: metrics.TokenWasteShareRoot + string(s.Owner),
		Addressee: s.Owner, Tier: domain.InboxP1}}
	if s.Unavailable == "" && s.Unmeasured == 0 {
		r.Value = &s.Share
	}
	if s.Unavailable != "" || s.Share <= audit.TokenWastePercent || len(s.Parts) == 0 {
		return r
	}
	top := s.Parts[0]
	r.Cause = top.Cause
	r.Message = fmt.Sprintf("%d of %d tokens in 24 h counted as waste (%.1f%%). Largest part: %s (%d tokens, %.1f%% of all tokens)",
		s.Waste, s.Total, s.Share, top.Cause, top.Tokens, top.Share)
	for _, run := range top.Runs {
		r.Message += "; " + run.String()
		if run.Item != "" {
			r.DossierIDs = append(r.DossierIDs, run.Item)
		}
	}
	r.DossierIDs = domain.OrderedIDs(r.DossierIDs)
	r.Message += fmt.Sprintf(". %d runs without token numbers, %d rounds without a kind median.", s.Unmeasured, s.KindUnmeasured)
	return r
}

// sweepTokenWaste reconciles the hourly detector and its answered alerts.
func (c command) sweepTokenWaste() error {
	shares, err := c.tokenWaste()
	if err != nil {
		return err
	}
	latest, err := c.tx.LatestShareAlerts(c.ctx, metrics.TokenWasteShareRoot)
	if err != nil {
		return err
	}
	open, err := c.tx.Alerts(c.ctx, new(domain.AlertOpen))
	if err != nil {
		return err
	}
	byOwner := map[domain.ID]domain.Alert{}
	for _, a := range latest {
		byOwner[a.Addressee] = a
	}
	for _, a := range open {
		if a.Kind != domain.AlertTokenWaste {
			continue
		}
		if a.RootCauseKey != metrics.TokenWasteShareRoot+string(a.Addressee) {
			if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, l0, a, c.at, "rule_replaced"); err != nil {
				return err
			}
			continue
		}
		byOwner[a.Addressee] = a
	}
	readings := map[domain.ID]tokenWasteReading{}
	for _, share := range shares {
		readings[share.Owner] = wasteReading(share)
	}
	for owner := range byOwner {
		if _, ok := readings[owner]; !ok {
			readings[owner] = wasteReading(domain.TokenWasteShare{Owner: owner, Unavailable: "no finished rounds"})
		}
	}
	var desired []domain.Alert
	for _, owner := range slices.Sorted(maps.Keys(readings)) {
		reading, current := readings[owner], byOwner[owner]
		if reading.Message != "" && (current.Answer == nil || current.State == domain.AlertResolved && current.Answer.Option == "accepted") {
			covered, err := c.tx.AcceptedShareAlert(c.ctx, reading.RootCauseKey, reading.Cause)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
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

func acceptanceCovers(alert domain.Alert, reading tokenWasteReading) bool {
	return alert.Answer.Cause == reading.Cause
}

func acceptanceExceeded(answer *domain.AlertAnswer, reading tokenWasteReading) bool {
	// Require a 25% relative increase above the answer's baseline.
	return reading.Value != nil && answer.Baseline != nil && *reading.Value > *answer.Baseline*1.25
}

func (c command) followTokenWaste(current domain.Alert, reading tokenWasteReading) (domain.Alert, error) {
	next := reading.Alert
	answer := current.Answer
	unknown := reading.Value == nil
	if current.State == domain.AlertOpen {
		if next.Message != "" {
			next.Answer = answer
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
		if answer.ImprovedAt != nil &&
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
		if alert.RootCauseKey != metrics.TokenWasteShareRoot+string(actor.ID) {
			return domain.Alert{}, store.ErrConflict
		}
		shares, err := c.tokenWaste()
		if err != nil {
			return domain.Alert{}, err
		}
		answer := &domain.AlertAnswer{Option: req.Option, Reason: reason, By: actor, At: c.at}
		for _, share := range shares {
			if share.Owner == actor.ID {
				reading := wasteReading(share)
				answer.Baseline, answer.Cause = reading.Value, reading.Cause
				break
			}
		}
		alert.Answer = answer
		alert.State, alert.ResolvedAt = domain.AlertResolved, &c.at
		return alert, c.recordTokenWaste(alert, domain.AlertOpen, domain.EventAlertResolved, req.Option)
	})
}
