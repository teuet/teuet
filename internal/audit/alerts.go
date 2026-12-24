package audit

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

func CredentialAlert(poolID domain.ID, owner domain.ID) domain.Alert {
	return domain.Alert{
		Kind: domain.AlertCredentialInvalid, RootCauseKey: "credential_invalid:" + string(poolID),
		Addressee: owner, Tier: domain.InboxP0, PoolID: &poolID,
		Message: fmt.Sprintf("Credential pool %s failed health probe", poolID),
	}
}

func BudgetAlertKey(band, scope string) string {
	return "budget:" + band + ":" + scope
}

func detectorKey(alert domain.Alert) alertKey {
	root := alert.RootCauseKey
	switch root {
	case "budget_stop:team":
		root = BudgetAlertKey("100", "team")
	case "budget_warning:team":
		band := "70"
		if strings.Contains(alert.Message, "85%") {
			band = "85"
		}
		root = BudgetAlertKey(band, "team")
	}
	return alertKey{kind: alert.Kind, root: root}
}

// IsDetectorAlert identifies alerts owned by the deterministic detector catalog.
func IsDetectorAlert(alert domain.Alert) bool {
	switch alert.Kind {
	case domain.AlertIdleWait, domain.AlertLoop, domain.AlertDeliveredUnconfirmed,
		domain.AlertZombie, domain.AlertCredentialInvalid, domain.AlertReadyUnrunnable, domain.AlertDispatchStall,
		domain.AlertRunSilent, domain.AlertL3Absent, domain.AlertNodeLost, domain.AlertNodeFlapping, domain.AlertBaseBroken:
		return true
	case domain.AlertBudgetWarning, domain.AlertBudgetStop:
		return strings.HasPrefix(detectorKey(alert).root, "budget:")
	default:
		return false
	}
}

func budgetAlertScope(a domain.Alert) string {
	key := detectorKey(a)
	if key.kind != domain.AlertBudgetWarning && key.kind != domain.AlertBudgetStop {
		return ""
	}
	rest, ok := strings.CutPrefix(key.root, "budget:")
	if !ok {
		return ""
	}
	_, scope, _ := strings.Cut(rest, ":")
	return scope
}

func CountDetectorAlerts(open []domain.Alert) int {
	keys := make(map[alertKey]bool)
	for _, a := range open {
		if IsDetectorAlert(a) {
			key := detectorKey(a)
			if scope := budgetAlertScope(a); scope != "" {
				key = alertKey{kind: domain.AlertBudgetWarning, root: scope}
			}
			keys[key] = true
		}
	}
	return len(keys)
}

func findOpenAlert(open []domain.Alert, desired domain.Alert) domain.Alert {
	key := detectorKey(desired)
	var match domain.Alert
	scope := budgetAlertScope(desired)
	for _, a := range open {
		if a.Kind == desired.Kind && a.RootCauseKey == desired.RootCauseKey {
			return a
		}
		if detectorKey(a) == key {
			match = a
		} else if match.ID == "" && scope != "" && budgetAlertScope(a) == scope {
			match = a
		}
	}
	return match
}

// ObserveAlert records an immediate condition in the caller's write transaction.
// The sweep later updates its membership or resolves it from the ledger facts.
func ObserveAlert(ctx context.Context, tx store.Tx, ids domain.IDGenerator, actor domain.Principal, next domain.Alert, at time.Time) (domain.Alert, bool, error) {
	open := domain.AlertOpen
	alerts, err := tx.Alerts(ctx, &open)
	if err != nil {
		return domain.Alert{}, false, err
	}
	current := findOpenAlert(alerts, next)
	if current.ID != "" {
		next.DossierIDs = append(slices.Clone(current.DossierIDs), next.DossierIDs...)
		next.Addressee, next.PoolID = current.Addressee, current.PoolID
		currentKey, nextKey := detectorKey(current), detectorKey(next)
		switch {
		case current.Kind == domain.AlertBudgetStop && next.Kind == domain.AlertBudgetWarning:
			return current, false, nil
		case currentKey == nextKey && current.Kind != domain.AlertCredentialInvalid && current.Kind != domain.AlertUpstreamChanged:
			next.Message = current.Message
			if current.Tier == domain.InboxP0 || (current.Tier == domain.InboxP1 && next.Tier == domain.InboxFYI) {
				next.Tier = current.Tier
			}
		}
	}
	return (&engine{ids: ids}).writeAlert(ctx, tx, actor, current, next, at, "")
}

func ResolveAlert(ctx context.Context, tx store.Tx, ids domain.IDGenerator, actor domain.Principal, current domain.Alert, at time.Time, reason string) error {
	_, _, err := (&engine{ids: ids}).writeAlert(ctx, tx, actor, current, domain.Alert{}, at, reason)
	return err
}

func (e *engine) writeAlert(ctx context.Context, tx store.Tx, actor domain.Principal, current, next domain.Alert, at time.Time, reason string) (domain.Alert, bool, error) {
	event := func(kind domain.EventKind, alert domain.Alert, at time.Time, reason string) domain.AuditRow {
		ev := e.event(kind, domain.EntityAlert, alert.ID, domain.FirstIDPtr(alert.DossierIDs), actor, at)
		ev.Detail.RelatedIDs = slices.Clone(alert.DossierIDs)
		ev.Detail.ReasonCode = reason
		return ev
	}

	if reason != "" {
		next = current
		at = laterTime(at, current.OpenedAt)
		next.State, next.ResolvedAt = domain.AlertResolved, &at
		return next, false, tx.UpdateAlert(ctx, domain.AlertOpen, next, event(domain.EventAlertResolved, next, at, reason))
	}

	next.Addressee = normalizeAddressee(next.Addressee)
	next.DossierIDs = domain.OrderedIDs(next.DossierIDs)
	next.State = domain.AlertOpen
	opened := current.ID == ""
	if opened {
		next.ID, next.OpenedAt = e.ids.NewID(), at
		if err := tx.InsertAlert(ctx, next, event(domain.EventAlertOpened, next, at, next.RootCauseKey)); err != nil {
			return domain.Alert{}, false, err
		}
	} else {
		next.ID, next.OpenedAt = current.ID, current.OpenedAt
		if current.Kind == next.Kind && current.RootCauseKey == next.RootCauseKey && current.Addressee == next.Addressee &&
			current.Tier == next.Tier && current.Message == next.Message &&
			slices.Equal(current.DossierIDs, next.DossierIDs) {
			// A fresh upstream edit can repeat a change already named in the alert.
			if next.Kind == domain.AlertUpstreamChanged {
				return current, false, tx.AppendEvent(ctx, event(domain.EventInboxAggregated, next, at, next.RootCauseKey))
			}
			return current, false, nil
		}
		ev := event(domain.EventInboxAggregated, next, at, next.RootCauseKey)
		for _, field := range [][3]string{ // what makes the update news to its addressee
			{"kind", string(current.Kind), string(next.Kind)},
			{"tier", string(current.Tier), string(next.Tier)},
			{"addressee", string(current.Addressee), string(next.Addressee)},
		} {
			if field[1] != field[2] {
				before, _ := json.Marshal(field[1]) // a string always encodes
				after, _ := json.Marshal(field[2])
				ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: field[0], Before: before, After: after})
			}
		}
		if err := tx.UpdateAlert(ctx, domain.AlertOpen, next, ev); err != nil {
			return domain.Alert{}, false, err
		}
	}
	if IsDetectorAlert(next) && (opened || detectorKey(current) != detectorKey(next) || hasNewID(current.DossierIDs, next.DossierIDs)) {
		if err := tx.AppendEvent(ctx, event(domain.EventDetectorAlert, next, at, next.RootCauseKey)); err != nil {
			return domain.Alert{}, false, err
		}
	}
	return next, opened || (next.Tier == domain.InboxP0 && current.Tier != domain.InboxP0), nil
}

// ReconcileAlerts gives every alert of one kind the deduplication and lifecycle of detector alerts.
func ReconcileAlerts(ctx context.Context, tx store.Tx, ids domain.IDGenerator, kind domain.AlertKind, alerts []domain.Alert, at time.Time) error {
	desired := make(map[alertKey]domain.Alert, len(alerts))
	for _, alert := range alerts {
		desired[detectorKey(alert)] = alert
	}
	_, err := (&engine{ids: ids}).reconcileAlerts(ctx, tx, desired, func(alert domain.Alert) bool {
		return alert.Kind == kind
	}, at)
	return err
}
