package kernel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type deadlineReader struct {
	ctx       context.Context
	r         store.Reader
	at        time.Time
	locations map[domain.ID]*time.Location
}

func (r deadlineReader) date(due string, owner domain.ID, closed bool) (*domain.Deadline, error) {
	if due == "" {
		return nil, nil
	}
	result := &domain.Deadline{DueOn: due}
	if closed {
		return result, nil
	}
	today, err := r.today(owner)
	if err != nil {
		return nil, err
	}
	result.Overdue = due < today.Format(time.DateOnly)
	result.Ahead = due > today.Format(time.DateOnly)
	result.DueSoon = !result.Overdue && due <= today.AddDate(0, 0, 3).Format(time.DateOnly)
	return result, nil
}

// today is the present time in the owner's time zone, else UTC.
func (r deadlineReader) today(owner domain.ID) (time.Time, error) {
	if owner == "" {
		return r.at.In(time.UTC), nil
	}
	loc := r.locations[owner]
	if loc == nil {
		member, err := r.r.TeamMember(r.ctx, owner)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return time.Time{}, err
		}
		if loc, err = memberLocation(member.Timezone); err != nil {
			return time.Time{}, err
		}
		r.locations[owner] = loc
	}
	return r.at.In(loc), nil
}

func remainingByKR(dossiers []domain.Dossier) map[domain.ID][]domain.Dossier {
	remaining := make(map[domain.ID][]domain.Dossier)
	for _, d := range dossiers {
		if isRemainingDossier(d) {
			remaining[d.KRID] = append(remaining[d.KRID], d)
		}
	}
	return remaining
}

func effectiveKROwner(kr domain.KeyResult, remaining []domain.Dossier) domain.ID {
	if kr.Owner != "" {
		return kr.Owner
	}
	for _, d := range remaining {
		if d.Owner != "" {
			return krOwner(kr.CreatedBy.ID, remaining)
		}
	}
	return ""
}

func (r deadlineReader) item(d domain.Dossier, kr domain.KeyResult, parentClosed bool) (*domain.Deadline, error) {
	due := d.DueOn
	own := due != ""
	if !own {
		due = kr.DueOn
	}
	deadline, err := r.date(due, d.Owner, !isRemainingDossier(d) || kr.Closed || parentClosed)
	if err != nil {
		return nil, err
	}
	if deadline != nil {
		deadline.Own = &own
	}
	return deadline, nil
}

func (r deadlineReader) dossier(d domain.Dossier) (domain.Dossier, error) {
	kr, err := r.r.KeyResult(r.ctx, d.KRID)
	if errors.Is(err, store.ErrNotFound) && d.DueOn == "" {
		return d, nil
	}
	if err != nil || (kr.DueOn == "" && d.DueOn == "") {
		return d, err
	}
	o, err := r.r.Objective(r.ctx, kr.ObjectiveID)
	if err != nil {
		return d, err
	}

	d.Deadline, err = r.item(d, kr, o.Closed)
	return d, err
}

// project annotates copies used by the read models and maintenance.
func (r deadlineReader) project(objectives []domain.Objective, krs []domain.KeyResult, dossiers []domain.Dossier, remaining map[domain.ID][]domain.Dossier) error {
	var err error
	closed := make(map[domain.ID]bool, len(objectives))
	met, total := map[domain.ID]int{}, map[domain.ID]int{}
	for _, kr := range krs {
		total[kr.ObjectiveID]++
		if kr.Closed {
			met[kr.ObjectiveID]++
		}
	}
	for i, o := range objectives {
		closed[o.ID] = o.Closed
		objectives[i].Deadline, err = r.date(o.DueOn, o.Owner, o.Closed)
		if err != nil {
			return err
		}
		objectives[i].Plan, err = r.plan(goalFacts{starts: o.StartsOn, due: o.DueOn, expected: o.Expected, owner: o.Owner, closed: o.Closed,
			reached: known(float64(met[o.ID])), target: known(float64(total[o.ID]))})
		if err != nil {
			return err
		}
	}
	byKR := make(map[domain.ID]domain.KeyResult, len(krs))
	for i, kr := range krs {
		parentClosed := closed[kr.ObjectiveID]
		owner, done := effectiveKROwner(kr, remaining[kr.ID]), kr.Closed || parentClosed
		kr.Deadline, err = r.date(kr.DueOn, owner, done)
		if err != nil {
			return err
		}
		kr.Plan, err = r.plan(goalFacts{starts: kr.StartsOn, due: kr.DueOn, expected: kr.Expected, owner: owner, closed: done,
			reached: reportedNumber("current_value", kr.CurrentValue), target: reportedNumber("target_value", kr.TargetValue)})
		if err != nil {
			return err
		}
		krs[i] = kr
		byKR[kr.ID] = kr
	}
	for i, d := range dossiers {
		kr := byKR[d.KRID]
		dossiers[i].Deadline, err = r.item(d, kr, closed[kr.ObjectiveID])
		if err != nil {
			return err
		}
	}
	return nil
}

func (c command) sweepDeadlines(dossiers []domain.Dossier) error {
	objectives, err := c.tx.Objectives(c.ctx)
	if err != nil {
		return err
	}
	krs, err := c.tx.KeyResults(c.ctx)
	if err != nil {
		return err
	}
	remaining := remainingByKR(dossiers)
	reader := deadlineReader{c.ctx, c.tx, c.at, make(map[domain.ID]*time.Location)}
	if err := reader.project(objectives, krs, dossiers, remaining); err != nil {
		return err
	}
	var desired []domain.Alert
	add := func(id, owner domain.ID, deadline *domain.Deadline, label string, itemIDs []domain.ID) {
		if deadline != nil && deadline.Overdue {
			desired = append(desired, domain.Alert{Kind: domain.AlertOverdue, RootCauseKey: string(id), Addressee: owner,
				Tier: domain.InboxP1, Message: label + " overdue (" + deadline.DueOn + ")", DossierIDs: itemIDs})
		}
	}
	for _, o := range objectives {
		add(o.ID, o.Owner, o.Deadline, o.Handle.Handle, nil)
	}
	for _, kr := range krs {
		if kr.Deadline == nil || !kr.Deadline.Overdue {
			continue
		}
		items := remaining[kr.ID]
		noun := "items"
		if len(items) == 1 {
			noun = "item"
		}
		ids := make([]domain.ID, len(items))
		for i, d := range items {
			ids[i] = d.ID
		}
		// Without a set owner the alert goes to every owner of an open item (SPEC §5.1).
		add(kr.ID, kr.Owner, kr.Deadline, fmt.Sprintf("%s (%d open %s)", kr.Handle.Handle, len(items), noun), ids)
	}
	for _, d := range dossiers {
		if d.DueOn != "" {
			add(d.ID, d.Owner, d.Deadline, d.Handle.Handle, []domain.ID{d.ID})
		}
	}
	return audit.ReconcileAlerts(c.ctx, c.tx, c.s.ids, domain.AlertOverdue, desired, c.at)
}

func (c command) resolveDeadline(id domain.ID, oldDate string) error {
	if oldDate == "" {
		return nil
	}
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	for _, alert := range alerts {
		if alert.Kind == domain.AlertOverdue && strings.HasPrefix(alert.RootCauseKey+":", string(id)+":") {
			if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, c.actor, alert, c.at, "condition_cleared"); err != nil {
				return err
			}
		}
	}
	return nil
}

func dueEntries(goals domain.GoalsView) []domain.DueEntry {
	var entries []domain.DueEntry
	add := func(id domain.ID, handle string, deadline *domain.Deadline) {
		if deadline != nil && (deadline.DueSoon || deadline.Overdue) {
			entries = append(entries, domain.DueEntry{ID: id, Handle: handle, Deadline: deadline})
		}
	}
	for _, progress := range goals.Objectives {
		o := progress.Objective
		add(o.ID, o.Handle.Handle, o.Deadline)
		for _, kr := range progress.KeyResults {
			add(kr.KeyResult.ID, kr.KeyResult.Handle.Handle, kr.KeyResult.Deadline)
		}
	}
	for _, d := range goals.DAG {
		add(d.DossierID, d.Handle, d.Deadline)
	}
	return entries
}
