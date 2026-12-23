package kernel

import (
	"context"
	"strings"

	"github.com/teuet/teuet/internal/store"

	"github.com/teuet/teuet/internal/domain"
)

func (s *service) CreateObjective(ctx context.Context, actor domain.Principal, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Objective{}, ErrForbidden
	}
	if strings.TrimSpace(title) == "" || priority < 0 {
		return domain.Objective{}, invalid("objective requires a title and nonnegative priority")
	}
	return write(ctx, s, actor, func(c command) (domain.Objective, error) {
		n, err := c.tx.NextOrdinal(ctx, domain.EntityObjective, "")
		if err != nil {
			return domain.Objective{}, err
		}
		o := domain.Objective{ID: s.ids.NewID(), Title: title, Priority: priority, CreatedBy: actor, CreatedAt: c.at,
			Handle: domain.NewHandle("", "O", n)}
		ev := c.event(domain.EventOKREntered, domain.EntityObjective, o.ID, nil)
		if err := c.applyGoalFields(domain.FirstGoalFields(fields), &o.Owner, &o.DueOn, nil, nil, &ev.Detail); err != nil {
			return domain.Objective{}, err
		}
		return o, c.tx.InsertObjective(ctx, o, ev)
	})
}

func (s *service) SetObjectivePriority(ctx context.Context, actor domain.Principal, id domain.ID, priority int) error {
	if actor.Kind != domain.PrincipalHuman {
		return ErrForbidden
	}
	if priority < 0 {
		return invalid("priority must be nonnegative")
	}
	return s.restructure(ctx, actor, func(c command) error {
		o, err := c.tx.Objective(ctx, id)
		if err != nil || o.Priority == priority {
			return err
		}
		ev := c.event(domain.EventOKRPrioritySet, domain.EntityObjective, id, nil)
		ev.Detail.Changes, err = fieldChange(nil, "priority", o.Priority, priority)
		if err != nil {
			return err
		}
		return c.tx.SetObjectivePriority(ctx, id, priority, ev)
	})
}

// SetObjectiveEmergency marks or clears the human-only P0 marker on an Objective (SPEC §1.2).
// Emergency work is dispatched ahead of every ranked Objective.
func (s *service) SetObjectiveEmergency(ctx context.Context, actor domain.Principal, id domain.ID, emergency bool) error {
	if actor.Kind != domain.PrincipalHuman {
		return ErrForbidden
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
	if actor.Kind != domain.PrincipalHuman {
		return domain.KeyResult{}, ErrForbidden
	}
	if strings.TrimSpace(title) == "" {
		return domain.KeyResult{}, invalid("key result requires a title")
	}
	if objectiveID == unfiledObjective {
		return domain.KeyResult{}, invalid("Unfiled is maintained by the project space")
	}
	return write(ctx, s, actor, func(c command) (domain.KeyResult, error) {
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
		if err := c.applyGoalFields(domain.FirstGoalFields(fields), &kr.Owner, &kr.DueOn, &kr.TargetValue, &kr.CurrentValue, &ev.Detail); err != nil {
			return domain.KeyResult{}, err
		}
		return kr, c.tx.InsertKeyResult(ctx, kr, ev)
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
		}
		current, taken, err := c.aliases(kind, id, alias)
		if err != nil || current == alias {
			return err
		}
		if taken {
			return invalid("alias " + alias + " is already used")
		}
		ev := c.event(domain.EventAliasSet, kind, id, nil)
		ev.Detail.Changes, err = fieldChange(nil, "alias", current, alias)
		if err != nil {
			return err
		}
		return c.tx.SetAlias(ctx, kind, id, alias, ev)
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
