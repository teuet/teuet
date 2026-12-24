package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// An active run names its item the way the Board does: handle, short title and pipeline stage, computed in L0.
func TestNowActiveRunsCarryHandleTitleStage(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	run := f.start(d, domain.RunWorker)

	view := unwrap(f.svc.Now(t.Context(), owner.ID))(t)
	runs := *view.ActiveRuns.Value
	equal(t, "active runs", len(runs), 1)
	got := runs[0]
	equal(t, "run", got.ID, run.ID)
	equal(t, "handle", got.Handle, d.Handle.Handle)
	equal(t, "stage", got.Stage, domain.StageWork)
	if got.Handle == "" || got.Title == "" {
		t.Fatalf("active run lacks handle or title: %+v", got)
	}

	board := unwrap(f.svc.BoardView(t.Context(), owner.ID))(t)
	for _, obj := range board.Lanes {
		for _, kr := range obj.KeyResults {
			for _, cell := range kr.Rows {
				if cell.DossierID == d.ID {
					equal(t, "title matches the Board", got.Title, cell.Title)
					return
				}
			}
		}
	}
	t.Fatal("dossier not on the board")
}
