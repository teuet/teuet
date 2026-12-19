package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestArchivedScopeHidesEmptyLanes covers requirement 2 (SPEC §2.6): the Archived scope never
// shows a lane for a closed Objective with zero dossiers across every one of its Key Results,
// even a cancelled-only one, while a closed Objective that holds a dossier still shows, and an
// open Objective is unaffected either way. `teuet okr prune` (requirement 1) is the real fix for
// the shell; this is the defensive backstop for one that has not been pruned yet.
func TestArchivedScopeHidesEmptyLanes(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	objs := []domain.Objective{
		{ID: "o-empty", Title: "Empty shell", Closed: true},
		{ID: "o-full", Title: "Has a cancelled dossier", Closed: true},
		{ID: "o-open", Title: "Still open", Closed: false},
	}
	krs := []domain.KeyResult{
		{ID: "kr-empty", ObjectiveID: "o-empty"},
		{ID: "kr-full", ObjectiveID: "o-full"},
		{ID: "kr-open", ObjectiveID: "o-open"},
	}
	dos := func(id, kr, handle string, st domain.DossierState) domain.Dossier {
		d := domain.Dossier{ID: domain.ID(id), KRID: domain.ID(kr), State: st}
		d.Handle.Handle = handle
		d.Intent.Goal = "goal " + id
		return d
	}
	ds := []domain.Dossier{
		// Cancelled still counts as "has a dossier" (KRProgress.TotalDossiers), even though it
		// drops out of TreeProgress.Scope (requirement 3's own history, not progress).
		dos("d-full", "kr-full", "O2.KR1.W1", domain.DossierCancelled),
		dos("d-open", "kr-open", "O3.KR1.W1", domain.DossierOpen),
	}
	view := buildBoardView(buildGoalsView(objs, krs, ds, nil, at), nil, nil)

	if len(view.Archived) != 1 {
		t.Fatalf("Archived = %d lanes, want exactly 1 (o-full): %+v", len(view.Archived), view.Archived)
	}
	if view.Archived[0].Objective.ID != "o-full" {
		t.Fatalf("Archived[0] = %s, want o-full", view.Archived[0].Objective.ID)
	}
	if slices.ContainsFunc(view.Archived, func(l domain.BoardLane) bool { return l.Objective.ID == "o-empty" }) {
		t.Fatal("empty closed objective o-empty must not appear in Archived")
	}

	// The open Objective is untouched by the Archived filter: it stays in Lanes regardless.
	if !slices.ContainsFunc(view.Lanes, func(l domain.BoardLane) bool { return l.Objective.ID == "o-open" }) {
		t.Fatal("open objective o-open must still appear in Lanes")
	}
}
