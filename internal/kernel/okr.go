package kernel

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// OKR restructuring (SPEC §2.6): the human owner edits titles, closes and reopens Objectives and
// Key Results, moves a KR to another Objective, and rebinds a dossier to another KR. Each change
// is one audited event; a move gives the entity the next ordinal under its new parent and keeps
// the replaced handle resolving.

func (s *service) EditObjective(ctx context.Context, actor domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) error {
	patch := domain.FirstGoalFields(fields)
	if title != "" || (patch.Owner == nil && patch.DueOn == nil && patch.TargetValue == nil && patch.CurrentValue == nil) {
		if err := requireTitle(title); err != nil {
			return err
		}
	}
	return s.restructure(ctx, actor, func(c command) error {
		if id == unfiledObjective {
			return invalid("Unfiled is maintained by the project space")
		}
		o, err := c.tx.Objective(ctx, id)
		if err != nil {
			return err
		}
		return c.setObjective(o, domain.EventOKREdited, func(next *domain.Objective) {
			if title != "" {
				next.Title = title
			}
		}, patch)
	})
}

func (s *service) SetObjectiveClosed(ctx context.Context, actor domain.Principal, id domain.ID, closed bool) error {
	return s.restructure(ctx, actor, func(c command) error {
		if id == unfiledObjective {
			return invalid("Unfiled is maintained by the project space")
		}
		o, err := c.tx.Objective(ctx, id)
		if err != nil || o.Closed == closed {
			return err
		}
		kind := domain.EventOKRReopened
		if closed {
			kind = domain.EventOKRClosed
			krs, err := c.krsOf(id)
			if err != nil {
				return err
			}
			if err := c.requireNoOpenWork(o.Handle.Handle, krs...); err != nil {
				return err
			}
			for _, kr := range krs {
				if err := c.resolveDeadline(kr.ID, kr.DueOn); err != nil {
					return err
				}
			}
		}
		return c.setObjective(o, kind, func(o *domain.Objective) { o.Closed = closed })
	})
}

func (s *service) EditKeyResult(ctx context.Context, actor domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) error {
	patch := domain.FirstGoalFields(fields)
	if title != "" || (patch.Owner == nil && patch.DueOn == nil && patch.TargetValue == nil && patch.CurrentValue == nil) {
		if err := requireTitle(title); err != nil {
			return err
		}
	}
	return s.restructure(ctx, actor, func(c command) error {
		if id == domain.UnfiledKR {
			return invalid("Unfiled is maintained by the project space")
		}
		kr, err := c.tx.KeyResult(ctx, id)
		if err != nil {
			return err
		}
		return c.setKeyResult(kr, domain.EventOKREdited, func(next *domain.KeyResult) {
			if title != "" {
				next.Title = title
			}
		}, patch)
	})
}

// SetKeyResultClosed closes or reopens a Key Result. Closing ACHIEVES it (SPEC §2.6): allowed
// whenever its remaining dossiers are all confirmed or cancelled (no open, running, or delivered
// ones). ClosedAt records when; it is cleared on reopen. Achieved Key Results stay visible
// everywhere, never hidden.
func (s *service) SetKeyResultClosed(ctx context.Context, actor domain.Principal, id domain.ID, closed bool) error {
	return s.restructure(ctx, actor, func(c command) error {
		if id == domain.UnfiledKR {
			return invalid("Unfiled is maintained by the project space")
		}
		kr, err := c.tx.KeyResult(ctx, id)
		if err != nil || kr.Closed == closed {
			return err
		}
		kind := domain.EventOKRReopened
		if closed {
			kind = domain.EventOKRClosed
			if err := c.requireNoOpenWork(kr.Handle.Handle, kr); err != nil {
				return err
			}
		}
		at := c.at
		return c.setKeyResult(kr, kind, func(kr *domain.KeyResult) {
			kr.Closed = closed
			if closed {
				kr.ClosedAt = &at
			} else {
				kr.ClosedAt = nil
			}
		})
	})
}

// MoveKeyResult reparents a KR under another open Objective; its dossiers' handles follow.
func (s *service) MoveKeyResult(ctx context.Context, actor domain.Principal, id, objectiveID domain.ID) error {
	return s.restructure(ctx, actor, func(c command) error {
		if id == domain.UnfiledKR || objectiveID == unfiledObjective {
			return invalid("Unfiled is maintained by the project space")
		}
		kr, err := c.tx.KeyResult(ctx, id)
		if err != nil || kr.ObjectiveID == objectiveID {
			return err
		}
		target, err := c.tx.Objective(ctx, objectiveID)
		if err != nil {
			return err
		}
		if target.Closed {
			return invalid("objective " + target.Handle.Handle + " is closed")
		}
		n, err := c.tx.NextOrdinal(ctx, domain.EntityKeyResult, objectiveID)
		if err != nil {
			return err
		}
		return c.setKeyResult(kr, domain.EventOKRMoved, func(kr *domain.KeyResult) {
			kr.ObjectiveID, kr.Handle = objectiveID, domain.NewHandle(target.Handle.Handle, "KR", n)
			kr.Handle.Alias = kr.Alias
		})
	})
}

// MoveDossier rebinds a dossier, in any state, to another open Key Result. Leases, claims, runs,
// and evidence are untouched; the dossier takes the next ordinal under the target KR.
func (s *service) MoveDossier(ctx context.Context, actor domain.Principal, id domain.ID, base domain.Revision, krID domain.ID) (domain.Dossier, error) {
	if !canPlan(actor) {
		return domain.Dossier{}, ErrForbidden
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Dossier, error) {
		d, err := c.tx.Dossier(ctx, id)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.requireMayChangeItem(d.Owner); err != nil {
			return domain.Dossier{}, err
		}
		if d.Rev != base {
			return domain.Dossier{}, store.StaleRevision(d.ID, d.Rev)
		}
		if krID == "" {
			krID, err = c.unfiled()
			if err != nil {
				return domain.Dossier{}, err
			}
		}
		if d.KRID == krID {
			return d, nil
		}
		if err := c.requireOpenKR(krID); err != nil {
			return domain.Dossier{}, err
		}
		kr, err := c.tx.KeyResult(ctx, krID)
		if err != nil {
			return domain.Dossier{}, err
		}
		n, err := c.tx.NextOrdinal(ctx, domain.EntityDossier, krID)
		if err != nil {
			return domain.Dossier{}, err
		}
		next := d
		next.KRID, next.Ordinal = krID, n
		next.Handle = domain.NewHandle(kr.Handle.Handle, "W", n)
		next.Handle.Alias = d.Alias
		next, err = c.save(d, next, domain.EventDossierMoved, domain.EventDetail{RelatedIDs: []domain.ID{d.KRID, krID}})
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := coord.RehomeDossier(ctx, c.tx, c.s.ids, next, c.at); err != nil {
			return domain.Dossier{}, err
		}
		return next, c.tx.RememberHandle(ctx, domain.FormerHandle{Handle: d.Handle.Handle, Kind: domain.EntityDossier,
			ID: d.ID, ParentID: d.KRID, Ordinal: d.Ordinal})
	})
}

// RenumberObjectives (SPEC §2.6, human only) assigns O1..On to the OPEN objectives in priority
// order and A1..Am to the archived ones in their original order, so the active milestones read
// from 1 no matter how many earlier objectives were archived. Every replaced handle — the
// objective, its Key Results, and their dossiers — is recorded as a former handle that keeps
// resolving; Key Result and dossier ordinals are unchanged. One audited event per renumbered
// objective, all in the same transaction (K3).
func (s *service) RenumberObjectives(ctx context.Context, actor domain.Principal) error {
	if actor.Kind != domain.PrincipalHuman {
		return ErrForbidden
	}
	return s.restructure(ctx, actor, func(c command) error {
		objs, err := c.tx.Objectives(ctx)
		if err != nil {
			return err
		}
		open := make([]domain.Objective, 0, len(objs))
		archived := make([]domain.Objective, 0, len(objs))
		for _, o := range objs {
			if o.Closed {
				archived = append(archived, o)
			} else {
				open = append(open, o)
			}
		}
		slices.SortFunc(open, func(a, b domain.Objective) int {
			return cmp.Or(cmp.Compare(a.Priority, b.Priority), cmp.Compare(a.Ordinal, b.Ordinal))
		})
		slices.SortFunc(archived, func(a, b domain.Objective) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
		if err := c.renumber(open, "O"); err != nil {
			return err
		}
		return c.renumber(archived, "A")
	})
}

func (c command) renumber(objs []domain.Objective, marker string) error {
	for i, o := range objs {
		newHandle := fmt.Sprintf("%s%d", marker, i+1)
		if o.Handle.Handle == newHandle {
			continue
		}
		if err := c.setObjective(o, domain.EventOKRMoved, func(next *domain.Objective) { next.Handle.Handle = newHandle }); err != nil {
			return err
		}
	}
	return nil
}

// restructure applies a goal edit. Only an L3 credential needs a session proof for it: a person
// changes goals beside any supervisor, and a supplied proof is still checked (SPEC §8.3).
func (s *service) restructure(ctx context.Context, actor domain.Principal, apply func(command) error) error {
	if !canPlan(actor) {
		return ErrForbidden
	}
	_, err := mutate(ctx, s, actor, actor.Kind == domain.PrincipalL3, func(c command) (struct{}, error) { return struct{}{}, apply(c) })
	return err
}

func requireTitle(title string) error {
	if strings.TrimSpace(title) == "" {
		return invalid("title must not be empty")
	}
	return nil
}

func (c command) setObjective(o domain.Objective, kind domain.EventKind, change func(*domain.Objective), fields ...domain.GoalFields) error {
	next := o
	change(&next)
	ev := c.event(kind, domain.EntityObjective, o.ID, nil)
	var err error
	if ev.Detail.Changes, err = fieldChange(nil, "title", o.Title, next.Title); err != nil {
		return err
	}
	if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, "closed", o.Closed, next.Closed); err != nil {
		return err
	}
	if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, "handle", o.Handle.Handle, next.Handle.Handle); err != nil {
		return err
	}
	if err := c.applyGoalFields(domain.FirstGoalFields(fields), &next.Owner, &next.DueOn, nil, nil, &ev.Detail); err != nil {
		return err
	}
	if len(ev.Detail.Changes) == 0 {
		return nil
	}
	if o.DueOn != next.DueOn || (!o.Closed && next.Closed) {
		if err := c.resolveDeadline(o.ID, o.DueOn); err != nil {
			return err
		}
	}
	return c.tx.SetObjective(c.ctx, next, ev)
}

func (c command) setKeyResult(kr domain.KeyResult, kind domain.EventKind, change func(*domain.KeyResult), fields ...domain.GoalFields) error {
	next := kr
	change(&next)
	ev := c.event(kind, domain.EntityKeyResult, kr.ID, nil)
	var err error
	for _, f := range []struct {
		name          string
		before, after any
	}{
		{"title", kr.Title, next.Title}, {"closed", kr.Closed, next.Closed}, {"closed_at", kr.ClosedAt, next.ClosedAt},
		{"objective_id", kr.ObjectiveID, next.ObjectiveID}, {"handle", kr.Handle.Handle, next.Handle.Handle},
	} {
		if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, f.name, f.before, f.after); err != nil {
			return err
		}
	}
	ev.Detail.RelatedIDs = []domain.ID{kr.ObjectiveID, next.ObjectiveID}
	patch := domain.FirstGoalFields(fields)
	if patch.CurrentValue != nil && c.actor.Kind == domain.PrincipalL3 {
		owner := kr.Owner
		if owner == "" {
			dossiers, err := c.tx.Dossiers(c.ctx)
			if err != nil {
				return err
			}
			owner = effectiveKROwner(kr, remainingByKR(dossiers)[kr.ID])
		}
		if owner == "" || c.planner == nil || c.planner.MemberID != owner {
			return ErrForbidden
		}
	}
	if err := c.applyGoalFields(patch, &next.Owner, &next.DueOn, &next.TargetValue, &next.CurrentValue, &ev.Detail); err != nil {
		return err
	}
	if len(ev.Detail.Changes) == 0 {
		return nil
	}
	if kr.DueOn != next.DueOn || (!kr.Closed && next.Closed) {
		if err := c.resolveDeadline(kr.ID, kr.DueOn); err != nil {
			return err
		}
	}
	if err := c.tx.SetKeyResult(c.ctx, next, ev); err != nil {
		return err
	}
	if kr.DueOn != next.DueOn {
		dossiers, err := c.tx.ActiveDossiers(c.ctx)
		if err != nil {
			return err
		}
		for _, d := range dossiers {
			if d.KRID == kr.ID && d.DueOn == "" {
				if err := c.noteUpstream(d, "new_date"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (c command) krsOf(objectiveID domain.ID) ([]domain.KeyResult, error) {
	all, err := c.tx.KeyResults(c.ctx)
	return slices.DeleteFunc(all, func(kr domain.KeyResult) bool { return kr.ObjectiveID != objectiveID }), err
}

// requireNoOpenWork rejects closing name while any of krs holds an open, running, or delivered dossier.
func (c command) requireNoOpenWork(name string, krs ...domain.KeyResult) error {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	var busy []string
	for _, d := range dossiers {
		if d.State != domain.DossierOpen && d.State != domain.DossierRunning && d.State != domain.DossierDelivered {
			continue
		}
		if slices.ContainsFunc(krs, func(kr domain.KeyResult) bool { return kr.ID == d.KRID }) {
			busy = append(busy, d.Handle.Handle+" ("+string(d.State)+")")
		}
	}
	if len(busy) == 0 {
		return nil
	}
	slices.Sort(busy)
	return invalid("cannot close " + name + ": open work remains in " + strings.Join(busy, ", ") + "; move or finish it first")
}

// requireOpenKR rejects a KR that is closed or sits under a closed Objective.
func (c command) requireOpenKR(krID domain.ID) error {
	kr, err := c.tx.KeyResult(c.ctx, krID)
	if err != nil {
		return err
	}
	o, err := c.tx.Objective(c.ctx, kr.ObjectiveID)
	if err != nil {
		return err
	}
	if kr.Closed || o.Closed {
		return invalid("key result " + kr.Handle.Handle + " is closed")
	}
	return nil
}
