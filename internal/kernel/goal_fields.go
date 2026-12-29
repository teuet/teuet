package kernel

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func validateDueOn(date string) error {
	if date == "" {
		return nil
	}
	parsed, err := time.Parse(time.DateOnly, date)
	if err != nil || parsed.Year() < 1 || parsed.Format(time.DateOnly) != date {
		return invalid("due_on must be a calendar date (YYYY-MM-DD)")
	}
	return nil
}

func changedDueOn(before, after, reason string) error {
	if before != "" && before != after && strings.TrimSpace(reason) == "" {
		return invalid("changing or clearing due_on requires a reason")
	}
	return validateDueOn(after)
}

// applyGoalFields updates only supplied values and records their differences in the edit event.
func (c command) applyGoalFields(fields domain.GoalFields, owner *domain.ID, due, target, current, recheck *string, detail *domain.EventDetail) error {
	if target == nil && (fields.TargetValue != nil || fields.CurrentValue != nil || fields.Recheck != nil) {
		return invalid("only key results take target_value, current_value or recheck")
	}
	if fields.Recheck != nil && *fields.Recheck != "" {
		if n, err := strconv.Atoi(*fields.Recheck); err != nil || n < 0 || n > 100 || strconv.Itoa(n) != *fields.Recheck {
			return invalid("recheck must be a whole percent from 0 to 100")
		}
	}
	if c.actor.Kind != domain.PrincipalHuman && c.relay == nil && (fields.Owner != nil || fields.DueOn != nil || fields.TargetValue != nil) {
		return ErrForbidden
	}
	detail.ReasonCode = strings.TrimSpace(fields.Reason)
	if fields.Owner != nil && *fields.Owner != *owner {
		if *owner != "" && detail.ReasonCode == "" {
			return invalid("changing or clearing owner requires a reason")
		}
		if *fields.Owner != "" {
			if _, err := c.tx.TeamMember(c.ctx, *fields.Owner); errors.Is(err, store.ErrNotFound) {
				return invalid("owner must be a member")
			} else if err != nil {
				return err
			}
		}
		var err error
		detail.Changes, err = fieldChange(detail.Changes, "owner", *owner, *fields.Owner)
		if err != nil {
			return err
		}
		*owner = *fields.Owner
	}
	for _, field := range []struct {
		name   string
		value  *string
		update *string
	}{
		{"due_on", due, fields.DueOn},
		{"target_value", target, fields.TargetValue},
		{"current_value", current, fields.CurrentValue},
		{"recheck", recheck, fields.Recheck},
	} {
		if field.update == nil {
			continue
		}
		next := *field.update
		if field.name == "due_on" {
			if err := changedDueOn(*due, next, detail.ReasonCode); err != nil {
				return err
			}
		} else if utf8.RuneCountInString(next) > 120 || strings.ContainsFunc(next, unicode.IsControl) {
			return invalid(field.name + " must be one line of at most 120 characters")
		}
		if field.name == "current_value" && next == *field.value {
			value, _ := json.Marshal(next) // A measurement can report the same value again.
			detail.Changes = append(detail.Changes, domain.FieldChange{Field: field.name, Before: value, After: value})
		} else {
			var err error
			detail.Changes, err = fieldChange(detail.Changes, field.name, *field.value, next)
			if err != nil {
				return err
			}
		}
		*field.value = next
	}
	return nil
}
