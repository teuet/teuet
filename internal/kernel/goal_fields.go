package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func validateDate(field, date string) error {
	if date == "" {
		return nil
	}
	parsed, err := time.Parse(time.DateOnly, date)
	if err != nil || parsed.Year() < 1 || parsed.Format(time.DateOnly) != date {
		return invalid(field + " must be a calendar date (YYYY-MM-DD)")
	}
	return nil
}

func changedDate(field, before, after, reason string) error {
	if before != "" && before != after && strings.TrimSpace(reason) == "" {
		return invalid("changing or clearing " + field + " requires a reason")
	}
	return validateDate(field, after)
}

const (
	maxExpectedPoints = 12
	maxExpectedValue  = 1e15
)

func validateExpected(points []domain.ExpectedPoint, wholeCounts bool) error {
	if len(points) > maxExpectedPoints {
		return invalid(fmt.Sprintf("expected takes at most %d points", maxExpectedPoints))
	}
	var rising, falling bool
	for i, p := range points {
		if p.On == "" {
			return invalid("every expected point needs a date")
		}
		if err := validateDate("expected date", p.On); err != nil {
			return err
		}
		if math.IsNaN(p.Value) || math.Abs(p.Value) > maxExpectedValue {
			return invalid("expected values must be numbers of at most 1e15")
		}
		if wholeCounts && (p.Value < 0 || p.Value != math.Trunc(p.Value)) {
			return invalid("the expected values of an objective count key results met: whole numbers from 0")
		}
		if i == 0 {
			continue
		}
		if p.On <= points[i-1].On {
			return invalid("expected dates must rise")
		}
		if wholeCounts && p.Value < points[i-1].Value {
			return invalid("the expected values of an objective must rise")
		}
		if p.Value > points[i-1].Value {
			rising = true
		} else if p.Value < points[i-1].Value {
			falling = true
		}
		if rising && falling {
			return invalid("expected values must all rise or all fall")
		}
	}
	return nil
}

// goalValues points at the planning fields of one goal; an objective has no target, current or recheck.
type goalValues struct {
	owner                                 *domain.ID
	starts, due, target, current, recheck *string
	expected                              **domain.Expected
}

func objectiveValues(o *domain.Objective) goalValues {
	return goalValues{owner: &o.Owner, starts: &o.StartsOn, due: &o.DueOn, expected: &o.Expected}
}

func keyResultValues(kr *domain.KeyResult) goalValues {
	return goalValues{owner: &kr.Owner, starts: &kr.StartsOn, due: &kr.DueOn, expected: &kr.Expected,
		target: &kr.TargetValue, current: &kr.CurrentValue, recheck: &kr.Recheck}
}

// applyGoalFields updates only supplied values and records their differences in the edit event.
func (c command) applyGoalFields(fields domain.GoalFields, goal goalValues, detail *domain.EventDetail) error {
	owner, objective := goal.owner, goal.target == nil
	if objective && (fields.TargetValue != nil || fields.CurrentValue != nil || fields.Recheck != nil) {
		return invalid("only key results take target_value, current_value or recheck")
	}
	if fields.Recheck != nil && *fields.Recheck != "" {
		if n, err := strconv.Atoi(*fields.Recheck); err != nil || n < 0 || n > 100 || strconv.Itoa(n) != *fields.Recheck {
			return invalid("recheck must be a whole percent from 0 to 100")
		}
	}
	if c.actor.Kind != domain.PrincipalHuman && c.relay == nil && (fields.Owner != nil || fields.StartsOn != nil ||
		fields.DueOn != nil || fields.Expected != nil || fields.TargetValue != nil) {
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
		{"starts_on", goal.starts, fields.StartsOn},
		{"due_on", goal.due, fields.DueOn},
		{"target_value", goal.target, fields.TargetValue},
		{"current_value", goal.current, fields.CurrentValue},
		{"recheck", goal.recheck, fields.Recheck},
	} {
		if field.update == nil {
			continue
		}
		next := *field.update
		if field.name == "starts_on" || field.name == "due_on" {
			if err := changedDate(field.name, *field.value, next, detail.ReasonCode); err != nil {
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
	if *goal.starts != "" && *goal.due != "" && *goal.starts > *goal.due {
		return invalid("starts_on must not be after due_on")
	}
	if fields.Expected == nil {
		return nil
	}
	return c.applyExpected(*fields.Expected, goal.expected, objective, detail)
}

// applyExpected replaces the expected values and keeps who set them; the same points change nothing.
func (c command) applyExpected(points []domain.ExpectedPoint, expected **domain.Expected, objective bool, detail *domain.EventDetail) error {
	if err := validateExpected(points, objective); err != nil {
		return err
	}
	before := *expected
	if before == nil && len(points) == 0 || before != nil && slices.Equal(before.Points, points) {
		return nil
	}
	if before != nil && detail.ReasonCode == "" {
		return invalid("changing or clearing expected requires a reason")
	}
	*expected = nil
	if len(points) > 0 {
		*expected = &domain.Expected{Points: points, Setting: domain.Setting{By: c.actor, At: c.at, Reason: detail.ReasonCode}}
	}
	var err error
	detail.Changes, err = fieldChange(detail.Changes, "expected", before, *expected)
	return err
}
