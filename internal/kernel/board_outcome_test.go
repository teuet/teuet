package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var outcomeAsOf = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// outcomeDossier builds a confirmed-by-default dossier under krID; callers override state as needed.
func outcomeDossier(id, kr, handle string, st domain.DossierState) domain.Dossier {
	d := domain.Dossier{ID: domain.ID(id), KRID: domain.ID(kr), State: st}
	d.Handle.Handle = handle
	return d
}

// TestBoardKRStateAndLaneOutcome: SPEC §5.2 item 1–2. Five KRs — closed, paused, no items, fully
// landed but open, and partly landed — yield the five KRState values and a lane Outcome tally.
func TestBoardKRStateAndLaneOutcome(t *testing.T) {
	obj := domain.Objective{ID: "o1", Priority: 1}
	obj.Ordinal, obj.Handle.Handle = 1, "O1"

	krAchieved := domain.KeyResult{ID: "kr-achieved", ObjectiveID: "o1", Closed: true}
	krAchieved.Ordinal = 1
	krPaused := domain.KeyResult{ID: "kr-paused", ObjectiveID: "o1", Paused: true}
	krPaused.Ordinal = 2
	krNoWork := domain.KeyResult{ID: "kr-nowork", ObjectiveID: "o1"}
	krNoWork.Ordinal = 3
	krLandedOpen := domain.KeyResult{ID: "kr-landed", ObjectiveID: "o1"}
	krLandedOpen.Ordinal = 4
	krInProgress := domain.KeyResult{ID: "kr-inprogress", ObjectiveID: "o1"}
	krInProgress.Ordinal = 5
	krs := []domain.KeyResult{krAchieved, krPaused, krNoWork, krLandedOpen, krInProgress}

	ds := []domain.Dossier{
		outcomeDossier("d-landed-1", "kr-landed", "O1.KR4.W1", domain.DossierConfirmed),
		outcomeDossier("d-landed-2", "kr-landed", "O1.KR4.W2", domain.DossierConfirmed),
		outcomeDossier("d-landed-3", "kr-landed", "O1.KR4.W3", domain.DossierConfirmed),
		outcomeDossier("d-inprog-1", "kr-inprogress", "O1.KR5.W1", domain.DossierConfirmed),
		outcomeDossier("d-inprog-2", "kr-inprogress", "O1.KR5.W2", domain.DossierOpen),
	}

	board := buildBoardView(buildGoalsView([]domain.Objective{obj}, krs, ds, nil, outcomeAsOf), nil, nil)
	if len(board.Lanes) != 1 {
		t.Fatalf("lanes = %d, want 1", len(board.Lanes))
	}
	lane := board.Lanes[0]

	wantStates := map[domain.ID]domain.KRState{
		"kr-achieved":   domain.KRAchieved,
		"kr-paused":     domain.KRPaused,
		"kr-nowork":     domain.KRNoWork,
		"kr-landed":     domain.KRLandedOpen,
		"kr-inprogress": domain.KRInProgress,
	}
	if len(lane.KeyResults) != 5 {
		t.Fatalf("key results = %d, want 5", len(lane.KeyResults))
	}
	for _, kr := range lane.KeyResults {
		want := wantStates[kr.Progress.KeyResult.ID]
		if kr.State != want {
			t.Errorf("kr %s state = %s, want %s", kr.Progress.KeyResult.ID, kr.State, want)
		}
	}

	want := domain.TreeOutcome{KRs: 5, Achieved: 1, Paused: 1, NoWork: 1, LandedOpen: 1, InProgress: 1}
	if lane.Outcome != want {
		t.Fatalf("outcome = %+v, want %+v", lane.Outcome, want)
	}
}

// TestObjectiveIdleWhenWorkLandedButKRsOpen: SPEC §2.6, §5.2 item 3. An Objective with landed work
// but an open KR reads idle, not next; lanes sort in_progress, idle, next, done.
func TestObjectiveIdleWhenWorkLandedButKRsOpen(t *testing.T) {
	obj := domain.Objective{ID: "o1", Priority: 1}
	obj.Ordinal, obj.Handle.Handle = 1, "O1"
	krClosed := domain.KeyResult{ID: "kr1", ObjectiveID: "o1", Closed: true}
	krClosed.Ordinal = 1
	krOpenA := domain.KeyResult{ID: "kr2", ObjectiveID: "o1"}
	krOpenA.Ordinal = 2
	krOpenB := domain.KeyResult{ID: "kr3", ObjectiveID: "o1"}
	krOpenB.Ordinal = 3
	krs := []domain.KeyResult{krClosed, krOpenA, krOpenB}

	var confirmed []domain.Dossier
	for i := range 24 {
		kr := "kr2"
		if i%2 == 0 {
			kr = "kr3"
		}
		confirmed = append(confirmed, outcomeDossier(
			"d-"+string(rune('a'+i)), kr, "O1.KR.W"+string(rune('a'+i)), domain.DossierConfirmed,
		))
	}

	status := func(krs []domain.KeyResult, ds []domain.Dossier) domain.ObjectiveStatus {
		view := buildGoalsView([]domain.Objective{obj}, krs, ds, nil, outcomeAsOf)
		return view.Objectives[0].Status
	}

	if got := status(krs, confirmed); got != domain.ObjectiveIdle {
		t.Errorf("24 confirmed items, one closed KR: status = %s, want %s", got, domain.ObjectiveIdle)
	}
	if got := status(krs, nil); got != domain.ObjectiveNext {
		t.Errorf("zero items: status = %s, want %s", got, domain.ObjectiveNext)
	}
	withRunning := append(slices.Clone(confirmed), outcomeDossier("d-run", "kr2", "O1.KR2.W99", domain.DossierRunning))
	if got := status(krs, withRunning); got != domain.ObjectiveInProgress {
		t.Errorf("with a running item: status = %s, want %s", got, domain.ObjectiveInProgress)
	}
	closedKR2, closedKR3 := krOpenA, krOpenB
	closedKR2.Closed, closedKR3.Closed = true, true
	allClosed := []domain.KeyResult{krClosed, closedKR2, closedKR3}
	if got := status(allClosed, confirmed); got != domain.ObjectiveDone {
		t.Errorf("all KRs closed: status = %s, want %s", got, domain.ObjectiveDone)
	}

	// Lanes sort in_progress, idle, next, done.
	mk := func(id string, priority int) domain.Objective {
		o := domain.Objective{ID: domain.ID(id), Priority: priority}
		o.Ordinal, o.Handle.Handle = priority, "O"+string(rune('0'+priority))
		return o
	}
	objs := []domain.Objective{mk("done", 4), mk("next", 3), mk("idle", 2), mk("inprogress", 1)}
	krFor := func(objID string, closed bool) domain.KeyResult {
		kr := domain.KeyResult{ID: domain.ID("kr-" + objID), ObjectiveID: domain.ID(objID), Closed: closed}
		return kr
	}
	allKRs := []domain.KeyResult{krFor("done", true), krFor("next", false), krFor("idle", false), krFor("inprogress", false)}
	allDossiers := []domain.Dossier{
		outcomeDossier("d-idle", "kr-idle", "O2.KR1.W1", domain.DossierConfirmed),
		outcomeDossier("d-inprogress", "kr-inprogress", "O4.KR1.W1", domain.DossierRunning),
	}
	board := buildBoardView(buildGoalsView(objs, allKRs, allDossiers, nil, outcomeAsOf), nil, nil)
	var gotOrder []domain.ID
	for _, l := range board.Lanes {
		gotOrder = append(gotOrder, l.Objective.ID)
	}
	if want := []domain.ID{"inprogress", "idle", "next", "done"}; !slices.Equal(gotOrder, want) {
		t.Fatalf("lane order = %v, want %v", gotOrder, want)
	}
}

// TestBoardTerminalCellsCarryNoLiveStepsAndInFlightOrder: SPEC §5.2 items 4–5. A confirmed dossier
// with an unacknowledged audit finding reads flagged, not waiting_human, and needs no human;
// BoardView.InFlight orders needs-human, failed, running, waiting, then handle order, excluding
// landed, parked, and cancelled items; TreeProgress.Failed counts the failed one.
func TestBoardTerminalCellsCarryNoLiveStepsAndInFlightOrder(t *testing.T) {
	obj := domain.Objective{ID: "o1", Priority: 1}
	obj.Ordinal, obj.Handle.Handle = 1, "O1"
	kr := domain.KeyResult{ID: "kr1", ObjectiveID: "o1"}
	kr.Ordinal = 1

	ds := []domain.Dossier{
		outcomeDossier("d-done", "kr1", "O1.KR1.W1", domain.DossierConfirmed),
		outcomeDossier("d-needs", "kr1", "O1.KR1.W2", domain.DossierDelivered),
		outcomeDossier("d-failed", "kr1", "O1.KR1.W3", domain.DossierRunning),
		outcomeDossier("d-running", "kr1", "O1.KR1.W4", domain.DossierRunning),
		outcomeDossier("d-waiting", "kr1", "O1.KR1.W5", domain.DossierRunning),
		outcomeDossier("d-landed", "kr1", "O1.KR1.W6", domain.DossierConfirmed),
		outcomeDossier("d-parked", "kr1", "O1.KR1.W7", domain.DossierParked),
		outcomeDossier("d-cancelled", "kr1", "O1.KR1.W8", domain.DossierCancelled),
	}
	ds[1].WaitingOn = domain.WaitHuman // d-needs
	ds[4].WaitingOn = domain.WaitL3    // d-waiting

	ended := outcomeAsOf.Add(-time.Hour)
	failed := domain.RunFailed
	facts := map[domain.ID]*dossierFacts{
		"d-done": {findings: []domain.AuditFinding{{DossierID: "d-done", State: domain.FindingOpen}}},
		"d-failed": {runs: []domain.Run{
			{ID: "r-failed", Role: domain.RunWorker, Outcome: &failed, EndedAt: &ended},
		}},
		"d-running": {runs: []domain.Run{
			{ID: "r-running", Role: domain.RunWorker, LeaseEpoch: 1},
		}},
		"d-waiting": {findings: []domain.AuditFinding{{DossierID: "d-waiting", State: domain.FindingOpen}}},
	}

	board := buildBoardView(buildGoalsView([]domain.Objective{obj}, []domain.KeyResult{kr}, ds, nil, outcomeAsOf), nil, facts)
	if len(board.Lanes) != 1 || len(board.Lanes[0].KeyResults) != 1 {
		t.Fatalf("unexpected board shape: %+v", board)
	}
	krView := board.Lanes[0].KeyResults[0]

	cellByID := make(map[domain.ID]domain.BoardCell, len(krView.Rows))
	for _, c := range krView.Rows {
		cellByID[c.DossierID] = c
	}

	done := cellByID["d-done"]
	for _, s := range done.Pipeline {
		if s.Status == domain.PipelineWaitingHuman || s.Status == domain.PipelineRunning {
			t.Errorf("confirmed cell carries live step %s=%s", s.Stage, s.Status)
		}
		if s.Stage == domain.StageAudit && s.Status != domain.PipelineFlagged {
			t.Errorf("confirmed cell with findings: audit step = %s, want flagged", s.Status)
		}
	}
	if done.NeedsHuman {
		t.Error("confirmed cell: NeedsHuman = true, want false")
	}

	if got, want := board.InFlight, []domain.ID{"d-needs", "d-failed", "d-running", "d-waiting"}; !slices.Equal(got, want) {
		t.Fatalf("InFlight = %v, want %v", got, want)
	}

	if krView.Tree.Failed != 1 {
		t.Fatalf("Tree.Failed = %d, want 1", krView.Tree.Failed)
	}
}
