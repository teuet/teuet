package kernel

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func nowWait(t *testing.T, f *fixture, id domain.ID) (domain.DossierWait, bool) {
	t.Helper()
	view := unwrap(f.svc.Now(t.Context(), owner.ID))(t)
	i := slices.IndexFunc(*view.Waiting.Value, func(w domain.DossierWait) bool { return w.DossierID == id })
	if i < 0 {
		return domain.DossierWait{}, false
	}
	return (*view.Waiting.Value)[i], true
}

func TestWaitDetailExplainsNonParkedWaits(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	asked := f.create()
	ask := unwrap(f.svc.OpenAsk(ctx, owner, askRequest(asked)))(t)
	w, _ := nowWait(t, f, asked.ID)
	equal(t, "human wait", w.WaitingOn, domain.WaitHuman)
	if w.Detail == nil || w.Detail.Ref != ask.ID || w.Detail.Token != string(ask.Kind) {
		t.Fatalf("human detail = %+v, want ask %s (%s)", w.Detail, ask.ID, ask.Kind)
	}
	view := unwrap(f.svc.DossierView(ctx, asked.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Ref != ask.ID {
		t.Fatalf("dossier view wait = %+v", view.Wait)
	}

	dep := f.create()
	blocked := f.create(dep.ID)
	w, _ = nowWait(t, f, blocked.ID)
	equal(t, "deps wait", w.WaitingOn, domain.WaitDeps)
	if w.Detail == nil || w.Detail.Ref != dep.ID || w.Detail.Token != string(domain.DossierOpen) {
		t.Fatalf("deps detail = %+v", w.Detail)
	}

	nodeWait := f.create()
	_, err := write(ctx, f.svc.(*service), owner, func(c command) (domain.Dossier, error) {
		return c.setWaiting(nodeWait, domain.WaitNode, "no_eligible_node")
	})
	check(t, err)
	w, _ = nowWait(t, f, nodeWait.ID)
	equal(t, "node wait", w.WaitingOn, domain.WaitNode)
	if w.Detail == nil || w.Detail.Token != "no_eligible_node" || w.Detail.Ref != "" {
		t.Fatalf("node detail = %+v", w.Detail)
	}
}

func TestWaitDetailLeavesParkedWaitNone(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "later"}})
	equal(t, "parked waits on none", f.dossier(d.ID).WaitingOn, domain.WaitNone)
	w, ok := nowWait(t, f, d.ID)
	if !ok || w.Detail != nil || w.DetailUnavailable != "" || w.ParkReason == nil {
		t.Fatalf("parked row = %+v ok=%v", w, ok)
	}
}

func TestCancelledDependencyIsNamed(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	active := f.create()
	cancelled := f.create()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	draft := f.draft(active.ID, cancelled.ID)
	draft.Owner = alice.ID
	blocked := unwrap(f.svc.CreateDossier(ctx, alice, draft))(t)
	f.steer(cancelled, domain.SteerCancel, domain.SteerPayload{})

	checkWait := func(w domain.DossierWait) {
		t.Helper()
		equal(t, "waiting dossier", w.DossierID, blocked.ID)
		equal(t, "wait kind", w.WaitingOn, domain.WaitDeps)
		if w.Detail == nil || w.Detail.Ref != cancelled.ID || w.Detail.Token != "cancelled" {
			t.Fatalf("wait detail = %+v, want dependency %s cancelled", w.Detail, cancelled.ID)
		}
	}
	w, ok := nowWait(t, f, blocked.ID)
	equal(t, "Now has wait", ok, true)
	checkWait(w)
	brief := unwrap(f.svc.L3Brief(ctx, alice, alice.ID))(t)
	equal(t, "lines in the brief", len(brief.Waiting), 1)
	checkWait(domain.DossierWait{DossierID: brief.Waiting[0].DossierID, WaitingOn: brief.Waiting[0].WaitingOn, Detail: brief.Waiting[0].Detail})
}
