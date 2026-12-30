package kernel

import (
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func points(pairs ...any) *[]domain.ExpectedPoint {
	list := []domain.ExpectedPoint{}
	for i := 0; i < len(pairs); i += 2 {
		list = append(list, domain.ExpectedPoint{On: pairs[i].(string), Value: float64(pairs[i+1].(int))})
	}
	return &list
}

func TestGoalPlanDecimalMidpoint(t *testing.T) {
	svc, _, _ := deadlineLedger(t)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, deadlineAlice, "Rates", 1))(t)
	unwrap(svc.CreateKeyResult(ctx, deadlineAlice, o.ID, "Rate", domain.GoalFields{
		CurrentValue: ptr("0.3"),
		Expected:     &[]domain.ExpectedPoint{{On: "2030-03-10", Value: 0.1}, {On: "2030-03-12", Value: 0.5}},
	}))(t)
	view := unwrap(svc.GoalsView(ctx))(t)
	plan := view.Objectives[0].KeyResults[0].KeyResult.Plan
	equal(t, "expected", *plan.Expected.Value, 0.3)
	equal(t, "difference", *plan.Difference, 0.0)
}

func TestGoalPlanSaysOnlyWhatWasGiven(t *testing.T) {
	svc, _, clock := deadlineLedger(t) // 2030-03-11 00:00 UTC, still 03-10 for alice
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, deadlineAlice, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, deadlineAlice, o.ID, "Result"))(t)
	met := unwrap(svc.CreateKeyResult(ctx, deadlineAlice, o.ID, "Met", domain.GoalFields{StartsOn: ptr("2030-03-01"), DueOn: ptr("2030-03-21"), Expected: points("2030-03-01", 1)}))(t)
	check(t, svc.SetKeyResultClosed(ctx, deadlineAlice, met.ID, true, ""))
	goal := func() domain.ObjectiveProgress {
		t.Helper()
		got, _ := findObjective(unwrap(svc.GoalsView(ctx))(t), o.ID)
		board := unwrap(svc.BoardView(ctx, "alice"))(t)
		equal(t, "same plan on the board", board.Lanes[0].KeyResults[0].Progress.KeyResult.Plan.Expected.Unavailable, got.KeyResults[0].KeyResult.Plan.Expected.Unavailable)
		return got
	}
	edit := func(f domain.GoalFields) error { return svc.EditKeyResult(ctx, deadlineAlice, kr.ID, "", f) }

	// The creation time never stands in for a start or an expectation.
	got := goal()
	plan := got.KeyResults[0].KeyResult.Plan
	equal(t, "start", got.KeyResults[0].KeyResult.StartsOn, "")
	equal(t, "no time share", plan.TimeShare, unknown("starts_on_missing"))
	equal(t, "no expectation", plan.Expected, unknown("expected_missing"))
	equal(t, "no value", plan.Reached, unknown("current_value_missing"))
	equal(t, "no difference", plan.Difference, nil)
	equal(t, "key results met", *got.Objective.Plan.Reached.Value, 1.0)
	equal(t, "key results", *got.Objective.Plan.Target.Value, 2.0)
	equal(t, "closed goal has no time share", got.KeyResults[1].KeyResult.Plan.TimeShare, unknown("goal_closed"))
	equal(t, "closed goal has no expected value", got.KeyResults[1].KeyResult.Plan.Expected, unknown("goal_closed"))

	check(t, edit(domain.GoalFields{Owner: &deadlineAlice.ID, StartsOn: ptr("2030-03-01"), DueOn: ptr("2030-03-19"),
		CurrentValue: ptr("4 checks"), TargetValue: ptr("10 checks"), Expected: points("2030-03-08", 2, "2030-03-12", 10)}))
	setAt := clock.at
	k := goal().KeyResults[0].KeyResult
	equal(t, "share of the owner's days", *k.Plan.TimeShare.Value, 0.5)
	equal(t, "expected between two points", *k.Plan.Expected.Value, 6.0)
	equal(t, "signed difference", *k.Plan.Difference, -2.0)
	equal(t, "behind rising course", *k.Plan.Behind, true)
	equal(t, "who set it", k.Expected.By, deadlineAlice)
	equal(t, "when", k.Expected.At.Equal(setAt), true)

	clock.at = clock.at.Add(7 * time.Hour) // midnight for alice
	equal(t, "expected on the next day", *goal().KeyResults[0].KeyResult.Plan.Expected.Value, 8.0)
	check(t, edit(domain.GoalFields{Expected: points("2030-03-08", 2, "2030-03-12", 10)}))
	equal(t, "the same points keep their author and time", goal().KeyResults[0].KeyResult.Expected.At.Equal(setAt), true)
	clock.at = clock.at.AddDate(0, 0, 30)
	k = goal().KeyResults[0].KeyResult
	equal(t, "all time passed", *k.Plan.TimeShare.Value, 1.0)
	equal(t, "the last value stays expected", *k.Plan.Expected.Value, 10.0)
	equal(t, "expired expectation gives no judgement", k.Plan.Behind, nil)
	clock.at = clock.at.AddDate(0, 0, -60)
	k = goal().KeyResults[0].KeyResult
	equal(t, "before the start", *k.Plan.TimeShare.Value, 0.0)
	equal(t, "before the first point", k.Plan.Expected, unknown("expected_not_started"))
	equal(t, "no difference before the first point", k.Plan.Difference, nil)
	equal(t, "no judgement before the first point", k.Plan.Behind, nil)

	// The rules of due_on hold for both, and a refused edit changes nothing.
	for name, f := range map[string]domain.GoalFields{
		"start after due":       {StartsOn: ptr("2030-03-20"), Reason: "later"},
		"due before start":      {DueOn: ptr("2030-02-20"), Reason: "earlier"},
		"start without reason":  {StartsOn: ptr("2030-03-02")},
		"not a date":            {StartsOn: ptr("March"), Reason: "x"},
		"points without reason": {Expected: points("2030-03-08", 3)},
		"clear without reason":  {Expected: points()},
		"mixed direction":       {Expected: points("2030-03-08", 3, "2030-03-09", 2, "2030-03-10", 4), Reason: "x"},
		"same date twice":       {Expected: points("2030-03-08", 3, "2030-03-08", 4), Reason: "x"},
		"point without date":    {Expected: points("", 3), Reason: "x"},
		"thirteen points": {Reason: "x", Expected: points("2030-01-01", 1, "2030-01-02", 1, "2030-01-03", 1, "2030-01-04", 1, "2030-01-05", 1,
			"2030-01-06", 1, "2030-01-07", 1, "2030-01-08", 1, "2030-01-09", 1, "2030-01-10", 1, "2030-01-11", 1, "2030-01-12", 1, "2030-01-13", 1)},
	} {
		if err := edit(f); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
	if err := svc.EditObjective(ctx, deadlineAlice, o.ID, "", domain.GoalFields{Expected: &[]domain.ExpectedPoint{{On: "2030-03-08", Value: 0.5}}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("half a key result: got %v, want ErrInvalid", err)
	}
	if err := svc.EditObjective(ctx, deadlineAlice, o.ID, "", domain.GoalFields{Expected: points("2030-03-08", 2, "2030-03-12", 1)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("falling objective values: got %v, want ErrInvalid", err)
	}
	if _, err := svc.RetitleDossier(ctx, deadlineAlice, "any", "", domain.GoalFields{StartsOn: ptr("2030-03-08")}); !errors.Is(err, ErrInvalid) {
		t.Errorf("start of an item: got %v, want ErrInvalid", err)
	}
	k = goal().KeyResults[0].KeyResult
	equal(t, "start after refusals", k.StartsOn, "2030-03-01")
	equal(t, "points after refusals", len(k.Expected.Points), 2)

	check(t, edit(domain.GoalFields{StartsOn: ptr(""), Expected: points(), Reason: "Not known any more"}))
	k = goal().KeyResults[0].KeyResult
	equal(t, "cleared start", k.StartsOn, "")
	equal(t, "cleared points", k.Expected, nil)
	equal(t, "reason after clearing", k.Plan.Expected, unknown("expected_missing"))
}

func TestGoalPlanFallingCourse(t *testing.T) {
	svc, _, clock := deadlineLedger(t) // 2030-03-11 00:00 UTC -> 2030-03-10 for alice
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, deadlineAlice, "Wait time", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, deadlineAlice, o.ID, "Median wait", domain.GoalFields{
		Owner:        &deadlineAlice.ID,
		CurrentValue: ptr("8 minutes"),
		TargetValue:  ptr("2 minutes"),
		Expected:     points("2030-03-08", 10, "2030-03-12", 2),
	}))(t)
	planOf := func() *domain.GoalPlan {
		t.Helper()
		got, _ := findObjective(unwrap(svc.GoalsView(ctx))(t), o.ID)
		return got.KeyResults[0].KeyResult.Plan
	}
	// On 2030-03-10 expected is 6; current 8 is above the falling course -> behind.
	p := planOf()
	equal(t, "falling expected", *p.Expected.Value, 6.0)
	equal(t, "falling difference", *p.Difference, 2.0)
	equal(t, "above falling course is behind", *p.Behind, true)

	// Lowering current to 5 (below expected 6) -> not behind.
	check(t, svc.EditKeyResult(ctx, deadlineAlice, kr.ID, "", domain.GoalFields{CurrentValue: ptr("5 minutes")}))
	p = planOf()
	equal(t, "below falling course is not behind", *p.Behind, false)

	// Past the last point (2030-03-13) -> no judgement.
	clock.at = clock.at.AddDate(0, 0, 5)
	p = planOf()
	equal(t, "last value stays expected", *p.Expected.Value, 2.0)
	equal(t, "expired falling expectation gives no judgement", p.Behind, nil)
}
