package kernel

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
)

// validTitle trims an explicit title and bounds it; empty is allowed and means "derive from the goal".
func validTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	if utf8.RuneCountInString(title) > domain.MaxTitleRunes || strings.ContainsAny(title, "\r\n") {
		return "", invalid("title must be one line of at most 80 characters")
	}
	return title, nil
}

// RetitleDossier sets a dossier's explicit title. Title is presentation, not acceptance: the intent revision and
// hash are untouched, and the change is audited in the same transaction.
func (s *service) RetitleDossier(ctx context.Context, actor domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) (domain.Dossier, error) {
	if !canPlan(actor) {
		return domain.Dossier{}, ErrForbidden
	}
	patch := domain.FirstGoalFields(fields)
	if patch.Owner != nil || patch.StartsOn != nil || patch.Expected != nil || patch.TargetValue != nil || patch.CurrentValue != nil || patch.Recheck != nil {
		return domain.Dossier{}, invalid("only due_on can be edited here")
	}
	title, err := validTitle(title)
	if err != nil {
		return domain.Dossier{}, err
	}
	planning := patch.DueOn == nil || actor.Kind != domain.PrincipalHuman
	return mutate(ctx, s, actor, planning, func(c command) (domain.Dossier, error) {
		d, err := c.tx.Dossier(ctx, id)
		if err != nil {
			return domain.Dossier{}, err
		}
		if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
			return domain.Dossier{}, err
		}
		next := d
		if title != "" || patch.DueOn == nil {
			next.Intent.Title = title
		}
		if patch.DueOn != nil {
			next.DueOn = *patch.DueOn
			if err := changedDate("due_on", d.DueOn, next.DueOn, patch.Reason); err != nil {
				return domain.Dossier{}, err
			}
		}
		return c.save(d, next, domain.EventDossierRetitled, domain.EventDetail{ReasonCode: strings.TrimSpace(patch.Reason)})
	})
}
