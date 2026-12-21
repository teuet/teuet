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
func (s *service) RetitleDossier(ctx context.Context, actor domain.Principal, id domain.ID, title string) (domain.Dossier, error) {
	if !canPlan(actor) {
		return domain.Dossier{}, ErrForbidden
	}
	title, err := validTitle(title)
	if err != nil {
		return domain.Dossier{}, err
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.Dossier, error) {
		d, err := c.tx.Dossier(ctx, id)
		if err != nil {
			return domain.Dossier{}, err
		}
		next := d
		next.Intent.Title = title
		return c.save(d, next, domain.EventDossierRetitled, domain.EventDetail{})
	})
}
