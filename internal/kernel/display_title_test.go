package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A retitled dossier is named the same in every L0 view that carries a work item title.
func TestEveryViewUsesTheDisplayTitle(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	draft := f.draft()
	draft.Intent.Goal = "Make the US-dollar budget observe-only: it must never stop a run"
	d := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
	const want = "Budget becomes observe-only"
	unwrap(f.svc.RetitleDossier(ctx, owner, d.ID, want))(t)
	d = f.dossier(d.ID)
	f.start(d, domain.RunWorker)

	got := map[string]string{}
	now := unwrap(f.svc.Now(ctx))(t)
	for _, r := range *now.ActiveRuns.Value {
		got["now active run"] = r.Title
	}
	board := unwrap(f.svc.BoardView(ctx))(t)
	for _, lane := range board.Lanes {
		for _, kr := range lane.KeyResults {
			for _, cell := range kr.Rows {
				got["board"] = cell.Title
			}
		}
	}
	for _, n := range unwrap(f.svc.GoalsView(ctx))(t).DAG {
		got["goals"] = n.Title
	}
	for _, it := range unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t).Items {
		got["attention"] = it.Title
	}
	got["team steer"] = teamSteer(domain.Steer{DossierID: d.ID}, d).DossierTitle
	for _, row := range unwrap(f.svc.MineView(ctx, owner, owner.ID))(t).YourActive {
		got["mine"] = row.Title
	}
	eff := unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{From: f.clock.at.Add(-time.Hour), To: f.clock.at.Add(time.Hour)}))(t)
	for _, row := range eff.DossierCosts {
		got["efficiency dossier cost"] = row.Title
	}

	for _, view := range []string{"now active run", "board", "goals", "team steer", "mine", "efficiency dossier cost"} {
		equal(t, view+" title", got[view], want)
	}
}
