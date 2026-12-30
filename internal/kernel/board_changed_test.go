package kernel

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestBoardChangedAt reads from the ledger when each item last changed for a reader. Every item was
// filed two days ago and has one more record, half an hour old.
func TestBoardChangedAt(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	filed, at := l.clock.at.Add(-48*time.Hour), l.clock.at.Add(-30*time.Minute)
	running := func(id domain.ID) domain.Dossier {
		return l.item(id, filed, func(d *domain.Dossier) { d.State = domain.DossierRunning })
	}
	delivered := func(id domain.ID) domain.Dossier {
		d := running(id)
		return l.deliver(d, l.run(id+"-work", d, domain.RunWorker, domain.RunSucceeded, "fake", filed).ID, filed)
	}
	wait := func(d domain.Dossier, on domain.WaitingOn, when time.Time) domain.Dossier {
		before := d
		d.WaitingOn = on
		return l.move(before, d, domain.EventDossierWaitingChanged, when)
	}
	question := func(id domain.ID, kind domain.EventKind, reason string, items ...domain.ID) {
		ev := l.event(kind, domain.EntityAsk, "ask-"+id, id, at)
		ev.Detail = domain.EventDetail{ReasonCode: reason, RelatedIDs: items}
		check(t, l.tx.AppendEvent(t.Context(), ev))
	}
	cases := []struct {
		id   domain.ID
		want time.Time
		do   func(domain.ID)
	}{
		{"set-off", at, func(id domain.ID) { l.run(id+"-r", running(id), domain.RunWorker, "", "fake", at) }},
		{"checking", at, func(id domain.ID) { l.run(id+"-r", delivered(id), domain.RunVerifier, "", "fake", at) }},
		{"handed-in", at, func(id domain.ID) {
			d := running(id)
			l.deliver(d, l.run(id+"-r", d, domain.RunWorker, domain.RunSucceeded, "fake", filed).ID, at)
		}},
		{"sent-back", at, func(id domain.ID) {
			d := delivered(id)
			l.verdict(d, l.run(id+"-r", d, domain.RunReviewer, domain.RunSucceeded, "fake", filed).ID, domain.DecisionReject, at)
		}},
		{"merged", at, func(id domain.ID) {
			d := delivered(id)
			l.effect(d, l.run(id+"-r", d, domain.RunMerge, domain.RunSucceeded, "fake", filed).ID, domain.SideEffectCommitted, at)
		}},
		{"closed", at, func(id domain.ID) { l.confirm(delivered(id), at) }},
		{"called-off", at, func(id domain.ID) {
			l.item(id, filed, func(d *domain.Dossier) { d.State, d.LastEventAt = domain.DossierCancelled, at })
		}},
		{"held-up", at, func(id domain.ID) { wait(l.item(id, filed, nil), domain.WaitDeps, at) }},
		{"let-go", at, func(id domain.ID) { wait(wait(l.item(id, filed, nil), domain.WaitHuman, filed), domain.WaitNone, at) }},
		{"questioned", at, func(id domain.ID) { running(id); question(id, domain.EventAskOpened, "", id) }},
		{"answered", at, func(id domain.ID) { running(id); question(id, domain.EventAskAnswered, "", id) }},
		{"withdrawn-second", at, func(id domain.ID) {
			running(id)
			question("answered", domain.EventAskWithdrawn, "obsolete", "answered", id)
		}},
		{"closed-then-asked", at, func(id domain.ID) { l.confirm(delivered(id), filed); question(id, domain.EventAskOpened, "", id) }},

		{"only-filed", filed, func(id domain.ID) { l.item(id, filed, nil) }},
		{"in-line", filed, func(id domain.ID) { l.run(id+"-r", running(id), domain.RunWorker, "", "", at) }},
		{"wants-node", filed, func(id domain.ID) { wait(l.item(id, filed, nil), domain.WaitNode, at) }},
		{"heartbeat", filed, func(id domain.ID) {
			r := l.run(id+"-r", running(id), domain.RunWorker, "", "fake", filed)
			r.LastEventAt = &at
			check(t, l.tx.UpdateRun(t.Context(), 1, r, l.event(domain.EventRunReceipt, domain.EntityRun, r.ID, id, at)))
		}},
		{"urgent", filed, func(id domain.ID) {
			d := l.item(id, filed, nil)
			before := d
			d.Priority = new(1)
			l.move(before, d, domain.EventDossierSteered, at)
		}},
		{"noted", filed, func(id domain.ID) {
			l.item(id, filed, nil)
			check(t, l.tx.AppendEvent(t.Context(), l.event(domain.EventDossierTouched, domain.EntityDossier, id, id, at)))
		}},
		{"question-joined", filed, func(id domain.ID) { running(id); question(id, domain.EventAskOpened, askJoinedCode, id) }},
		{"closed-then-noted", filed, func(id domain.ID) {
			l.confirm(delivered(id), filed)
			check(t, l.tx.AppendEvent(t.Context(), l.event(domain.EventDossierTouched, domain.EntityDossier, id, id, at)))
		}},
		{"unknown", time.Time{}, func(id domain.ID) {
			d := l.item(id+"-model", filed, nil)
			d.ID, d.State, d.Handle = id, domain.DossierCancelled, domain.Handle{Handle: "O1.KR1.W900", Ordinal: 900}
			ev := l.event(domain.EventDossierCreated, domain.EntityDossier, id, id, filed)
			ev.DossierRev = &d.Rev
			check(t, l.tx.InsertDossier(t.Context(), d, ev))
		}},
	}
	l.write(func() {
		for _, c := range cases {
			c.do(c.id)
		}
	})

	board := unwrap(l.service(l.db).BoardView(t.Context(), "alice"))(t)
	kr, got, lately := board.Lanes[0].KeyResults[0], map[domain.ID]time.Time{}, 0
	for _, cell := range kr.Rows {
		if cell.ChangedAt != nil {
			got[cell.DossierID] = *cell.ChangedAt
			if board.AsOf.Sub(*cell.ChangedAt) < 24*time.Hour {
				lately++
			}
		}
	}
	for _, c := range cases {
		if !got[c.id].Equal(c.want) {
			t.Errorf("%s changed at %v, want %v", c.id, got[c.id], c.want)
		}
	}
	equal(t, "items of the key result changed within a day", kr.Tree.Changed, lately)
	equal(t, "items of the objective changed within a day", board.Lanes[0].Progress.Changed, lately)
}
