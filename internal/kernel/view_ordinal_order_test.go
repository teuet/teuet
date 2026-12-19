package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// L0 orders KRs by ordinal and a KR's work items by W ordinal, whatever order they were stored in
// (IDs and insertion order scrambled, as after moves).
func TestViewsOrderKRsAndRowsByOrdinal(t *testing.T) {
	obj := domain.Objective{ID: "o"}
	obj.Ordinal, obj.Handle.Handle = 1, "O1"
	mk := func(id string, n int) domain.KeyResult {
		kr := domain.KeyResult{ID: domain.ID(id), ObjectiveID: "o"}
		kr.Ordinal, kr.Handle.Handle = n, "O1.KR"+string(rune('0'+n))
		return kr
	}
	krs := []domain.KeyResult{mk("a", 2), mk("b", 3), mk("c", 1)}
	var ds []domain.Dossier
	for _, h := range []string{"O1.KR1.W10", "O1.KR1.W3", "O1.KR1.W2"} {
		d := domain.Dossier{ID: domain.ID("d-" + h), KRID: "c", State: domain.DossierOpen}
		d.Handle.Handle = h
		ds = append(ds, d)
	}
	goals := buildGoalsView([]domain.Objective{obj}, krs, ds, nil, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	board := buildBoardView(goals, nil, nil)

	want := []domain.ID{"c", "a", "b"}
	var gotGoals, gotBoard []domain.ID
	for _, p := range goals.Objectives[0].KeyResults {
		gotGoals = append(gotGoals, p.KeyResult.ID)
	}
	for _, k := range board.Lanes[0].KeyResults {
		gotBoard = append(gotBoard, k.Progress.KeyResult.ID)
	}
	if !slices.Equal(gotGoals, want) || !slices.Equal(gotBoard, want) {
		t.Fatalf("goals KRs %v, board KRs %v, want %v", gotGoals, gotBoard, want)
	}
	var rows []string
	for _, c := range board.Lanes[0].KeyResults[0].Rows {
		rows = append(rows, c.Handle)
	}
	if w := []string{"O1.KR1.W2", "O1.KR1.W3", "O1.KR1.W10"}; !slices.Equal(rows, w) {
		t.Fatalf("rows = %v, want %v", rows, w)
	}
}
