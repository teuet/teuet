package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
	if title != "" || patch.Empty() {
		if err := requireTitle(title); err != nil {
			return err
		}
	}
	_, err := goalMutation(ctx, s, actor, patch.MessageRelay, false, func(c command) (struct{}, error) {
		if id == unfiledObjective {
			return struct{}{}, invalid("Unfiled is maintained by the project space")
		}
		o, err := c.tx.Objective(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.setObjective(o, domain.EventOKREdited, func(next *domain.Objective) {
			if title != "" {
				next.Title = title
			}
		}, patch)
	})
	return err
}

func (s *service) SetObjectiveClosed(ctx context.Context, actor domain.Principal, id domain.ID, closed bool, relay ...domain.MessageRelay) error {
	_, err := goalMutation(ctx, s, actor, domain.FirstRelay(relay), false, func(c command) (struct{}, error) {
		if id == unfiledObjective {
			return struct{}{}, invalid("Unfiled is maintained by the project space")
		}
		o, err := c.tx.Objective(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		kind := domain.EventOKRReopened
		if closed {
			kind = domain.EventOKRClosed
		}
		if o.Closed == closed {
			return struct{}{}, c.setObjective(o, kind, func(*domain.Objective) {})
		}
		if closed {
			krs, err := c.krsOf(id)
			if err != nil {
				return struct{}{}, err
			}
			if err := c.requireNoOpenWork(o.Handle.Handle, krs...); err != nil {
				return struct{}{}, err
			}
			for _, kr := range krs {
				if err := c.resolveDeadline(kr.ID, kr.DueOn); err != nil {
					return struct{}{}, err
				}
			}
		}
		return struct{}{}, c.setObjective(o, kind, func(o *domain.Objective) { o.Closed = closed })
	})
	return err
}

func (s *service) EditKeyResult(ctx context.Context, actor domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) error {
	patch := domain.FirstGoalFields(fields)
	if title != "" || patch.Empty() {
		if err := requireTitle(title); err != nil {
			return err
		}
	}
	ownerL3 := title == "" && patch.Owner == nil && patch.StartsOn == nil && patch.DueOn == nil &&
		patch.Expected == nil && patch.TargetValue == nil
	_, err := goalMutation(ctx, s, actor, patch.MessageRelay, ownerL3, func(c command) (struct{}, error) {
		if id == domain.UnfiledKR {
			return struct{}{}, invalid("Unfiled is maintained by the project space")
		}
		kr, err := c.tx.KeyResult(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.setKeyResult(kr, domain.EventOKREdited, func(next *domain.KeyResult) {
			if title != "" {
				next.Title = title
			}
		}, patch)
	})
	return err
}

// SetKeyResultClosed closes or reopens a Key Result. Closing ACHIEVES it (SPEC §2.6): allowed
// whenever its remaining dossiers are all confirmed or cancelled (no open, running, or delivered
// ones). ClosedAt records when; it is cleared on reopen. Achieved Key Results stay visible
// everywhere, never hidden. A supervisor closes one of its own person without their words when
// supervisorCloses allows it. The reason is recorded with the event.
func (s *service) SetKeyResultClosed(ctx context.Context, actor domain.Principal, id domain.ID, closed bool, reason string, relay ...domain.MessageRelay) error {
	reason = redact(strings.TrimSpace(reason))
	if utf8.RuneCountInString(reason) > domain.ReasonMax || strings.ContainsFunc(reason, unicode.IsControl) {
		return invalid(fmt.Sprintf("reason must be one line of at most %d characters", domain.ReasonMax))
	}
	_, err := goalMutation(ctx, s, actor, domain.FirstRelay(relay), closed, func(c command) (struct{}, error) {
		if id == domain.UnfiledKR {
			return struct{}{}, invalid("Unfiled is maintained by the project space")
		}
		kr, err := c.tx.KeyResult(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		kind := domain.EventOKRReopened
		if closed {
			kind = domain.EventOKRClosed
		}
		note := domain.GoalFields{Reason: reason}
		if closed && actor.Kind == domain.PrincipalL3 && c.relay == nil {
			if note.Reason, err = c.supervisorCloses(kr, reason); err != nil {
				return struct{}{}, err
			}
		}
		if kr.Closed == closed {
			return struct{}{}, c.setKeyResult(kr, kind, func(*domain.KeyResult) {}, note)
		}
		if closed {
			if err := c.requireNoOpenWork(kr.Handle.Handle, kr); err != nil {
				return struct{}{}, err
			}
		}
		at := c.at
		return struct{}{}, c.setKeyResult(kr, kind, func(kr *domain.KeyResult) {
			kr.Closed = closed
			if closed {
				kr.ClosedAt = &at
			} else {
				kr.ClosedAt = nil
			}
		}, note)
	})
	return err
}

// supervisorCloses lets the supervisor of the person kr belongs to close it once all its items are
// done or cancelled and its due date has passed or a reason says how the target was met (SPEC
// §2.6.1). It returns the reason to record.
func (c command) supervisorCloses(kr domain.KeyResult, reason string) (string, error) {
	members, err := c.tx.TeamMembers(c.ctx)
	if err != nil {
		return "", err
	}
	person := goalPerson(kr, members)
	if person == "" || c.planner == nil || c.planner.MemberID != person {
		return "", forbidden("only the supervisor of the person this key result belongs to closes it without their words")
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return "", err
	}
	dossiers = slices.DeleteFunc(dossiers, func(d domain.Dossier) bool { return d.KRID != kr.ID })
	if len(dossiers) == 0 {
		return "", invalid("key result " + kr.Handle.Handle + " has had no work; its person closes it")
	}
	if i := slices.IndexFunc(dossiers, isRemainingDossier); i >= 0 {
		return "", invalid(fmt.Sprintf("cannot close %s: %s is %s; a supervisor closes a key result when all its items are done or cancelled",
			kr.Handle.Handle, dossiers[i].Handle.Handle, dossiers[i].State))
	}
	deadline, err := deadlineReader{c.ctx, c.tx, c.at, map[domain.ID]*time.Location{}}.date(kr.DueOn, person, false)
	if err != nil {
		return "", err
	}
	if reason == "" && deadline != nil && deadline.Overdue {
		return "due date " + kr.DueOn + " passed", nil
	}
	if reason == "" {
		return "", invalid("the due date of " + kr.Handle.Handle + " has not passed; say with --reason how the target was met")
	}
	return reason, nil
}

// MoveKeyResult reparents a KR under another open Objective; its dossiers' handles follow.
func (s *service) MoveKeyResult(ctx context.Context, actor domain.Principal, id, objectiveID domain.ID, relay ...domain.MessageRelay) error {
	_, err := goalMutation(ctx, s, actor, domain.FirstRelay(relay), false, func(c command) (struct{}, error) {
		if id == domain.UnfiledKR || objectiveID == unfiledObjective {
			return struct{}{}, invalid("Unfiled is maintained by the project space")
		}
		kr, err := c.tx.KeyResult(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		if kr.ObjectiveID == objectiveID {
			return struct{}{}, c.setKeyResult(kr, domain.EventOKRMoved, func(*domain.KeyResult) {})
		}
		target, err := c.openDestinationObjective(objectiveID, false)
		if err != nil {
			return struct{}{}, err
		}
		n, err := c.tx.NextOrdinal(ctx, domain.EntityKeyResult, objectiveID)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.setKeyResult(kr, domain.EventOKRMoved, func(kr *domain.KeyResult) {
			kr.ObjectiveID, kr.Handle = objectiveID, domain.NewHandle(target.Handle.Handle, "KR", n)
		})
	})
	return err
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
		if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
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

// goalMutation authorizes a goal add or edit: a person acts directly (with no relay fields), while
// a supervisor acts only for the person it works for with a verified message (SPEC §7.5), except
// when it only reports a Key Result's current value or closes one (supervisorCloses).
func goalMutation[T any](ctx context.Context, s *service, actor domain.Principal, relay domain.MessageRelay, allowUnrelayedL3 bool,
	apply func(command) (T, error),
) (T, error) {
	var zero T
	if !canPlan(actor) {
		return zero, ErrForbidden
	}
	if actor.Kind == domain.PrincipalHuman {
		if relay.Any() {
			return zero, ErrForbidden
		}
		return mutate(ctx, s, actor, false, apply)
	}
	verify := s.messageVerifier(ctx, relay)
	return mutate(ctx, s, actor, true, func(c command) (T, error) {
		if !relay.Any() && allowUnrelayedL3 {
			return apply(c)
		}
		if !relay.Any() {
			return zero, fmt.Errorf("%w: a supervisor needs the words of its person: pass --on-behalf-of, --source-msg-id and --quote", ErrForbidden)
		}
		if c.planner == nil || relay.OnBehalfOf != c.planner.MemberID {
			return zero, fmt.Errorf("%w: supervisor can only act for the person it works for", ErrForbidden)
		}
		if err := verifyRelayedMessage(actor, relay, c.at, verify); err != nil {
			return zero, err
		}
		r := relay
		c.relay = &r
		return apply(c)
	})
}

func (c command) openDestinationObjective(objectiveID domain.ID, reopenHint bool) (domain.Objective, error) {
	target, err := c.tx.Objective(c.ctx, objectiveID)
	if err != nil {
		return domain.Objective{}, err
	}
	if target.Closed {
		if reopenHint {
			return domain.Objective{}, invalid("objective " + target.Handle.Handle + " is closed; reopen it first: teuet objective reopen " + target.Handle.Handle)
		}
		return domain.Objective{}, invalid("objective " + target.Handle.Handle + " is closed")
	}
	return target, nil
}

const relayedGoalRevertedReason = "relayed_goal_reverted"

var relayedGoalKinds = []domain.EventKind{
	domain.EventOKREntered, domain.EventOKREdited, domain.EventOKRPrioritySet,
	domain.EventOKRClosed, domain.EventOKRReopened, domain.EventOKRMoved,
}

// RevertRelayedGoal takes back the exact relayed goal audit event id a supervisor made in actor's
// name (SPEC §7.5), only while it is still the last change of that goal. A new goal is closed; an
// edited goal is restored; any active work under a closed goal is kept and parked with the reason.
func (s *service) RevertRelayedGoal(ctx context.Context, actor domain.Principal, id domain.ID) error {
	if actor.Kind != domain.PrincipalHuman {
		return ErrForbidden
	}
	return s.restructure(ctx, actor, func(c command) error {
		rows, err := c.tx.Audit(ctx, store.AuditFilter{Kinds: relayedGoalKinds})
		if err != nil {
			return err
		}
		reverted := make(map[domain.ID]bool)
		for _, row := range rows {
			if row.Detail.ReasonCode == relayedGoalRevertedReason && len(row.Detail.RelatedIDs) > 0 {
				reverted[row.Detail.RelatedIDs[0]] = true
			}
		}
		origIdx := -1
		for i := range rows {
			if rows[i].EventID == id && rows[i].Detail.Relay != nil {
				origIdx = i
				break
			}
		}
		if origIdx < 0 {
			return store.ErrNotFound
		}
		orig := rows[origIdx]
		if orig.Detail.Relay.OnBehalfOf != actor.ID {
			return ErrForbidden
		}
		if reverted[orig.EventID] {
			return invalid("relayed goal change " + string(orig.EventID) + " was already taken back")
		}
		return c.revertRelayedGoal(orig, rows[origIdx+1:])
	})
}

func (c command) revertRelayedGoal(orig domain.AuditRow, later []domain.AuditRow) error {
	mark := func(ev *domain.AuditRow) {
		ev.Detail.ReasonCode = relayedGoalRevertedReason
		ev.Detail.RelatedIDs = append([]domain.ID{orig.EventID}, ev.Detail.RelatedIDs...)
		ev.Detail.HumanIntervention = true
	}
	parkUnder := func(handle string, krs ...domain.KeyResult) error {
		dossiers, err := c.tx.Dossiers(c.ctx)
		if err != nil {
			return err
		}
		for _, d := range dossiers {
			if d.State != domain.DossierOpen && d.State != domain.DossierRunning && d.State != domain.DossierDelivered {
				continue
			}
			if !slices.ContainsFunc(krs, func(kr domain.KeyResult) bool { return kr.ID == d.KRID }) {
				continue
			}
			// Another person's item stays as it is, also for the space owner: this command does not name it.
			if ok, err := c.mayChangeItem(d.Owner, ""); err != nil {
				return err
			} else if !ok {
				continue
			}
			reason := domain.ParkReason{Kind: domain.ParkSteer, Text: fmt.Sprintf("goal %s taken back by %s", handle, c.actor.ID)}
			detail := domain.EventDetail{ReasonCode: relayedGoalRevertedReason, RelatedIDs: []domain.ID{orig.EventID}, HumanIntervention: true}
			if _, err := c.park(d, reason, detail); err != nil {
				return err
			}
		}
		return nil
	}
	if orig.EntityKind == domain.EntityObjective {
		o, err := c.tx.Objective(c.ctx, orig.EntityID)
		if err != nil {
			return err
		}
		if goalChangedSince(orig, later) {
			return invalid("cannot take back: objective " + o.Handle.Handle + " was changed since; edit it with teuet objective edit " + o.Handle.Handle)
		}
		if orig.Kind != domain.EventOKREntered && len(orig.Detail.Changes) == 0 {
			ev := c.event(orig.Kind, domain.EntityObjective, o.ID, nil)
			mark(&ev)
			return c.tx.AppendEvent(c.ctx, ev)
		}
		if orig.Kind == domain.EventOKRPrioritySet {
			before, ok := changeBefore[int](orig.Detail.Changes, "priority")
			if !ok {
				return invalid("cannot restore priority")
			}
			ev := c.event(domain.EventOKRPrioritySet, domain.EntityObjective, o.ID, nil)
			mark(&ev)
			ev.Detail.Changes, err = fieldChange(nil, "priority", o.Priority, before)
			if err != nil {
				return err
			}
			if len(ev.Detail.Changes) == 0 {
				return c.tx.AppendEvent(c.ctx, ev)
			}
			return c.tx.SetObjectivePriority(c.ctx, o.ID, before, ev)
		}
		next, kind := o, orig.Kind
		switch orig.Kind {
		case domain.EventOKREntered, domain.EventOKRReopened:
			kind = domain.EventOKRClosed
			krs, err := c.krsOf(o.ID)
			if err != nil {
				return err
			}
			if err := parkUnder(o.Handle.Handle, krs...); err != nil {
				return err
			}
			for _, kr := range krs {
				if err := c.resolveDeadline(kr.ID, kr.DueOn); err != nil {
					return err
				}
			}
			next.Closed = true
		case domain.EventOKRClosed:
			kind = domain.EventOKRReopened
			next.Closed = false
		case domain.EventOKREdited:
			restore(orig.Detail.Changes, "title", &next.Title)
			restore(orig.Detail.Changes, "owner", &next.Owner)
			restore(orig.Detail.Changes, "starts_on", &next.StartsOn)
			restore(orig.Detail.Changes, "due_on", &next.DueOn)
			restore(orig.Detail.Changes, "expected", &next.Expected)
		}
		ev := c.event(kind, domain.EntityObjective, o.ID, nil)
		mark(&ev)
		for _, f := range []struct {
			name          string
			before, after any
		}{
			{"title", o.Title, next.Title}, {"closed", o.Closed, next.Closed},
			{"owner", o.Owner, next.Owner}, {"starts_on", o.StartsOn, next.StartsOn},
			{"due_on", o.DueOn, next.DueOn}, {"expected", o.Expected, next.Expected},
		} {
			if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, f.name, f.before, f.after); err != nil {
				return err
			}
		}
		if o.DueOn != next.DueOn || (!o.Closed && next.Closed) {
			if err := c.resolveDeadline(o.ID, o.DueOn); err != nil {
				return err
			}
		}
		if len(ev.Detail.Changes) == 0 {
			return c.tx.AppendEvent(c.ctx, ev)
		}
		return c.tx.SetObjective(c.ctx, next, ev)
	}
	kr, err := c.tx.KeyResult(c.ctx, orig.EntityID)
	if err != nil {
		return err
	}
	if goalChangedSince(orig, later) {
		return invalid("cannot take back: kr " + kr.Handle.Handle + " was changed since; edit it with teuet kr edit " + kr.Handle.Handle)
	}
	if orig.Kind != domain.EventOKREntered && len(orig.Detail.Changes) == 0 {
		ev := c.event(orig.Kind, domain.EntityKeyResult, kr.ID, nil)
		mark(&ev)
		return c.tx.AppendEvent(c.ctx, ev)
	}
	next, kind := kr, orig.Kind
	switch orig.Kind {
	case domain.EventOKREntered, domain.EventOKRReopened:
		kind = domain.EventOKRClosed
		if err := parkUnder(kr.Handle.Handle, kr); err != nil {
			return err
		}
		next.Closed = true
		if before, ok := changeBefore[*time.Time](orig.Detail.Changes, "closed_at"); ok && before != nil {
			next.ClosedAt = before
		} else {
			at := c.at
			next.ClosedAt = &at
		}
	case domain.EventOKRClosed:
		kind = domain.EventOKRReopened
		next.Closed, next.ClosedAt = false, nil
	case domain.EventOKREdited:
		restore(orig.Detail.Changes, "title", &next.Title)
		restore(orig.Detail.Changes, "owner", &next.Owner)
		restore(orig.Detail.Changes, "starts_on", &next.StartsOn)
		restore(orig.Detail.Changes, "due_on", &next.DueOn)
		restore(orig.Detail.Changes, "expected", &next.Expected)
		restore(orig.Detail.Changes, "target_value", &next.TargetValue)
		restore(orig.Detail.Changes, "current_value", &next.CurrentValue)
		restore(orig.Detail.Changes, "recheck", &next.Recheck)
	case domain.EventOKRMoved:
		beforeObj, ok := changeBefore[domain.ID](orig.Detail.Changes, "objective_id")
		if !ok {
			return invalid("cannot restore objective")
		}
		if beforeObj != kr.ObjectiveID {
			target, err := c.openDestinationObjective(beforeObj, true)
			if err != nil {
				return err
			}
			n, err := c.tx.NextOrdinal(c.ctx, domain.EntityKeyResult, beforeObj)
			if err != nil {
				return err
			}
			next.ObjectiveID, next.Handle = beforeObj, domain.NewHandle(target.Handle.Handle, "KR", n)
		}
	}
	ev := c.event(kind, domain.EntityKeyResult, kr.ID, nil)
	mark(&ev)
	ev.Detail.RelatedIDs = append(ev.Detail.RelatedIDs, kr.ObjectiveID, next.ObjectiveID)
	for _, f := range []struct {
		name          string
		before, after any
	}{
		{"title", kr.Title, next.Title}, {"closed", kr.Closed, next.Closed}, {"closed_at", kr.ClosedAt, next.ClosedAt},
		{"objective_id", kr.ObjectiveID, next.ObjectiveID}, {"handle", kr.Handle.Handle, next.Handle.Handle},
		{"owner", kr.Owner, next.Owner}, {"starts_on", kr.StartsOn, next.StartsOn},
		{"due_on", kr.DueOn, next.DueOn}, {"expected", kr.Expected, next.Expected},
		{"target_value", kr.TargetValue, next.TargetValue}, {"current_value", kr.CurrentValue, next.CurrentValue},
		{"recheck", kr.Recheck, next.Recheck},
	} {
		if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, f.name, f.before, f.after); err != nil {
			return err
		}
	}
	if kr.DueOn != next.DueOn || (!kr.Closed && next.Closed) {
		if err := c.resolveDeadline(kr.ID, kr.DueOn); err != nil {
			return err
		}
	}
	if len(ev.Detail.Changes) == 0 {
		return c.tx.AppendEvent(c.ctx, ev)
	}
	return c.tx.SetKeyResult(c.ctx, next, ev)
}

func goalChangedSince(orig domain.AuditRow, later []domain.AuditRow) bool {
	for _, row := range later {
		if row.EntityKind == orig.EntityKind && row.EntityID == orig.EntityID {
			return true
		}
	}
	return false
}

func changeBefore[T any](changes []domain.FieldChange, field string) (T, bool) {
	var zero T
	for _, ch := range changes {
		if ch.Field == field {
			var v T
			if err := json.Unmarshal(ch.Before, &v); err == nil {
				return v, true
			}
		}
	}
	return zero, false
}

func restore[T any](changes []domain.FieldChange, field string, dst *T) {
	if v, ok := changeBefore[T](changes, field); ok {
		*dst = v
	}
}

// restructure applies a goal edit. Only an L3 credential needs a session proof for it: a person
// changes goals beside any supervisor, and a supplied proof is still checked (SPEC §7.8).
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
	if err := c.applyGoalFields(domain.FirstGoalFields(fields), objectiveValues(&next), &ev.Detail); err != nil {
		return err
	}
	if len(ev.Detail.Changes) == 0 {
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return err
		}
		domain.RecordEventID(c.ctx, ev.EventID)
		return nil
	}
	if o.DueOn != next.DueOn || (!o.Closed && next.Closed) {
		if err := c.resolveDeadline(o.ID, o.DueOn); err != nil {
			return err
		}
	}
	if err := c.tx.SetObjective(c.ctx, next, ev); err != nil {
		return err
	}
	domain.RecordEventID(c.ctx, ev.EventID)
	return nil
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
	if (patch.CurrentValue != nil || patch.Recheck != nil) && c.actor.Kind == domain.PrincipalL3 && c.relay == nil {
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
	if err := c.applyGoalFields(patch, keyResultValues(&next), &ev.Detail); err != nil {
		return err
	}
	if kr == next {
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return err
		}
		domain.RecordEventID(c.ctx, ev.EventID)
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
				if err := c.noteUpstream(d, nil, "new_date"); err != nil {
					return err
				}
			}
		}
	}
	domain.RecordEventID(c.ctx, ev.EventID)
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
