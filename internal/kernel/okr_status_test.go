package kernel

import (
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// findObjective locates an Objective's progress row (active or archived) in a GoalsView.
func findObjective(view domain.GoalsView, id domain.ID) (domain.ObjectiveProgress, bool) {
	for _, op := range view.Objectives {
		if op.Objective.ID == id {
			return op, true
		}
	}
	for _, op := range view.Closed {
		if op.Objective.ID == id {
			return op, true
		}
	}
	return domain.ObjectiveProgress{}, false
}

func findKeyResult(view domain.GoalsView, id domain.ID) (domain.KRProgress, bool) {
	for _, op := range view.Objectives {
		for _, kr := range op.KeyResults {
			if kr.KeyResult.ID == id {
				return kr, true
			}
		}
	}
	for _, op := range view.Closed {
		for _, kr := range op.KeyResults {
			if kr.KeyResult.ID == id {
				return kr, true
			}
		}
	}
	return domain.KRProgress{}, false
}

func TestObjectiveStatusDoneNextInProgressArchived(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Bug fix: a brand-new milestone with zero Key Results is "next", never "done".
	empty := unwrap(f.svc.CreateObjective(ctx, owner, "Empty milestone", 5))(t)

	// f.kr's objective gets an open dossier: in_progress.
	f.create()

	// An Objective whose Key Result has no dossiers at all: next.
	idle := unwrap(f.svc.CreateObjective(ctx, owner, "Idle", 6))(t)
	unwrap(f.svc.CreateKeyResult(ctx, owner, idle.ID, "Idle result"))(t)

	// An Objective whose only Key Result is achieved: done.
	doneObj := unwrap(f.svc.CreateObjective(ctx, owner, "Done", 7))(t)
	doneKR := unwrap(f.svc.CreateKeyResult(ctx, owner, doneObj.ID, "Finished result"))(t)
	check(t, f.svc.SetKeyResultClosed(ctx, owner, doneKR.ID, true, ""))

	// A human-closed Objective: archived, excluded from the active Objectives list.
	archived := unwrap(f.svc.CreateObjective(ctx, owner, "Archived", 8))(t)
	check(t, f.svc.SetObjectiveClosed(ctx, owner, archived.ID, true))

	view := unwrap(f.svc.GoalsView(ctx))(t)

	for _, op := range view.Objectives {
		if op.Objective.ID == archived.ID {
			t.Fatal("archived objective listed among active Objectives")
		}
	}

	emptyOP, ok := findObjective(view, empty.ID)
	if !ok || emptyOP.Status != domain.ObjectiveNext {
		t.Fatalf("empty objective status = %+v, want next", emptyOP)
	}
	inProgressOP, ok := findObjective(view, f.kr.ObjectiveID)
	if !ok || inProgressOP.Status != domain.ObjectiveInProgress {
		t.Fatalf("objective with open dossier status = %+v, want in_progress", inProgressOP)
	}
	idleOP, ok := findObjective(view, idle.ID)
	if !ok || idleOP.Status != domain.ObjectiveNext {
		t.Fatalf("idle objective status = %+v, want next", idleOP)
	}
	doneOP, ok := findObjective(view, doneObj.ID)
	if !ok || doneOP.Status != domain.ObjectiveDone {
		t.Fatalf("done objective status = %+v, want done", doneOP)
	}
	archivedOP, ok := findObjective(view, archived.ID)
	if !ok || archivedOP.Status != domain.ObjectiveArchived {
		t.Fatalf("archived objective status = %+v, want archived", archivedOP)
	}

	// The achieved Key Result stays visible, marked achieved with its close date.
	krp, ok := findKeyResult(view, doneKR.ID)
	if !ok {
		t.Fatal("achieved key result hidden from its objective")
	}
	if !krp.KeyResult.Closed || krp.KeyResult.ClosedAt == nil {
		t.Fatalf("achieved key result missing closed/closed_at: %+v", krp.KeyResult)
	}
}

func TestKRCloseAllowedWhenRemainingTerminal(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	confirmed := f.deliver(f.create())
	unwrap(f.svc.RecordVerdict(ctx, owner, verdict(confirmed, "approve-1", domain.DecisionApprove)))(t)
	cancelled := f.create()
	f.steer(cancelled, domain.SteerCancel, domain.SteerPayload{})

	// Remaining dossiers are confirmed/cancelled only: close is allowed (the rule change).
	check(t, f.svc.SetKeyResultClosed(ctx, owner, f.kr.ID, true, ""))
	krp, ok := findKeyResult(unwrap(f.svc.GoalsView(ctx))(t), f.kr.ID)
	if !ok || !krp.KeyResult.Closed || krp.KeyResult.ClosedAt == nil {
		t.Fatalf("key result not recorded as achieved: %+v", krp.KeyResult)
	}

	// Reopening clears the achieved date.
	check(t, f.svc.SetKeyResultClosed(ctx, owner, f.kr.ID, false, ""))
	krp, ok = findKeyResult(unwrap(f.svc.GoalsView(ctx))(t), f.kr.ID)
	if !ok || krp.KeyResult.Closed || krp.KeyResult.ClosedAt != nil {
		t.Fatalf("reopened key result still marked achieved: %+v", krp.KeyResult)
	}

	// An open dossier under the key result blocks closing.
	open := f.create()
	err := f.svc.SetKeyResultClosed(ctx, owner, f.kr.ID, true, "")
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("close with open dossier %s = %v, want invalid", open.Handle.Handle, err)
	}
}

func TestObjectiveRenumberKeepsOldHandlesAsAliases(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create() // f's KR's first dossier

	// Higher priority than f's objective: after renumber it takes O1, pushing f's objective to O2.
	second := unwrap(f.svc.CreateObjective(ctx, owner, "Second", 1))(t)
	kr2 := unwrap(f.svc.CreateKeyResult(ctx, owner, second.ID, "Second result"))(t)

	archived := unwrap(f.svc.CreateObjective(ctx, owner, "Archive me", 3))(t)
	check(t, f.svc.SetObjectiveClosed(ctx, owner, archived.ID, true))

	// Only a human may renumber.
	if err := f.svc.RenumberObjectives(ctx, domain.Principal{ID: "run-1", Kind: domain.PrincipalRun}); err == nil {
		t.Fatal("non-human renumber accepted")
	}
	check(t, f.svc.RenumberObjectives(ctx, owner))

	view := unwrap(f.svc.GoalsView(ctx))(t)
	secondOP, ok := findObjective(view, second.ID)
	if !ok || secondOP.Objective.Handle.Handle != "O1" {
		t.Fatalf("higher-priority objective = %+v, want O1", secondOP.Objective)
	}
	firstOP, ok := findObjective(view, f.kr.ObjectiveID)
	if !ok || firstOP.Objective.Handle.Handle != "O2" {
		t.Fatalf("lower-priority objective = %+v, want O2", firstOP.Objective)
	}
	archivedOP, ok := findObjective(view, archived.ID)
	if !ok || archivedOP.Objective.Handle.Handle != "A1" {
		t.Fatalf("archived objective = %+v, want A1", archivedOP.Objective)
	}

	// Cascaded Key Result and dossier handles follow their Objective's new handle; ordinals unchanged.
	krp, ok := findKeyResult(view, f.kr.ID)
	if !ok || krp.KeyResult.Handle.Handle != "O2.KR1" || krp.KeyResult.Ordinal != 1 {
		t.Fatalf("key result handle = %+v, want O2.KR1 ordinal 1", krp.KeyResult)
	}
	kr2p, ok := findKeyResult(view, kr2.ID)
	if !ok || kr2p.KeyResult.Handle.Handle != "O1.KR1" {
		t.Fatalf("moved objective's key result handle = %+v, want O1.KR1", kr2p.KeyResult)
	}
	moved := f.dossier(d.ID)
	equal(t, "dossier handle follows its objective's new number", moved.Handle.Handle, "O2.KR1.W1")

	// Every previous handle still resolves as a former handle.
	want := []domain.FormerHandle{
		{Handle: "O1", Kind: domain.EntityObjective, ID: f.kr.ObjectiveID, Ordinal: 1},
		{Handle: "O1.KR1", Kind: domain.EntityKeyResult, ID: f.kr.ID, ParentID: f.kr.ObjectiveID, Ordinal: f.kr.Ordinal},
		{Handle: "O1.KR1.W1", Kind: domain.EntityDossier, ID: d.ID, ParentID: f.kr.ID, Ordinal: 1},
		{Handle: "O2", Kind: domain.EntityObjective, ID: second.ID, Ordinal: second.Ordinal},
		{Handle: "O2.KR1", Kind: domain.EntityKeyResult, ID: kr2.ID, ParentID: second.ID, Ordinal: kr2.Ordinal},
	}
	for _, w := range want {
		if !slicesHas(view.FormerHandles, w) {
			t.Fatalf("former handle missing: %+v in %+v", w, view.FormerHandles)
		}
	}
	foundArchivedFormer := false
	for _, fh := range view.FormerHandles {
		if fh.Kind == domain.EntityObjective && fh.ID == archived.ID && fh.Handle != "A1" {
			foundArchivedFormer = true
		}
	}
	if !foundArchivedFormer {
		t.Fatalf("archived objective's pre-renumber handle not recorded: %+v", view.FormerHandles)
	}
}
