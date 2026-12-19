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
	return buildBoardView(buildGoalsView(objs, krs, ds, nil, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), runs, nil)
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

// Lanes order by status, then priority, then handle number; activity never moves them.
func TestBoardLanesOrderByStatusPriorityThenHandleNumber(t *testing.T) {
	id := func(s string) *domain.ID { v := domain.ID(s); return &v }
	// Same status: only the lower-priority objective has the running item, yet it stays second.
	// An in_progress lane precedes a next lane even when the next lane has the better priority.
	objs := []domain.Objective{laneObjective("next", 3, 0), laneObjective("low", 2, 2), laneObjective("high", 1, 1)}
	ds := []domain.Dossier{laneDossier("high", "O1.KR1.W1", domain.DossierOpen), laneDossier("low", "O2.KR1.W1", domain.DossierRunning)}
	runs := []domain.Run{{ID: "r1", DossierID: id("d-O2.KR1.W1"), Role: domain.RunWorker, NodeID: "n", LeaseEpoch: 1}}
	if got, want := laneIDs(laneBoard(objs, ds, runs)), []domain.ID{"high", "low", "next"}; !slices.Equal(got, want) {
		t.Fatalf("lanes = %v, want %v", got, want)
	}

	// Equal status and priority: handle number, numerically (O2 before O10).
	objs = []domain.Objective{laneObjective("o10", 10, 5), laneObjective("o2", 2, 5)}
	if got, want := laneIDs(laneBoard(objs, nil, nil)), []domain.ID{"o2", "o10"}; !slices.Equal(got, want) {
		t.Fatalf("tie lanes = %v, want %v", got, want)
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
