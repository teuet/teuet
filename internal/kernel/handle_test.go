package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestHandlesAreStableAcrossPriorityReorder(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	o2 := unwrap(f.svc.CreateObjective(ctx, owner, "Second", 1))(t)
	kr2 := unwrap(f.svc.CreateKeyResult(ctx, owner, o2.ID, "Second result"))(t)
	d1, d2 := f.create(), f.create()
	other := f.draft()
	other.KRID = kr2.ID
	d3 := unwrap(f.svc.CreateDossier(ctx, owner, other))(t)

	o1 := unwrap(f.svc.GoalsView(ctx))(t).Objectives
	got := []string{f.kr.Handle.Handle, d1.Handle.Handle, d2.Handle.Handle, kr2.Handle.Handle, d3.Handle.Handle}
	want := []string{"O1.KR1", "O1.KR1.W1", "O1.KR1.W2", "O2.KR1", "O2.KR1.W1"}
	for i := range want {
		equal(t, "handle", got[i], want[i])
	}
	equal(t, "display order before", o1[0].Objective.Handle.Handle, "O2") // priority 1 sorts before 2

	check(t, f.svc.SetObjectivePriority(ctx, owner, o2.ID, 9))
	view := unwrap(f.svc.GoalsView(ctx))(t)
	equal(t, "display order after", view.Objectives[0].Objective.Handle.Handle, "O1")
	equal(t, "reordered handle", view.Objectives[1].Objective.Handle.Handle, "O2")
	equal(t, "dossier handle", f.dossier(d3.ID).Handle.Handle, "O2.KR1.W1")
}

func TestAliasIsOptionalUniqueAndResolvableInView(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d1, d2 := f.create(), f.create()
	equal(t, "no alias by default", d1.Alias, "")

	check(t, f.svc.SetAlias(ctx, owner, domain.EntityDossier, d1.ID, "login-flow"))
	equal(t, "alias", f.dossier(d1.ID).Alias, "login-flow")
	equal(t, "handle unchanged", f.dossier(d1.ID).Handle.Handle, "O1.KR1.W1")
	equal(t, "rev unchanged", f.dossier(d1.ID).Rev, d1.Rev)
	for _, n := range unwrap(f.svc.GoalsView(ctx))(t).DAG {
		if n.DossierID == d1.ID {
			equal(t, "projected alias", n.Alias, "login-flow")
		}
	}

	if f.svc.SetAlias(ctx, owner, domain.EntityDossier, d2.ID, "login-flow") == nil {
		t.Fatal("duplicate alias accepted")
	}
	for _, bad := range []string{"O1.KR1", "x", "Upper", "id-abc"} {
		if f.svc.SetAlias(ctx, owner, domain.EntityDossier, d2.ID, bad) == nil {
			t.Fatalf("alias %q accepted", bad)
		}
	}
	check(t, f.svc.SetAlias(ctx, owner, domain.EntityKeyResult, f.kr.ID, "core"))
	check(t, f.svc.SetAlias(ctx, owner, domain.EntityDossier, d1.ID, ""))
	equal(t, "cleared", f.dossier(d1.ID).Alias, "")
}
