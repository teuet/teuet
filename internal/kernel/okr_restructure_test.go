package kernel

import (
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestDossierMoveRebindsAndKeepsOldHandleAsAlias(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	o2 := unwrap(f.svc.CreateObjective(ctx, owner, "Second", 5))(t)
	kr2 := unwrap(f.svc.CreateKeyResult(ctx, owner, o2.ID, "Second result"))(t)
	d1, d2 := f.create(), f.create()
	f.deliver(d2)
	check(t, f.svc.SetAlias(ctx, owner, domain.EntityDossier, d2.ID, "keep-me"))

	moved := unwrap(f.svc.MoveDossier(ctx, owner, d2.ID, f.dossier(d2.ID).Rev, kr2.ID))(t)
	equal(t, "new KR", moved.KRID, kr2.ID)
	equal(t, "new handle", moved.Handle.Handle, "O2.KR1.W1")
	equal(t, "alias kept", f.dossier(d2.ID).Alias, "keep-me")
	equal(t, "untouched sibling", f.dossier(d1.ID).Handle.Handle, "O1.KR1.W1")
	equal(t, "state kept", f.dossier(d2.ID).State, domain.DossierDelivered)

	view := unwrap(f.svc.GoalsView(ctx))(t)
	if !slicesHas(view.FormerHandles, domain.FormerHandle{Handle: "O1.KR1.W2", Kind: domain.EntityDossier, ID: d2.ID, ParentID: f.kr.ID, Ordinal: 2}) {
		t.Fatalf("old handle not recorded: %+v", view.FormerHandles)
	}
	for _, p := range view.Objectives {
		for _, kr := range p.KeyResults {
			want := map[domain.ID]int{f.kr.ID: 1, kr2.ID: 1}[kr.KeyResult.ID]
			equal(t, "KR progress follows the move", kr.TotalDossiers, want)
		}
	}
	// A new dossier in the source KR never reuses the vacated ordinal.
	equal(t, "ordinal not reused", f.create().Handle.Handle, "O1.KR1.W3")

	dv := unwrap(f.svc.DossierView(ctx, d2.ID))(t)
	equal(t, "moves recorded", len(dv.Moves), 1)
	equal(t, "moved from", dv.Moves[0].FromHandle, "O1.KR1.W2")
	equal(t, "moved to", dv.Moves[0].ToHandle, "O2.KR1.W1")
	equal(t, "moved by", dv.Moves[0].By.ID, owner.ID)

	stale := d2.Rev
	if _, err := f.svc.MoveDossier(ctx, owner, d2.ID, stale, f.kr.ID); err == nil {
		t.Fatal("stale base revision accepted")
	}
}

func TestObjectiveCloseRejectsOpenWork(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()

	err := f.svc.SetObjectiveClosed(ctx, owner, f.kr.ObjectiveID, true)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), d.Handle.Handle) {
		t.Fatalf("close with open work = %v, want invalid listing %s", err, d.Handle.Handle)
	}
	if err := f.svc.SetKeyResultClosed(ctx, owner, f.kr.ID, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("KR close with open work = %v", err)
	}

	o2 := unwrap(f.svc.CreateObjective(ctx, owner, "Target", 5))(t)
	kr2 := unwrap(f.svc.CreateKeyResult(ctx, owner, o2.ID, "Target result"))(t)
	unwrap(f.svc.MoveDossier(ctx, owner, d.ID, d.Rev, kr2.ID))(t)
	check(t, f.svc.SetObjectiveClosed(ctx, owner, f.kr.ObjectiveID, true))

	view := unwrap(f.svc.GoalsView(ctx))(t)
	equal(t, "active objectives", len(view.Objectives), 1)
	equal(t, "closed group", len(view.Closed), 1)
	equal(t, "closed objective", view.Closed[0].Objective.ID, f.kr.ObjectiveID)

	if _, err := f.svc.CreateDossier(ctx, owner, f.draft()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("dossier created in closed objective: %v", err)
	}
	if _, err := f.svc.MoveDossier(ctx, owner, d.ID, f.dossier(d.ID).Rev, f.kr.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("move into closed objective: %v", err)
	}
	check(t, f.svc.SetObjectiveClosed(ctx, owner, f.kr.ObjectiveID, false))
	equal(t, "reopened", len(unwrap(f.svc.GoalsView(ctx))(t).Objectives), 2)
}

func TestKRMoveRenumbers(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	o2 := unwrap(f.svc.CreateObjective(ctx, owner, "Second", 5))(t)
	existing := unwrap(f.svc.CreateKeyResult(ctx, owner, o2.ID, "Existing"))(t)
	d := f.create()

	check(t, f.svc.MoveKeyResult(ctx, owner, f.kr.ID, o2.ID))
	moved := unwrap(f.svc.GoalsView(ctx))(t)
	handles := map[domain.ID]string{}
	for _, p := range moved.Objectives {
		for _, kr := range p.KeyResults {
			handles[kr.KeyResult.ID] = kr.KeyResult.Handle.Handle
		}
	}
	equal(t, "existing KR keeps handle", handles[existing.ID], "O2.KR1")
	equal(t, "moved KR renumbered", handles[f.kr.ID], "O2.KR2")
	equal(t, "dossier handle follows", f.dossier(d.ID).Handle.Handle, "O2.KR2.W1")
	if !slicesHas(moved.FormerHandles, domain.FormerHandle{Handle: "O1.KR1", Kind: domain.EntityKeyResult, ID: f.kr.ID, ParentID: f.kr.ObjectiveID, Ordinal: 1}) ||
		!slicesHas(moved.FormerHandles, domain.FormerHandle{Handle: "O1.KR1.W1", Kind: domain.EntityDossier, ID: d.ID, ParentID: f.kr.ID, Ordinal: 1}) {
		t.Fatalf("former handles missing: %+v", moved.FormerHandles)
	}
	// The vacated KR ordinal stays taken.
	equal(t, "ordinal not reused", unwrap(f.svc.CreateKeyResult(ctx, owner, f.kr.ObjectiveID, "Fresh"))(t).Handle.Handle, "O1.KR2")

	check(t, f.svc.EditKeyResult(ctx, owner, f.kr.ID, "Renamed"))
	check(t, f.svc.EditObjective(ctx, owner, o2.ID, "Milestone"))
	if f.svc.EditObjective(ctx, owner, o2.ID, "  ") == nil {
		t.Fatal("blank title accepted")
	}
}

func TestOKRRestructureRequiresHuman(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	o2 := unwrap(f.svc.CreateObjective(ctx, owner, "Second", 5))(t)
	kr2 := unwrap(f.svc.CreateKeyResult(ctx, owner, o2.ID, "Second result"))(t)
	l3 := domain.Principal{ID: "lead", Kind: domain.PrincipalL3}

	for _, actor := range []domain.Principal{
		{ID: "kernel", Kind: domain.PrincipalKernel}, {ID: "node", Kind: domain.PrincipalNode}, {ID: "run", Kind: domain.PrincipalRun},
	} {
		for name, err := range map[string]error{
			"edit objective": f.svc.EditObjective(ctx, actor, o2.ID, "x"),
			"close":          f.svc.SetObjectiveClosed(ctx, actor, o2.ID, true),
			"edit kr":        f.svc.EditKeyResult(ctx, actor, kr2.ID, "x"),
			"close kr":       f.svc.SetKeyResultClosed(ctx, actor, kr2.ID, true),
			"move kr":        f.svc.MoveKeyResult(ctx, actor, kr2.ID, f.kr.ObjectiveID),
			"move dossier":   unwrapErr2(f.svc.MoveDossier(ctx, actor, d.ID, d.Rev, kr2.ID)),
		} {
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s as %s = %v, want forbidden", name, actor.Kind, err)
			}
		}
	}
	equal(t, "nothing moved", f.dossier(d.ID).KRID, f.kr.ID)
	unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
		Owner: owner.ID, Principal: l3, TokenHash: domain.SHA256Hex([]byte("okr-l3-token")),
	}))(t)
	unwrap(f.svc.MoveDossier(ctx, l3, d.ID, d.Rev, kr2.ID))(t)
	check(t, f.svc.EditObjective(ctx, owner, o2.ID, "Milestone"))
}

func unwrapErr2(_ domain.Dossier, err error) error { return err }

func slicesHas[T comparable](list []T, want T) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func TestUnfiledItemsShareOneDestinationOutsideGoals(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	draft := f.draft()
	draft.KRID = ""
	alice := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	draft.Owner = bob.ID
	other := unwrap(f.svc.CreateDossier(ctx, bob, draft))(t)
	equal(t, "shared destination", other.KRID, alice.KRID)
	equal(t, "standing key result", alice.KRID, domain.UnfiledKR)
	view := unwrap(f.svc.GoalsView(ctx))(t)
	equal(t, "unfiled count", len(view.Unfiled), 2)
	equal(t, "objective count", len(view.Objectives), 1)
	equal(t, "goal progress", view.Objectives[0].KeyResults[0].TotalDossiers, 0)
	if err := f.svc.SetKeyResultClosed(ctx, owner, alice.KRID, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("close Unfiled: %v", err)
	}
	filed := unwrap(f.svc.MoveDossier(ctx, owner, alice.ID, alice.Rev, f.kr.ID))(t)
	equal(t, "filed item", filed.KRID, f.kr.ID)
	unfiled := unwrap(f.svc.MoveDossier(ctx, owner, alice.ID, filed.Rev, ""))(t)
	equal(t, "unfiled item", unfiled.KRID, alice.KRID)
	equal(t, "same intent", unfiled.Intent.SHA256, alice.Intent.SHA256)
}
