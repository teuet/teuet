package metrics_test

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

// Each dossier cost row names its dossier by handle and display title; goal text never reaches the view.
func TestEfficiencyDossierCostsCarryDisplayTitle(t *testing.T) {
	start, end := now.Add(-2*day), now.Add(-day)
	db := openCostLedger(t, now, start, end)
	actor := domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}
	const goal = "Make the US-dollar budget observe-only: it must never gate dispatch. Do: 1. In cost.go change everything."

	row := func() domain.DossierCostRow {
		t.Helper()
		view, err := metrics.New(db, &fixedClock{at: now}, 0).Efficiency(t.Context(), domain.TimeRange{})
		if err != nil || len(view.DossierCosts) != 1 {
			t.Fatalf("dossier costs = %+v, err %v", view.DossierCosts, err)
		}
		return view.DossierCosts[0]
	}
	setIntent := func(title string) {
		t.Helper()
		if err := db.Update(t.Context(), func(tx store.Tx) error {
			d, err := tx.Dossier(t.Context(), "d-cost")
			if err != nil {
				return err
			}
			next := d
			next.Intent.Goal, next.Intent.Title = goal, title
			next.Handle = domain.Handle{Handle: "O2.KR3.W4"}
			next.Rev++
			ev := audit(domain.ID("ev-retitle-"+string(rune('a'+next.Rev))), domain.EventDossierRetitled, domain.EntityDossier, d.ID, actor, end)
			ev.DossierID, ev.DossierRev = &next.ID, &next.Rev
			return tx.UpdateDossier(t.Context(), d.Rev, next, ev)
		}); err != nil {
			t.Fatal(err)
		}
	}

	setIntent("Budget becomes observe-only")
	got := row()
	if got.Title != "Budget becomes observe-only" || got.Handle != "O2.KR3.W4" {
		t.Fatalf("retitled row = title %q handle %q", got.Title, got.Handle)
	}
	setIntent("")
	if got := row(); got.Title == goal || len(got.Title) > domain.TitleMax*4 {
		t.Fatalf("derived title carries goal text: %q", got.Title)
	}
}
