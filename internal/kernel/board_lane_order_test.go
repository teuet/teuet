package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func laneObjective(id string, ordinal, priority int) domain.Objective {
	o := domain.Objective{ID: domain.ID(id), Priority: priority}
	o.Ordinal, o.Handle.Handle = ordinal, "O"+string(rune('0'+ordinal%10))
	return o
}

func laneBoard(objs []domain.Objective, ds []domain.Dossier, runs []domain.Run) domain.BoardView {
	var krs []domain.KeyResult
	for _, o := range objs {
		krs = append(krs, domain.KeyResult{ID: domain.ID("kr-" + string(o.ID)), ObjectiveID: o.ID})
	}
	return buildBoardView(goalsOf(objs, krs, ds, nil, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), runs, nil)
}

func laneDossier(obj, handle string, st domain.DossierState) domain.Dossier {
	d := domain.Dossier{ID: domain.ID("d-" + handle), KRID: domain.ID("kr-" + obj), State: st}
	d.Handle.Handle = handle
	return d
}

func laneIDs(b domain.BoardView) []domain.ID {
	var out []domain.ID
	for _, l := range b.Lanes {
		out = append(out, l.Objective.ID)
	}
	return out
}

// Objectives keep the order in which they were created: closing one, finishing it or starting
// work never moves it, and open and closed ones share the one list.
func TestBoardOrderIsCreationOrderInEveryState(t *testing.T) {
	id := func(s string) *domain.ID { v := domain.ID(s); return &v }
	day := func(n int) time.Time { return time.Date(2025, 1, n, 0, 0, 0, 0, time.UTC) }
	// Created first to last: closed, idle, running, closed, not started. Priority and handle
	// number run the other way, and goalsOf hands them over newest first.
	objs := []domain.Objective{laneObjective("fresh", 1, 1), laneObjective("shut", 2, 2), laneObjective("busy", 3, 3), laneObjective("idle", 4, 4), laneObjective("old", 5, 5)}
	for i := range objs {
		objs[i].CreatedAt = day(len(objs) - i)
	}
	objs[1].Closed, objs[4].Closed = true, true
	ds := []domain.Dossier{
		laneDossier("old", "A2.KR1.W1", domain.DossierConfirmed), laneDossier("idle", "O4.KR1.W1", domain.DossierConfirmed),
		laneDossier("busy", "O3.KR1.W1", domain.DossierRunning), laneDossier("shut", "A1.KR1.W1", domain.DossierConfirmed),
	}
	runs := []domain.Run{{ID: "r1", DossierID: id("d-O3.KR1.W1"), Role: domain.RunWorker, NodeID: "n", LeaseEpoch: 1}}
	b := laneBoard(objs, ds, runs)
	if got, want := laneIDs(b), []domain.ID{"old", "idle", "busy", "shut", "fresh"}; !slices.Equal(got, want) {
		t.Fatalf("lanes = %v, want %v", got, want)
	}
	if got := []domain.ObjectiveStatus{b.Lanes[0].Status, b.Lanes[3].Status}; got[0] != domain.ObjectiveArchived || got[1] != domain.ObjectiveArchived {
		t.Fatalf("closed lanes say %v, want archived", got)
	}
	if len(b.Archived) != 0 {
		t.Fatalf("a separate closed list of %d lanes, want none", len(b.Archived))
	}
	// Closed objectives stay out of every total at the top.
	for _, st := range b.Stages {
		if st.State == domain.DossierConfirmed && st.Count != 1 {
			t.Fatalf("confirmed total = %d, want 1 (the open objective's item only)", st.Count)
		}
	}
	if len(b.Overview.Objectives) != 3 {
		t.Fatalf("overview rows = %d, want the 3 open objectives", len(b.Overview.Objectives))
	}

	// Created at the same instant: handle number, numerically (O2 before O10).
	objs = []domain.Objective{laneObjective("o10", 10, 5), laneObjective("o2", 2, 5)}
	if got, want := laneIDs(laneBoard(objs, nil, nil)), []domain.ID{"o2", "o10"}; !slices.Equal(got, want) {
		t.Fatalf("tie order = %v, want %v", got, want)
	}
}

func TestBoardKRRowsAreInWOrder(t *testing.T) {
	objs := []domain.Objective{laneObjective("o", 1, 1)}
	ds := []domain.Dossier{
		laneDossier("o", "O1.KR1.W10", domain.DossierOpen),
		laneDossier("o", "O1.KR1.W2", domain.DossierConfirmed),
	}
	var got []string
	for _, c := range laneBoard(objs, ds, nil).Lanes[0].KeyResults[0].Rows {
		got = append(got, c.Handle)
	}
	if want := []string{"O1.KR1.W2", "O1.KR1.W10"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}
