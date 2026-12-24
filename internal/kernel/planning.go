package kernel

import (
	"context"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

func (s *service) CreateObjective(ctx context.Context, actor domain.Principal, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error) {
	if strings.TrimSpace(title) == "" || priority < 0 {
		return domain.Objective{}, invalid("objective requires a title and nonnegative priority")
	}
	patch := domain.FirstGoalFields(fields)
	return goalMutation(ctx, s, actor, patch.MessageRelay, false, func(c command) (domain.Objective, error) {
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
	_, err := goalMutation(ctx, s, actor, domain.FirstRelay(relay), false, func(c command) (struct{}, error) {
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

func (s *service) CreateKeyResult(ctx context.Context, actor domain.Principal, objectiveID domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error) {
	if strings.TrimSpace(title) == "" {
		return domain.KeyResult{}, invalid("key result requires a title")
	}
	if objectiveID == unfiledObjective {
		return domain.KeyResult{}, invalid("Unfiled is maintained by the project space")
	}
	patch := domain.FirstGoalFields(fields)
	return goalMutation(ctx, s, actor, patch.MessageRelay, false, func(c command) (domain.KeyResult, error) {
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
