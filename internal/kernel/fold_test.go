package kernel

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestFoldMovesRetryUnderParent covers the owner design point: fold a duplicate retry item
// (cancel + re-file) under the dossier it retried, as one work item in the tree with one
// earlier attempt instead of two rows (SPEC §2.6).
func TestFoldMovesRetryUnderParent(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	child := f.create()
	parent := f.create()
	// Seed the attempt the earlier (local, non-fleet) run would have recorded: the fold itself,
	// not how an attempt gets recorded, is what this test covers.
	child.Attempts = []domain.Attempt{{AttemptNo: 1, IntentRev: child.Intent.Rev,
		Approach:     "Approach:\nChanged: the retry of the child",
		Verification: domain.Verification{Result: domain.VerificationPass, EvidenceRefs: []string{}}}}
	f.db.tx.dossiers[child.ID] = child
	f.steer(child, domain.SteerCancel, domain.SteerPayload{})
	child = f.dossier(child.ID) // cancelled, with its attempt intact

	folded := unwrap(f.svc.FoldDossier(ctx, owner, child.ID, child.Rev, parent.ID))(t)
	if folded.FoldedInto == nil || *folded.FoldedInto != parent.ID {
		t.Fatalf("folded_into = %v, want %v", folded.FoldedInto, parent.ID)
	}

	t.Run("audit row present", func(t *testing.T) {
		rows := unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &child.ID, Kinds: []domain.EventKind{domain.EventDossierFolded}}))(t)
		if len(rows) != 1 || rows[0].EntityID != child.ID || rows[0].Actor != owner {
			t.Fatalf("fold audit rows = %+v", rows)
		}
	})

	t.Run("alias resolves", func(t *testing.T) {
		goals := unwrap(f.svc.GoalsView(ctx))(t)
		i := slices.IndexFunc(goals.FormerHandles, func(h domain.FormerHandle) bool { return h.Handle == child.Handle.Handle })
		if i < 0 {
			t.Fatalf("former handles = %+v, want an entry for %s", goals.FormerHandles, child.Handle.Handle)
		}
		if goals.FormerHandles[i].ID != parent.ID {
			t.Fatalf("alias %s resolves to %v, want parent %v", child.Handle.Handle, goals.FormerHandles[i].ID, parent.ID)
		}
		// The folded child never renders its own row in the dependency graph.
		if slices.ContainsFunc(goals.DAG, func(n domain.DAGNode) bool { return n.DossierID == child.ID }) {
			t.Fatalf("folded child %s still appears as its own DAG row", child.Handle.Handle)
		}
	})

	t.Run("counts merge into the parent", func(t *testing.T) {
		view := unwrap(f.svc.DossierView(ctx, parent.ID))(t)
		if len(view.Attempts) != 1 {
			t.Fatalf("parent attempts = %+v, want the child's one folded attempt", view.Attempts)
		}
		if view.Attempts[0].FoldedFrom != child.Handle.Handle {
			t.Fatalf("folded attempt folded_from = %q, want %q", view.Attempts[0].FoldedFrom, child.Handle.Handle)
		}
		if view.Change != nil {
			t.Fatalf("change of the parent = %+v, want nothing the child reported", view.Change)
		}
	})

	t.Run("board accounts for the folded number", func(t *testing.T) {
		board := unwrap(f.svc.BoardView(ctx, owner.ID))(t)
		kr := board.Lanes[0].KeyResults[0]
		if !slices.Equal(kr.FoldedHandles, []string{"W1"}) || kr.MissingNumbers != 0 || kr.Tree.Cancelled != 0 {
			t.Fatalf("board numbering: folded %v, missing %d, cancelled %d", kr.FoldedHandles, kr.MissingNumbers, kr.Tree.Cancelled)
		}
	})

	t.Run("refuses a non-terminal child", func(t *testing.T) {
		open := f.create()
		if _, err := f.svc.FoldDossier(ctx, owner, open.ID, open.Rev, parent.ID); err == nil {
			t.Fatal("folding an open dossier should be refused")
		}
	})

	t.Run("refuses a different Key Result", func(t *testing.T) {
		otherKR := unwrap(f.svc.CreateKeyResult(ctx, owner, f.kr.ObjectiveID, "Other result"))(t)
		other := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
			KRID: otherKR.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Different KR"},
		}))(t)
		f.steer(other, domain.SteerCancel, domain.SteerPayload{})
		other = f.dossier(other.ID)
		if _, err := f.svc.FoldDossier(ctx, owner, other.ID, other.Rev, parent.ID); err == nil {
			t.Fatal("folding across Key Results should be refused")
		}
	})
}

func TestFoldedAttemptsCarryTheirRuns(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	child := f.create()
	childRun := f.start(child, domain.RunWorker)
	unwrap(f.svc.RecordReceipt(ctx, actorFor(childRun), RunReceipt{
		RunID: childRun.ID, LeaseEpoch: childRun.LeaseEpoch, Outcome: domain.RunFailed,
		Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured),
	}))(t)
	child = f.dossier(child.ID)
	f.steer(child, domain.SteerCancel, domain.SteerPayload{})
	child = f.dossier(child.ID)

	parent := f.create()
	unwrap(f.svc.FoldDossier(ctx, owner, child.ID, child.Rev, parent.ID))(t)
	// The parent itself has not started, and its row on the board says so.
	work := stageOnBoard(t, f.svc, parent.ID, domain.StageWork)
	if work.Attempts != 0 || work.Status != domain.PipelinePending || work.RunID != "" || work.Worker != nil {
		t.Fatalf("work stage of the parent = %+v, want nothing of the folded run", work)
	}
	parent = f.deliver(parent)

	view := unwrap(f.svc.DossierView(ctx, parent.ID))(t)
	inRuns := func(id domain.ID) bool {
		return slices.ContainsFunc(view.Runs, func(r domain.Run) bool { return r.ID == id })
	}
	inFolded := func(id domain.ID) bool {
		return slices.ContainsFunc(view.FoldedRuns, func(r domain.Run) bool { return r.ID == id })
	}
	if !inFolded(childRun.ID) {
		t.Fatalf("folded run %s missing from folded_runs: %+v", childRun.ID, view.FoldedRuns)
	}
	if inRuns(childRun.ID) {
		t.Fatalf("folded run %s leaked into runs: %+v", childRun.ID, view.Runs)
	}
	for _, a := range view.Attempts {
		if len(a.RunIDs) == 0 {
			t.Fatalf("attempt %d has no run_ids: %+v", a.AttemptNo, a)
		}
		for _, rid := range a.RunIDs {
			if !inRuns(rid) && !inFolded(rid) {
				t.Fatalf("attempt %d run %s not found in runs or folded_runs", a.AttemptNo, rid)
			}
		}
	}
}

func TestFoldOfRetryRetainsEarlierAttemptsAndRuns(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	first, second, third := f.create(), f.create(), f.create()
	var wantRuns []domain.ID
	var wantHandles []string
	for _, pair := range [][2]domain.Dossier{{first, second}, {second, third}} {
		child, parent := pair[0], pair[1]
		run := f.start(child, domain.RunWorker)
		unwrap(f.svc.RecordReceipt(ctx, actorFor(run), workReceipt(t, child, run, "retry delivery")))(t)
		f.steer(f.dossier(child.ID), domain.SteerCancel, domain.SteerPayload{})
		child = f.dossier(child.ID)
		unwrap(f.svc.FoldDossier(ctx, owner, child.ID, child.Rev, parent.ID))(t)
		wantRuns = append(wantRuns, run.ID)
		wantHandles = append(wantHandles, child.Handle.Handle)

		view := unwrap(f.svc.DossierView(ctx, parent.ID))(t)
		var runs []domain.ID
		for _, run := range view.FoldedRuns {
			runs = append(runs, run.ID)
		}
		var handles []string
		for _, attempt := range view.Attempts {
			handles = append(handles, attempt.FoldedFrom)
		}
		if !slices.Equal(runs, wantRuns) || !slices.Equal(handles, wantHandles) {
			t.Fatalf("folded runs and handles = %v, %v, want %v, %v", runs, handles, wantRuns, wantHandles)
		}
	}
}
