package kernel

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func nowWait(t *testing.T, f *fixture, id domain.ID) (domain.DossierWait, bool) {
	t.Helper()
	view := unwrap(f.svc.Now(t.Context()))(t)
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
