package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestGoalsViewNextMilestone(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dos := func(id string, st domain.DossierState, deps ...domain.ID) domain.Dossier {
		d := domain.Dossier{ID: domain.ID(id), KRID: "kr-run", State: st, WaitingOn: domain.WaitNone}
		d.Intent.Goal = "goal " + id
		d.DependsOn = deps
		return d
	}
	done := dos("d9", domain.DossierConfirmed)
	done.KRID = "kr-done"
	blocked := dos("d8", domain.DossierOpen, "d1")
	blocked.KRID = "kr-blocked"
	upstream := dos("d1", domain.DossierParked)
	upstream.KRID = "kr-blocked"
	ds := []domain.Dossier{
		dos("d1x", domain.DossierConfirmed), dos("d2", domain.DossierOpen), dos("d3", domain.DossierRunning),
		dos("d4", domain.DossierCancelled), done, blocked, upstream,
	}
	krs := []domain.KeyResult{
		{ID: "kr-run", ObjectiveID: "o"}, {ID: "kr-done", ObjectiveID: "o"}, {ID: "kr-blocked", ObjectiveID: "o"},
	}
	v := buildGoalsView([]domain.Objective{{ID: "o", Priority: 1}}, krs, ds, nil, at)
	got := map[domain.ID]domain.KRProgress{}
	for _, kp := range v.Objectives[0].KeyResults {
		got[kp.KeyResult.ID] = kp
	}

	run := got["kr-run"]
	if run.Next == nil || run.Next.DossierID != "d3" || run.Next.Why != "running" || run.Remaining != 2 {
		t.Fatalf("running KR: next=%+v remaining=%d", run.Next, run.Remaining)
	}
	if d := got["kr-done"]; d.Next != nil || d.Remaining != 0 {
		t.Fatalf("complete KR: next=%+v remaining=%d", d.Next, d.Remaining)
	}
	// d1 is parked (ID-first) and d8 is open but blocked by it: both blocked, earliest wins.
	b := got["kr-blocked"]
	if b.Next == nil || b.Next.DossierID != "d1" || b.Next.Why != "blocked" || b.Remaining != 2 {
		t.Fatalf("blocked KR: next=%+v remaining=%d", b.Next, b.Remaining)
	}
}
