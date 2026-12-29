package kernel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func (c command) tokenWaste() ([]domain.TokenWasteShare, error) {
	return c.tokenWasteAt(c.at)
}

func (c command) tokenWasteAt(at time.Time) ([]domain.TokenWasteShare, error) {
	day := at.Add(-audit.TokenWasteWindow)
	runs, err := c.tx.TokenWasteRuns(c.ctx, day, day, at)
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
	usage, err := metrics.TokenWasteUsage(c.ctx, c.tx, at)
	if err != nil {
		return nil, err
	}
	pools, err := c.tx.Pools(c.ctx, nil)
	if err != nil {
		return nil, err
	}
	return metrics.MeasureTokenWaste(dossiers, runs, usage, metrics.ModelPrices(pools), at), nil
}

type tokenWasteReading struct {
	domain.Alert
	Value *float64
	Cause string
	Share domain.TokenWasteShare
}

func wasteReading(s domain.TokenWasteShare) tokenWasteReading {
	r := tokenWasteReading{Alert: domain.Alert{Kind: domain.AlertTokenWaste, RootCauseKey: metrics.TokenWasteShareRoot + string(s.Owner),
		Addressee: s.Owner, Tier: domain.InboxP1}, Share: s}
	if s.Unavailable == "" && s.Unmeasured == 0 {
		r.Value = &s.Share
	}
	if s.Unavailable != "" || s.Share <= audit.TokenWastePercent || len(s.Parts) == 0 {
		return r
	}
	top := s.Parts[0]
	r.Cause = top.Cause
	if s.Unit == domain.WasteUSD {
		r.Message = s.String()
	} else {
		r.Message = fmt.Sprintf("%d of %d tokens in 24 h counted as waste (%.1f%%)", s.Waste, s.Total, s.Share)
	}
	r.Message += fmt.Sprintf(". Largest part: %s (%s)", top.Cause, top.Summary())
	for _, run := range top.Runs {
		r.Message += "; " + run.String()
		if run.Item != "" {
			r.DossierIDs = append(r.DossierIDs, run.Item)
		}
	}
	r.DossierIDs = domain.OrderedIDs(r.DossierIDs)
	r.Message += fmt.Sprintf(". %d runs without token numbers.", s.Unmeasured)
	if s.Unit != domain.WasteUSD && s.PricingReason != "" {
		r.Message += " " + s.PricingReason
	}
	return r
}

// sweepTokenWaste reconciles the hourly detector and its answered alerts.
func (c command) sweepTokenWaste() error {
	shares, err := c.tokenWaste()
	if err != nil {
		return err
	}
	latest, err := c.tx.LatestAlertsByRoot(c.ctx, metrics.TokenWasteShareRoot)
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
		if a.Kind != domain.AlertTokenWaste || strings.HasPrefix(a.RootCauseKey, krWasteRoot) {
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
		if reading.Message != "" && !acceptanceUnitChanged(current, reading) && (current.Answer == nil || current.State == domain.AlertResolved && current.Answer.Option == "accepted") {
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
	goals, err := c.krWasteAlerts(open)
	if err != nil {
		return err
	}
	return audit.ReconcileAlerts(c.ctx, c.tx, c.s.ids, domain.AlertTokenWaste, append(desired, goals...), c.at)
}

func acceptanceUnitChanged(current domain.Alert, reading tokenWasteReading) bool {
	return current.State == domain.AlertResolved && current.Answer != nil && current.Answer.Option == "accepted" &&
		reading.Share.Unavailable == "" && current.Answer.BaselineUnit.Unit() != reading.Share.Unit.Unit()
}

func wasteComparisonReason(before, after domain.WasteUnit) string {
	if before.Unit() != after.Unit() {
		return fmt.Sprintf("waste units differ (%s and %s)", before.Unit(), after.Unit())
	}
	return ""
}

func acceptanceExceeded(answer *domain.AlertAnswer, reading tokenWasteReading) bool {
	// Require a 25% relative increase above the answer's baseline.
	return reading.Value != nil && answer.Baseline != nil && answer.BaselineUnit.Unit() == reading.Share.Unit.Unit() && *reading.Value > *answer.Baseline*1.25
}

func (c command) followTokenWaste(current domain.Alert, reading tokenWasteReading) (domain.Alert, error) {
	next, answer := reading.Alert, current.Answer
	switch {
	case answer == nil:
		return next, nil
	case answer.ChangeItem != "":
		return c.followLandedChange(current, reading)
	case current.State == domain.AlertOpen:
		if next.Message != "" {
			next.Answer = answer
			next.Message = tokenWasteFollowup(next.Message, answer, reading.Value == nil)
		} else if reading.Value == nil {
			current.Message = tokenWasteFollowup(current.Message, answer, true)
			return current, nil
		}
		return next, nil
	case answer.Option == "accepted":
		unitChanged := acceptanceUnitChanged(current, reading)
		if !unitChanged && (next.Message == "" || answer.Cause != reading.Cause) {
			return next, nil
		}
		if unitChanged || reading.Value != nil && answer.Baseline == nil {
			copy := *answer
			copy.Baseline, copy.BaselineUnit = reading.Value, reading.Share.Unit.Unit()
			copy.Cause = cmp.Or(reading.Cause, answer.Cause)
			current.Answer = &copy
			return domain.Alert{}, c.recordTokenWaste(current, domain.AlertResolved, domain.EventInboxAggregated, "baseline")
		}
		if acceptanceExceeded(answer, reading) {
			return c.reopenTokenWaste(current, reading, "")
		}
		return domain.Alert{}, nil
	default:
		return c.followUnlinkedChange(current, reading)
	}
}

func (c command) followUnlinkedChange(current domain.Alert, reading tokenWasteReading) (domain.Alert, error) {
	a := *current.Answer
	if c.at.Before(a.At.Add(audit.TokenWasteWindow)) {
		return domain.Alert{}, nil
	}
	if a.ImprovedAt != nil && (reading.Cause != a.Cause || !c.at.Before(a.ImprovedAt.Add(audit.TokenWasteWindow))) {
		return reading.Alert, nil
	}
	reason := wasteComparisonReason(a.BaselineUnit, reading.Share.Unit)
	unknown := reading.Value == nil || a.Baseline == nil || reason != ""
	improved := !unknown && *reading.Value < *a.Baseline
	if a.ImprovedAt != nil {
		if improved || unknown {
			return domain.Alert{}, nil
		}
	} else if a.After == nil || improved {
		after, err := metrics.WasteMeasures(c.ctx, c.tx, reading.Share, c.at)
		if err != nil {
			return domain.Alert{}, err
		}
		a.After, a.Result, a.ResultReason = after, "unchanged", reason
		switch {
		case improved:
			a.ImprovedAt, a.Result = &c.at, "improved"
		case unknown:
			a.Result = "unknown"
		}
		current.Answer = &a
		if improved || reading.Value != nil && reading.Message == "" {
			return domain.Alert{}, c.recordTokenWaste(current, domain.AlertResolved, domain.EventInboxAggregated, a.Result)
		}
	}
	if reading.Value != nil && reading.Message == "" {
		return domain.Alert{}, nil
	}
	return c.reopenTokenWaste(current, reading, "")
}

func (c command) followLandedChange(current domain.Alert, reading tokenWasteReading) (domain.Alert, error) {
	a := *current.Answer
	if current.State == domain.AlertOpen && a.After == nil {
		return current, nil // a parked or cancelled change already surfaced
	}
	if a.Result == "cancelled" {
		return reading.Alert, nil
	}
	d, err := c.tx.Dossier(c.ctx, a.ChangeItem)
	if err != nil {
		return domain.Alert{}, err
	}
	current.Answer = &a
	if current.State == domain.AlertOpen {
		if d.State == domain.DossierCancelled || sameTime(a.LandedAt, d.ConfirmedAt) {
			return current, nil
		}
		a.LandedAt, a.After, a.ImprovedAt, a.Result, a.ResultReason = nil, nil, nil, "", ""
		current.State, current.ResolvedAt = domain.AlertResolved, &c.at
		return domain.Alert{}, c.recordTokenWaste(current, domain.AlertOpen, domain.EventAlertResolved, "landing")
	}
	if d.State == domain.DossierCancelled {
		a.Result = "cancelled"
		if reading.Message != "" {
			return c.reopenTokenWaste(current, reading, fmt.Sprintf("Change item %s was cancelled.", d.ID))
		}
		return domain.Alert{}, c.recordTokenWaste(current, domain.AlertResolved, domain.EventInboxAggregated, a.Result)
	}

	var landed *time.Time
	if d.State == domain.DossierConfirmed && sameTime(a.LandedAt, d.ConfirmedAt) {
		landed = a.LandedAt
	} else if landed, err = c.changeLanded(d); err != nil {
		return domain.Alert{}, err
	}
	reset := !sameTime(a.LandedAt, landed)
	if reset {
		a.LandedAt, a.After, a.ImprovedAt, a.Result, a.ResultReason = landed, nil, nil, "", ""
	}
	if d.State == domain.DossierParked && reading.Message != "" {
		if acceptanceExceeded(&a, reading) {
			a.Result = "parked"
			return c.reopenTokenWaste(current, reading, fmt.Sprintf("Waste rose while change item %s was parked.", d.ID))
		}
		if a.Baseline == nil && reading.Value != nil {
			a.Baseline, a.BaselineUnit = reading.Value, reading.Share.Unit.Unit()
			reset = true
		}
	}
	if landed == nil || c.at.Before(landed.Add(audit.TokenWasteWindow)) {
		if reset {
			return domain.Alert{}, c.recordTokenWaste(current, domain.AlertResolved, domain.EventInboxAggregated, "landing")
		}
		return domain.Alert{}, nil
	}
	if a.After != nil {
		if reading.Cause != a.Cause || !c.at.Before(a.ImprovedAt.Add(audit.TokenWasteWindow)) {
			return reading.Alert, nil
		}
		return domain.Alert{}, nil
	}
	end := landed.Add(audit.TokenWasteWindow)
	share := reading.Share
	if !end.Equal(c.at) {
		shares, err := c.tokenWasteAt(end)
		if err != nil {
			return domain.Alert{}, err
		}
		share = ownerWaste(shares, current.Addressee)
	}
	a.After, err = metrics.WasteMeasures(c.ctx, c.tx, share, end)
	if err != nil {
		return domain.Alert{}, err
	}
	before, after := *a.Before, *a.After
	a.ResultReason = wasteComparisonReason(before.Unit, after.Unit)
	switch {
	case a.ResultReason != "":
		a.Result = "unknown"
	case before.Waste.Percent == nil || after.Waste.Percent == nil ||
		before.Repeated.Percent == nil || after.Repeated.Percent == nil ||
		before.Problems.Percent == nil || after.Problems.Percent == nil:
		a.Result = "unknown"
	case *after.Waste.Percent < *before.Waste.Percent &&
		*after.Repeated.Percent <= *before.Repeated.Percent && *after.Problems.Percent <= *before.Problems.Percent:
		a.ImprovedAt, a.Result = &c.at, "improved"
		return domain.Alert{}, c.recordTokenWaste(current, domain.AlertResolved, domain.EventInboxAggregated, a.Result)
	default:
		a.Result = "did not improve"
	}
	return c.reopenTokenWaste(current, reading, fmt.Sprintf("Change item %s: %s, with %s.", d.ID, a.ResultText(), before.Compare(after)))
}

// changeLanded returns when d was confirmed with its commit on every target, or nil.
func (c command) changeLanded(d domain.Dossier) (*time.Time, error) {
	if d.State != domain.DossierConfirmed || d.ConfirmedAt == nil || !d.HasMerge() || d.Delivery == nil {
		return nil, nil
	}
	// Closing a reopened item as right keeps the already published delivery.
	d.Intent.Rev = d.Delivery.IntentRev
	published, err := dispatch.DeliveryLanded(c.ctx, c.tx, d)
	if err != nil || !published {
		return nil, err
	}
	return d.ConfirmedAt, nil
}

func sameTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

func (c command) reopenTokenWaste(current domain.Alert, reading tokenWasteReading, followup string) (domain.Alert, error) {
	if reading.Message != "" {
		current.Message, current.DossierIDs = reading.Message, reading.DossierIDs
	}
	if followup != "" {
		current.Message = followup + " " + current.Message
	} else {
		current.Message = tokenWasteFollowup(current.Message, current.Answer, reading.Value == nil)
	}
	current.State, current.OpenedAt, current.ResolvedAt = domain.AlertOpen, c.at, nil
	return current, c.recordTokenWaste(current, domain.AlertResolved, domain.EventAlertOpened, "recheck")
}

func ownerWaste(shares []domain.TokenWasteShare, owner domain.ID) domain.TokenWasteShare {
	for _, share := range shares {
		if share.Owner == owner {
			return share
		}
	}
	return domain.TokenWasteShare{Owner: owner, Unavailable: "no finished rounds"}
}

func tokenWasteFollowup(message string, answer *domain.AlertAnswer, unmeasured bool) string {
	const insufficient = "Follow-up unknown (insufficient measurements). "
	message = strings.TrimPrefix(message, insufficient)
	if answer.Result == "unknown" && answer.ResultReason != "" {
		prefix := "Follow-up " + answer.ResultText() + ". "
		return prefix + strings.TrimPrefix(message, prefix)
	}
	if unmeasured || answer.Baseline == nil {
		return insufficient + message
	}
	return message
}

func (c command) recordTokenWaste(alert domain.Alert, before domain.AlertState, event domain.EventKind, reason string) error {
	dossier := domain.FirstIDPtr(alert.DossierIDs)
	if alert.Answer != nil && alert.Answer.ChangeItem != "" {
		item := alert.Answer.ChangeItem
		alert.DossierIDs = domain.OrderedIDs(append(slices.Clone(alert.DossierIDs), item))
		dossier = &item
	}
	ev := c.event(event, domain.EntityAlert, alert.ID, dossier)
	ev.Detail.RelatedIDs = alert.DossierIDs
	ev.Detail.ReasonCode = metrics.TokenWasteRoot + reason
	ev.Detail.Action = c.mark
	if alert.Answer != nil {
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
	if req.ChangeItem != "" && req.Option != "changed" {
		return domain.Alert{}, invalid("only a changed answer can name a change item")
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
			if a := alert.Answer; a != nil && a.By == actor && a.Reason == reason && a.Option == req.Option && a.ChangeItem == req.ChangeItem {
				return alert, nil
			}
			return domain.Alert{}, store.ErrConflict
		}
		if strings.HasPrefix(alert.RootCauseKey, krWasteRoot) {
			if req.ChangeItem != "" {
				if _, err := c.tx.Dossier(ctx, req.ChangeItem); err != nil {
					return domain.Alert{}, err
				}
				alert.DossierIDs = domain.OrderedIDs(append(alert.DossierIDs, req.ChangeItem))
			}
			alert.Answer = &domain.AlertAnswer{Option: req.Option, Reason: reason, By: actor, At: c.at, ChangeItem: req.ChangeItem}
			alert.State, alert.ResolvedAt = domain.AlertResolved, &c.at
			return alert, c.recordTokenWaste(alert, domain.AlertOpen, domain.EventAlertResolved, "kr:"+req.Option)
		}
		if alert.RootCauseKey != metrics.TokenWasteShareRoot+string(actor.ID) {
			return domain.Alert{}, store.ErrConflict
		}
		shares, err := c.tokenWaste()
		if err != nil {
			return domain.Alert{}, err
		}
		share := ownerWaste(shares, actor.ID)
		reading := wasteReading(share)
		answer := &domain.AlertAnswer{Option: req.Option, Reason: reason, By: actor, At: c.at,
			Baseline: reading.Value, BaselineUnit: share.Unit.Unit(), Cause: reading.Cause, ChangeItem: req.ChangeItem}
		before := c.at
		if req.ChangeItem != "" {
			d, err := c.tx.Dossier(ctx, req.ChangeItem)
			if err != nil {
				return domain.Alert{}, err
			}
			if !d.HasMerge() {
				return domain.Alert{}, invalid("change item requires a repository target")
			}
			alert.DossierIDs = domain.OrderedIDs(append(alert.DossierIDs, d.ID))
			landed, err := c.changeLanded(d)
			if err != nil {
				return domain.Alert{}, err
			}
			if landed != nil { // the day before the answer may already run the change
				before = *landed
				if shares, err = c.tokenWasteAt(before); err != nil {
					return domain.Alert{}, err
				}
				share = ownerWaste(shares, actor.ID)
			}
		}
		if req.Option == "changed" {
			answer.Before, err = metrics.WasteMeasures(ctx, c.tx, share, before)
			if err != nil {
				return domain.Alert{}, err
			}
		}
		alert.Answer = answer
		alert.State, alert.ResolvedAt = domain.AlertResolved, &c.at
		return alert, c.recordTokenWaste(alert, domain.AlertOpen, domain.EventAlertResolved, req.Option)
	})
}
