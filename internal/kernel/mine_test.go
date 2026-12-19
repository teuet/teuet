package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestMineViewMembershipAndOrder(t *testing.T) {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	d := func(id string, owner domain.ID, st domain.DossierState, w domain.WaitingOn, ago time.Duration) domain.Dossier {
		return domain.Dossier{ID: domain.ID(id), Owner: owner, State: st, WaitingOn: w, LastEventAt: at.Add(-ago), Intent: domain.Intent{Goal: id}}
	}
	dossiers := []domain.Dossier{
		d("ask-late", "me", domain.DossierDelivered, domain.WaitHuman, time.Hour),
		d("ask-soon", "other", domain.DossierRunning, domain.WaitHuman, time.Hour),
		d("verdict", "me", domain.DossierDelivered, domain.WaitHuman, 5*time.Hour),
		d("run-new", "me", domain.DossierRunning, domain.WaitNone, time.Minute),
		d("run-old", "me", domain.DossierRunning, domain.WaitNone, time.Hour),
		d("theirs", "other", domain.DossierRunning, domain.WaitNone, time.Minute),
		d("done", "me", domain.DossierConfirmed, domain.WaitNone, time.Minute),
		d("done-ask", "me", domain.DossierConfirmed, domain.WaitHuman, time.Minute),
	}
	ask := func(id string, to domain.ID, deadline time.Duration, st domain.AskState, on ...domain.ID) domain.Ask {
		return domain.Ask{ID: domain.ID(id), Addressee: to, DossierIDs: on, Deadline: at.Add(deadline), State: st, OpenedAt: at.Add(-time.Hour)}
	}
	asks := []domain.Ask{
		ask("a1", "me", 4*time.Hour, domain.AskOpen, "ask-late"),
		ask("a2", "me", time.Hour, domain.AskOpen, "ask-soon", "done-ask"),
		ask("a3", "other", time.Minute, domain.AskOpen, "run-new"),
		ask("a4", "me", time.Minute, domain.AskAnswered, "run-old"),
	}
	v := buildMineView(dossiers, asks, "me", at)
	ids := func(rows []domain.MineRow) (out []string) {
		for _, r := range rows {
			out = append(out, string(r.DossierID))
		}
		return
	}
	join := func(s []string) string { return "[" + stringsJoin(s) + "]" }
	if got, want := join(ids(v.AwaitingYou)), "[ask-soon ask-late verdict]"; got != want {
		t.Errorf("awaiting = %s, want %s", got, want)
	}
	if got, want := join(ids(v.YourActive)), "[ask-late verdict run-new run-old]"; got != want {
		t.Errorf("active = %s, want %s", got, want)
	}
	if v.AwaitingYou[0].Deadline == nil || v.AwaitingYou[2].Deadline != nil {
		t.Error("deadline belongs to ask-backed rows only")
	}
	if e := buildMineView(nil, nil, "me", at); e.AwaitingYou == nil || e.YourActive == nil {
		t.Error("empty lists must be [] not null")
	}
}

func stringsJoin(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += " "
		}
		out += x
	}
	return out
}
