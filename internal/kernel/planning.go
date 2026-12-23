package kernel

import (
	"context"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/store"

	"github.com/teuet/teuet/internal/domain"
)

func (s *service) CreateObjective(ctx context.Context, actor domain.Principal, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error) {
	if strings.TrimSpace(title) == "" || priority < 0 {
		return domain.Objective{}, invalid("objective requires a title and nonnegative priority")
	}
	patch := domain.FirstGoalFields(fields)
	return goalMutation(ctx, s, actor, patch.MessageRelay, false, "", "", nil, func(c command) (domain.Objective, error) {
		n, err := c.tx.NextOrdinal(ctx, domain.EntityObjective, "")
		if err != nil {
			return domain.Objective{}, err
		}
		o := domain.Objective{ID: s.ids.NewID(), Title: title, Priority: priority, CreatedBy: actor, CreatedAt: c.at,
			Handle: domain.NewHandle("", "O", n)}
		ev := c.event(domain.EventOKREntered, domain.EntityObjective, o.ID, nil)
		if err := c.applyGoalFields(patch, &o.Owner, &o.DueOn, nil, nil, nil, &ev.Detail); err != nil {
			return domain.Objective{}, err
		}
		if err := c.tx.InsertObjective(ctx, o, ev); err != nil {
			return domain.Objective{}, err
		}
		domain.RecordEventID(c.ctx, ev.EventID)
		return o, nil
	})
}

func (s *service) SetObjectivePriority(ctx context.Context, actor domain.Principal, id domain.ID, priority int, relay ...domain.MessageRelay) error {
	if priority < 0 {
		return invalid("priority must be nonnegative")
	}
	_, err := goalMutation(ctx, s, actor, domain.FirstRelay(relay), false, domain.EntityObjective, id, nil, func(c command) (struct{}, error) {
		o, err := c.tx.Objective(ctx, id)
		if err != nil {
			return struct{}{}, err
		}
		ev := c.event(domain.EventOKRPrioritySet, domain.EntityObjective, id, nil)
		if o.Priority == priority {
			if err := c.tx.AppendEvent(ctx, ev); err != nil {
				return struct{}{}, err
			}
			domain.RecordEventID(c.ctx, ev.EventID)
			return struct{}{}, nil
		}
		ev.Detail.Changes, err = fieldChange(nil, "priority", o.Priority, priority)
		if err != nil {
			return struct{}{}, err
		}
		if err := c.tx.SetObjectivePriority(ctx, id, priority, ev); err != nil {
			return struct{}{}, err
		}
		domain.RecordEventID(c.ctx, ev.EventID)
		return struct{}{}, nil
	})
	return err
}

// SetObjectiveEmergency marks or clears the human-only P0 marker on an Objective (SPEC §1.2).
// Emergency work is dispatched ahead of every ranked Objective.
func (s *service) SetObjectiveEmergency(ctx context.Context, actor domain.Principal, id domain.ID, emergency bool) error {
	if actor.Kind != domain.PrincipalHuman {
		return fmt.Errorf("%w: emergency objective stays with the person", ErrForbidden)
	}
	return s.restructure(ctx, actor, func(c command) error {
		o, err := c.tx.Objective(ctx, id)
		if err != nil || o.Emergency == emergency {
			return err
		}
		ev := c.event(domain.EventOKREmergencySet, domain.EntityObjective, id, nil)
		ev.Detail.Changes, err = fieldChange(nil, "emergency", o.Emergency, emergency)
		if err != nil {
			return err
		}
		return c.tx.SetObjectiveEmergency(ctx, id, emergency, ev)
	})
}

func (s *service) CreateKeyResult(ctx context.Context, actor domain.Principal, objectiveID domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error) {
	if strings.TrimSpace(title) == "" {
		return domain.KeyResult{}, invalid("key result requires a title")
	}
	if objectiveID == unfiledObjective {
		return domain.KeyResult{}, invalid("Unfiled is maintained by the project space")
	}
	patch := domain.FirstGoalFields(fields)
	return goalMutation(ctx, s, actor, patch.MessageRelay, false, domain.EntityObjective, objectiveID, nil, func(c command) (domain.KeyResult, error) {
		parent, err := c.tx.Objective(ctx, objectiveID)
		if err != nil {
			return domain.KeyResult{}, err
		}
		n, err := c.tx.NextOrdinal(ctx, domain.EntityKeyResult, objectiveID)
		if err != nil {
			return domain.KeyResult{}, err
		}
		kr := domain.KeyResult{ID: s.ids.NewID(), ObjectiveID: objectiveID, Title: title, CreatedBy: actor, CreatedAt: c.at,
			Handle: domain.NewHandle(parent.Handle.Handle, "KR", n)}
		ev := c.event(domain.EventOKREntered, domain.EntityKeyResult, kr.ID, nil)
		ev.Detail.RelatedIDs = []domain.ID{objectiveID}
		if err := c.applyGoalFields(patch, &kr.Owner, &kr.DueOn, &kr.TargetValue, &kr.CurrentValue, &kr.Recheck, &ev.Detail); err != nil {
			return domain.KeyResult{}, err
		}
		if err := c.tx.InsertKeyResult(ctx, kr, ev); err != nil {
			return domain.KeyResult{}, err
		}
		domain.RecordEventID(c.ctx, ev.EventID)
		return kr, nil
	})
}

// SetAlias sets or clears the optional alias of an Objective, Key Result, or Dossier. An alias is
// unique within its kind; the handle and raw ID are unaffected.
func (s *service) SetAlias(ctx context.Context, actor domain.Principal, kind domain.EntityKind, id domain.ID, alias string) error {
	if alias != "" && !domain.ValidAlias(alias) {
		return invalid("alias must be 2-32 lowercase letters, digits, or hyphens, starting with a letter, and not start with id-")
	}
	return s.restructure(ctx, actor, func(c command) error {
		if kind == domain.EntityDossier {
			d, err := c.tx.Dossier(c.ctx, id)
			if err != nil {
				return err
			}
			if err := c.requireMayChangeItem(d.Owner); err != nil {
				return err
			}
		} else if (kind == domain.EntityObjective || kind == domain.EntityKeyResult) && actor.Kind != domain.PrincipalHuman {
			return fmt.Errorf("%w: goal alias stays with the person", ErrForbidden)
		}
		current, taken, err := c.aliases(kind, id, alias)
		if err != nil {
			return err
		}
		if current == alias {
			if kind == domain.EntityObjective || kind == domain.EntityKeyResult {
				ev := c.event(domain.EventAliasSet, kind, id, nil)
				domain.RecordEventID(c.ctx, ev.EventID)
				return c.tx.AppendEvent(ctx, ev)
			}
			return nil
		}
		if taken {
			return invalid("alias " + alias + " is already used")
		}
		ev := c.event(domain.EventAliasSet, kind, id, nil)
		ev.Detail.Changes, err = fieldChange(nil, "alias", current, alias)
		if err != nil {
			return err
		}
		if err := c.tx.SetAlias(ctx, kind, id, alias, ev); err != nil {
			return err
		}
		domain.RecordEventID(c.ctx, ev.EventID)
		return nil
	})
}

// aliases returns the current alias of id and whether alias already names another record of kind.
func (c command) aliases(kind domain.EntityKind, id domain.ID, alias string) (current string, taken bool, err error) {
	type named struct {
		id    domain.ID
		alias string
	}
	var all []named
	switch kind {
	case domain.EntityObjective:
		var rows []domain.Objective
		rows, err = c.tx.Objectives(c.ctx)
		for _, r := range rows {
			all = append(all, named{r.ID, r.Alias})
		}
	case domain.EntityKeyResult:
		var rows []domain.KeyResult
		rows, err = c.tx.KeyResults(c.ctx)
		for _, r := range rows {
			all = append(all, named{r.ID, r.Alias})
		}
	case domain.EntityDossier:
		var rows []domain.Dossier
		rows, err = c.tx.Dossiers(c.ctx)
		for _, r := range rows {
			all = append(all, named{r.ID, r.Alias})
		}
	default:
		return "", false, invalid("only objectives, key results, and dossiers take an alias")
	}
	if err != nil {
		return "", false, err
	}
	found := false
	for _, r := range all {
		switch {
		case r.id == id:
			current, found = r.alias, true
		case alias != "" && r.alias == alias:
			taken = true
		}
	}
	if !found {
		return "", false, store.ErrNotFound
	}
	return current, taken, nil
}
