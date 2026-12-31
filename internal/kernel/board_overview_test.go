package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestBuildBoardOverviewCountsStagesAndUnfiledBlockers(t *testing.T) {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	objs := []domain.Objective{
		{ID: "o1", Title: "First", Priority: 1, Handle: domain.Handle{Ordinal: 1, Handle: "O1"}},
		{ID: "o2", Title: "Second", Priority: 2, Handle: domain.Handle{Ordinal: 2, Handle: "O2"}},
	}
	krs := []domain.KeyResult{
		{ID: "kr1", ObjectiveID: "o1", Title: "KR1", Closed: true, Handle: domain.Handle{Ordinal: 1, Handle: "O1.KR1"}},
		{ID: "kr2", ObjectiveID: "o1", Title: "KR2", Handle: domain.Handle{Ordinal: 2, Handle: "O1.KR2"}},
		{ID: "kr3", ObjectiveID: "o2", Title: "KR3", Handle: domain.Handle{Ordinal: 1, Handle: "O2.KR1"}},
	}
	// One filed item blocked by the first blocker, and two unfiled items blocked by the second.
	// Unfiled items must participate in top-blocker ranking so the second blocker (2) wins over the first (1).
	ds := []domain.Dossier{
		{ID: "d-b1", KRID: "kr2", Handle: domain.Handle{Ordinal: 1, Handle: "O1.KR2.W1"}, State: domain.DossierOpen},
		{ID: "d-b2", KRID: "kr3", Handle: domain.Handle{Ordinal: 1, Handle: "O2.KR1.W1"}, State: domain.DossierOpen},
		{ID: "d-f1", KRID: "kr2", Handle: domain.Handle{Ordinal: 2, Handle: "O1.KR2.W2"}, State: domain.DossierOpen, WaitingOn: domain.WaitDeps, DependsOn: []domain.ID{"d-b1"}},
		{ID: "d-done", KRID: "kr1", Handle: domain.Handle{Ordinal: 1, Handle: "O1.KR1.W1"}, State: domain.DossierConfirmed},
		{ID: "d-park", KRID: "kr2", Handle: domain.Handle{Ordinal: 3, Handle: "O1.KR2.W3"}, State: domain.DossierParked},
		{ID: "d-u1", KRID: domain.UnfiledKR, Handle: domain.Handle{Ordinal: 1, Handle: "W1"}, State: domain.DossierOpen, WaitingOn: domain.WaitDeps, DependsOn: []domain.ID{"d-b2"}},
		{ID: "d-u2", KRID: domain.UnfiledKR, Handle: domain.Handle{Ordinal: 2, Handle: "W2"}, State: domain.DossierOpen, WaitingOn: domain.WaitDeps, DependsOn: []domain.ID{"d-b2"}},
	}
	board := buildBoardView(goalsOf(objs, krs, ds, nil, at), nil, nil)
	equal(t, "unfiled included", board.Counts, domain.BoardCounts{Blocked: 3, Queued: 3, Landed: 1})
	equal(t, "holding items", len(board.Holds), 2)
	hold := board.Holds[1]
	equal(t, "source", hold.From, domain.BoardItem{DossierID: "d-b2", KRID: "kr3"})
	equal(t, "direct dependents", hold.Count, 2)
	equal(t, "destination", hold.To[0], domain.BoardItem{DossierID: "d-u1", KRID: domain.UnfiledKR})
	equal(t, "unknown age", hold.StandingSeconds, unknown("changed_at_missing"))
	equal(t, "unknown plan", board.Plan.Expected, unknown("no_expected_objectives"))
	equal(t, "no deficit", board.Plan.Difference, nil)
	if board.Overview == nil {
		t.Fatal("expected non-nil Overview")
	}
	ov := board.Overview
	if ov.All.Reached != 1 || ov.All.Target != 3 {
		t.Errorf("All reached/target = %v/%v, want 1/3", ov.All.Reached, ov.All.Target)
	}
	if len(ov.Objectives) != 2 {
		t.Fatalf("len(Objectives) = %d, want 2", len(ov.Objectives))
	}
	if got := ov.All.Stages[domain.StageWork]; got != 3 {
		t.Errorf("All.Stages[work] = %d, want 3 (excluding confirmed and parked)", got)
	}
	if ov.All.Peak == nil || ov.All.Peak.Stage != domain.StageWork || ov.All.Peak.Count != 3 {
		t.Errorf("All.Peak = %+v, want work(3)", ov.All.Peak)
	}
	if ov.TopBlocker == nil || ov.TopBlocker.Handle != "O2.KR1.W1" || ov.TopBlocker.Count != 2 {
		t.Errorf("TopBlocker = %+v, want O2.KR1.W1(2) from unfiled items", ov.TopBlocker)
	}

	// Board with only unfiled work still produces Overview with TopBlocker.
	onlyUnfiled := []domain.Dossier{
		{ID: "d-ub", KRID: domain.UnfiledKR, Handle: domain.Handle{Ordinal: 1, Handle: "W1"}, State: domain.DossierOpen},
		{ID: "d-uw", KRID: domain.UnfiledKR, Handle: domain.Handle{Ordinal: 2, Handle: "W2"}, State: domain.DossierOpen, WaitingOn: domain.WaitDeps, DependsOn: []domain.ID{"d-ub"}},
	}
	unfiledBoard := buildBoardView(goalsOf(nil, nil, onlyUnfiled, nil, at), nil, nil)
	if unfiledBoard.Overview == nil || unfiledBoard.Overview.TopBlocker == nil || unfiledBoard.Overview.TopBlocker.Handle != "W1" || unfiledBoard.Overview.TopBlocker.Count != 1 {
		t.Fatalf("unfiled-only Overview = %+v, want TopBlocker W1(1)", unfiledBoard.Overview)
	}
	if len(unfiledBoard.Overview.Objectives) != 0 {
		t.Errorf("unfiled-only Objectives = %d, want 0", len(unfiledBoard.Overview.Objectives))
	}

	// attachOverviewRisk populates AtRisk from board.People.
	unfiledBoard.People = []domain.PersonStatus{{Member: "alice", AtRisk: true}, {Member: "bob", AtRisk: false}}
	attachOverviewRisk(&unfiledBoard)
	if len(unfiledBoard.Overview.AtRisk) != 1 || unfiledBoard.Overview.AtRisk[0] != "alice" {
		t.Errorf("AtRisk = %v, want [alice]", unfiledBoard.Overview.AtRisk)
	}
}

func TestBoardPlanUsesOnlyExpectedObjectives(t *testing.T) {
	svc, _, _ := deadlineLedger(t)
	ctx := t.Context()
	add := func(title string, expected *[]domain.ExpectedPoint, due string) domain.Objective {
		obj := unwrap(svc.CreateObjective(ctx, deadlineAlice, title, 1, domain.GoalFields{
			StartsOn: ptr("2030-03-01"), DueOn: &due, Expected: expected,
		}))(t)
		unwrap(svc.CreateKeyResult(ctx, deadlineAlice, obj.ID, "Result", domain.GoalFields{
			Expected: points("2030-03-11", 10), TargetValue: ptr("20 checks"),
		}))(t)
		return obj
	}
	add("Dates only", nil, "2030-03-21")
	neutral := unwrap(svc.BoardView(ctx, deadlineAlice.ID))(t)
	equal(t, "neutral time", *neutral.Plan.TimeShare.Value, 0.5)
	equal(t, "no comparison", neutral.DifferenceUnavailable, "no_expected_objectives")
	add("Future", points("2030-03-12", 1), "2030-03-21")
	add("Current", points("2030-03-11", 1), "2030-03-21")
	current := unwrap(svc.BoardView(ctx, deadlineAlice.ID))(t)
	if current.Plan.Behind == nil || !*current.Plan.Behind {
		t.Fatal("the one current expectation is ahead of the work done")
	}
	add("Expired", points("2030-03-01", 1), "2030-03-21")
	behind := add("Behind", points("2030-03-11", 2), "2030-04-10")
	board := unwrap(svc.BoardView(ctx, deadlineAlice.ID))(t)
	equal(t, "covered objectives", board.ExpectedObjectives, 3)
	equal(t, "reached", *board.Plan.Reached.Value, 0)
	equal(t, "target", *board.Plan.Target.Value, 3)
	equal(t, "time", *board.Plan.TimeShare.Value, (1.0+1.0/4)/3)
	equal(t, "expected", *board.Plan.Expected.Value, 4)
	equal(t, "difference", *board.Plan.Difference, -4)
	if board.Plan.Behind != nil {
		t.Fatal("an expired comparison cannot give the whole plan a current judgement")
	}
	equal(t, "furthest behind", board.FurthestBehind, behind.ID)
	equal(t, "date without expectation", board.Lanes[0].DifferenceUnavailable, "expected_missing")
	equal(t, "before first date", board.Lanes[1].DifferenceUnavailable, "expected_not_started")
	equal(t, "KR without value", board.Lanes[0].KeyResults[0].DifferenceUnavailable, "current_value_missing")
}

func TestBoardViewReportsClosedObjectivesCount(t *testing.T) {
	at := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	closedEmpty := domain.Objective{ID: "o-closed-1", Handle: domain.Handle{Ordinal: 1, Handle: "O1"}, Title: "Empty closed", Closed: true, CreatedAt: at}
	closedWithWork := domain.Objective{ID: "o-closed-2", Handle: domain.Handle{Ordinal: 2, Handle: "O2"}, Title: "Done closed", Closed: true, CreatedAt: at.Add(time.Minute)}
	kr := domain.KeyResult{ID: "kr-2", ObjectiveID: closedWithWork.ID, Handle: domain.Handle{Ordinal: 1, Handle: "O2.KR1"}, Title: "Shipped", Closed: true}
	dos := domain.Dossier{ID: "d-2", KRID: kr.ID, Handle: domain.Handle{Ordinal: 1, Handle: "O2.KR1.W1"}, State: domain.DossierConfirmed}

	// Only empty closed objectives: pruned from Lanes, but ClosedObjectives still reports 1.
	onlyEmpty := buildBoardView(goalsOf([]domain.Objective{closedEmpty}, nil, nil, nil, at), nil, nil)
	equal(t, "empty closed lanes", len(onlyEmpty.Lanes), 0)
	equal(t, "empty closed count", onlyEmpty.ClosedObjectives, 1)
	equal(t, "contract version", onlyEmpty.ContractVersion, domain.ReadContractVersion)

	// Mix of empty closed and closed with dossiers: ClosedObjectives counts both.
	both := buildBoardView(goalsOf([]domain.Objective{closedEmpty, closedWithWork}, []domain.KeyResult{kr}, []domain.Dossier{dos}, nil, at), nil, nil)
	equal(t, "visible closed lanes", len(both.Lanes), 1)
	equal(t, "total closed count", both.ClosedObjectives, 2)
}
