package kernel

import (
	"math"
	"math/big"
	"slices"
	"strconv"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type goalFacts struct {
	starts, due     string
	expected        *domain.Expected
	owner           domain.ID
	closed          bool
	reached, target domain.Reading[float64]
}

func known(value float64) domain.Reading[float64] { return domain.Reading[float64]{Value: &value} }

func unknown(reason string) domain.Reading[float64] {
	return domain.Reading[float64]{Unavailable: reason}
}

// reportedNumber reads the number at the start of a key result's text value.
func reportedNumber(field, text string) domain.Reading[float64] {
	if text == "" {
		return unknown(field + "_missing")
	}
	n := goalNumber(text)
	if math.IsNaN(n) {
		return unknown(field + "_not_numeric")
	}
	return known(n)
}

// plan compares a goal with what was said about it (SPEC §2.6.1). What nobody said stays unavailable:
// a missing start is not the creation time, and without expected values there is no difference.
func (r deadlineReader) plan(g goalFacts) (*domain.GoalPlan, error) {
	plan := &domain.GoalPlan{Reached: g.reached, Target: g.target}
	switch {
	case g.closed:
		plan.TimeShare = unknown("goal_closed")
	case g.starts == "":
		plan.TimeShare = unknown("starts_on_missing")
	case g.due == "":
		plan.TimeShare = unknown("due_on_missing")
	}
	switch {
	case g.expected == nil:
		plan.Expected = unknown("expected_missing")
	case g.closed:
		plan.Expected = unknown("goal_closed")
	}
	if plan.TimeShare.Unavailable != "" && plan.Expected.Unavailable != "" {
		return plan, nil
	}
	now, err := r.today(g.owner)
	if err != nil {
		return nil, err
	}
	today := now.Format(time.DateOnly)
	if plan.TimeShare.Unavailable == "" {
		plan.TimeShare = known(timeShare(g.starts, g.due, today))
	}
	if plan.Expected.Unavailable == "" {
		plan.Expected = expectedOn(g.expected.Points, today)
	}
	if plan.Expected.Value != nil && plan.Reached.Value != nil {
		plan.Difference = new(*plan.Reached.Value - *plan.Expected.Value)
		points := g.expected.Points
		if today <= points[len(points)-1].On {
			falling := points[len(points)-1].Value < points[0].Value
			behind := *plan.Reached.Value < *plan.Expected.Value
			if falling {
				behind = *plan.Reached.Value > *plan.Expected.Value
			}
			plan.Behind = &behind
		}
	}
	return plan, nil
}

func timeShare(starts, due, today string) float64 {
	switch {
	case today < starts:
		return 0
	case today >= due:
		return 1
	}
	return daysBetween(starts, today) / daysBetween(starts, due)
}

// expectedOn follows the straight line between two points. The last value stays expected after its
// date; before the first date nothing was said.
func expectedOn(points []domain.ExpectedPoint, today string) domain.Reading[float64] {
	next := slices.IndexFunc(points, func(p domain.ExpectedPoint) bool { return p.On > today })
	switch next {
	case 0:
		return unknown("expected_not_started")
	case -1:
		return known(points[len(points)-1].Value)
	}
	from, to := points[next-1], points[next]
	if today == from.On || from.Value == to.Value {
		return known(from.Value)
	}
	// Interpolate the recorded decimals before rounding once to the reading's float.
	decimal := func(value float64) *big.Rat {
		n, _ := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
		return n
	}
	start := decimal(from.Value)
	delta := new(big.Rat).Sub(decimal(to.Value), start)
	share := big.NewRat(int64(daysBetween(from.On, today)), int64(daysBetween(from.On, to.On)))
	value, _ := start.Add(start, delta.Mul(delta, share)).Float64()
	return known(value)
}

// daysBetween takes dates that were validated when they were set.
func daysBetween(from, to string) float64 {
	a, _ := time.Parse(time.DateOnly, from)
	b, _ := time.Parse(time.DateOnly, to)
	return b.Sub(a).Hours() / 24
}
