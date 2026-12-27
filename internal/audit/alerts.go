package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
		domain.AlertRunSilent, domain.AlertMergeCheckSlow, domain.AlertL3Absent, domain.AlertNodeLost, domain.AlertNodeFlapping, domain.AlertBaseBroken:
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

// addressAlerts gives each person an alert of their own. One without an addressee goes to the
// owners of its items, each with their own items, and without an owner to the people of the space.
func addressAlerts(ctx context.Context, r store.Reader, existing, alerts []domain.Alert) ([]domain.Alert, error) {
	byCause := map[alertKey]map[domain.ID]domain.Alert{}
	add := func(alert domain.Alert, to domain.ID, items []domain.ID) {
		key := detectorKey(alert)
		if byCause[key] == nil {
			byCause[key] = map[domain.ID]domain.Alert{}
		}
		alert.Addressee, alert.DossierIDs = to, slices.Concat(byCause[key][to].DossierIDs, items)
		byCause[key][to] = alert
	}
	for _, alert := range alerts {
		if alert.Addressee != "" {
			add(alert, alert.Addressee, alert.DossierIDs)
			continue
		}
		owned := map[domain.ID][]domain.ID{}
		for _, id := range alert.DossierIDs {
			d, err := r.Dossier(ctx, id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if d.Owner != "" {
				owned[d.Owner] = append(owned[d.Owner], id)
			}
		}
		for owner, items := range owned {
			add(alert, owner, items)
		}
		if len(owned) == 0 {
			people, err := spacePeople(ctx, r)
			if err != nil {
				return nil, err
			}
			for _, id := range people {
				add(alert, id, alert.DossierIDs)
			}
		}
	}
	var out []domain.Alert
	for _, key := range slices.SortedFunc(maps.Keys(byCause), compareAlertKey) {
		out = append(out, separateRoots(existing, byCause[key])...)
	}
	return out, nil
}

// separateRoots keeps the root cause of the alerts of one cause for one person: whose open alert
// has it, else the first without an open alert. The key of every other ends with its addressee.
func separateRoots(existing []domain.Alert, byPerson map[domain.ID]domain.Alert) []domain.Alert {
	people := slices.Sorted(maps.Keys(byPerson))
	open := func(id domain.ID, root string) bool {
		return slices.ContainsFunc(existing, func(a domain.Alert) bool {
			return a.Kind == byPerson[id].Kind && a.RootCauseKey == root && a.Addressee == id
		})
	}
	first := slices.IndexFunc(people, func(id domain.ID) bool { return open(id, byPerson[id].RootCauseKey) })
	if first < 0 {
		first = slices.IndexFunc(people, func(id domain.ID) bool { return !open(id, personRoot(byPerson[id])) })
	}
	out := make([]domain.Alert, len(people))
	for i, id := range people {
		out[i] = byPerson[id]
		if i != first {
			out[i].RootCauseKey = personRoot(out[i])
		}
	}
	return out
}

// personRoot is the root cause key of an alert that several people have.
func personRoot(a domain.Alert) string { return a.RootCauseKey + ":" + string(a.Addressee) }

// spacePeople lists the members of the space, or without a team the owners of its nodes and items.
func spacePeople(ctx context.Context, r store.Reader) ([]domain.ID, error) {
	members, err := r.TeamMembers(ctx)
	if err != nil {
		return nil, err
	}
	var ids []domain.ID
	for _, m := range members {
		ids = append(ids, m.ID)
	}
	if len(ids) == 0 {
		nodes, err := r.Nodes(ctx)
		if err != nil {
			return nil, err
		}
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			ids = append(ids, n.Owner)
		}
		for _, d := range dossiers {
			ids = append(ids, d.Owner)
		}
	}
	ids = slices.DeleteFunc(domain.OrderedIDs(ids), func(id domain.ID) bool { return id == "" || id == domain.L0ActorID })
	if len(ids) == 0 {
		ids = []domain.ID{fallbackAddressee}
	}
	return ids, nil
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
	if next.Kind == domain.AlertFailover || next.Kind == domain.AlertRuleComparison {
		// Several people may have one of the same cause.
		if slices.ContainsFunc(alerts, func(a domain.Alert) bool {
			return a.Kind == next.Kind && (a.RootCauseKey == personRoot(next) || a.RootCauseKey == next.RootCauseKey && a.Addressee != next.Addressee)
		}) {
			next.RootCauseKey = personRoot(next)
		}
	}
	current := findOpenAlert(alerts, next)
	if current.ID != "" {
		next.DossierIDs = append(slices.Clone(current.DossierIDs), next.DossierIDs...)
		next.Addressee, next.PoolID = current.Addressee, current.PoolID
		currentKey, nextKey := detectorKey(current), detectorKey(next)
		switch {
		case current.Kind == domain.AlertBudgetStop && next.Kind == domain.AlertBudgetWarning:
			return current, false, nil
		case currentKey == nextKey && current.Kind != domain.AlertCredentialInvalid && current.Kind != domain.AlertUpstreamChanged && current.Kind != domain.AlertNotice:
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
		if current.Kind == domain.AlertTokenWaste {
			reason = string(current.Kind) + ":" + reason
		}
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
	_, err := (&engine{ids: ids}).reconcileAlerts(ctx, tx, alerts, func(alert domain.Alert) bool {
		return alert.Kind == kind
	}, at)
	return err
}
