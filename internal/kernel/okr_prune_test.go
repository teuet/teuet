package kernel

import (
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

// TestOKRPruneRemovesOnlyEmptyClosedRecords covers `teuet okr prune` (SPEC §2.6, requirement 1): a
// closed Objective and Key Result that hold no dossier are removed, each with its own audit event
// naming the handle and title (K3); a closed Objective that currently holds a dossier (with an
// open alert naming it — every Ask/finding/alert names a dossier, never a Key Result or Objective
// directly, so "nothing open points at it" is exactly "holds no current dossier"), and an open
// empty Objective, are both left alone. A second run is a no-op.
func TestOKRPruneRemovesOnlyEmptyClosedRecords(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)

	// A: a hollow shell. Never had a dossier. Eligible.
	objA := unwrap(svc.CreateObjective(ctx, owner, "tmp-dup", 1))(t)
	krA := unwrap(svc.CreateKeyResult(ctx, owner, objA.ID, "Never touched"))(t)
	check(t, svc.SetKeyResultClosed(ctx, owner, krA.ID, true, ""))
	check(t, svc.SetObjectiveClosed(ctx, owner, objA.ID, true))

	// B: closed, but its Key Result holds a confirmed dossier that an open alert names. Kept.
	objB := unwrap(svc.CreateObjective(ctx, owner, "Shipped", 2))(t)
	krB := unwrap(svc.CreateKeyResult(ctx, owner, objB.ID, "Has dossier"))(t)
	dB := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: krB.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Deliver"}}))(t)
	worker := testutil.SeedRun(t, db, dB, domain.RunWorker, "node", clock.at)
	unwrap(svc.RecordReceipt(ctx, actorFor(worker), bundleReceipt(t, worker, string(worker.ID))))(t)
	dB = ReviewForTest(t, db, svc, unwrap(svc.Dossier(ctx, dB.ID))(t), clock.at)
	unwrap(svc.RecordVerdict(ctx, owner, verdict(dB, "approve", domain.DecisionApprove)))(t)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		return tx.InsertAlert(ctx, domain.Alert{ID: "alert-1", Kind: domain.AlertZombie, RootCauseKey: "k", Addressee: owner.ID,
			Tier: domain.InboxP1, Message: "stuck", DossierIDs: []domain.ID{dB.ID}, State: domain.AlertOpen, OpenedAt: clock.at},
			domain.AuditRow{EventID: "ev-alert-1", Kind: domain.EventAlertOpened, EntityKind: domain.EntityAlert, EntityID: "alert-1", Actor: l0, At: clock.at})
	}))
	check(t, svc.SetKeyResultClosed(ctx, owner, krB.ID, true, ""))
	check(t, svc.SetObjectiveClosed(ctx, owner, objB.ID, true))

	// C: open and empty. Never closed, so never a candidate.
	objC := unwrap(svc.CreateObjective(ctx, owner, "Still open", 3))(t)

	// Dry run first: lists A's Objective and Key Result, nothing else, and changes nothing.
	plan := unwrap(svc.OKRPrune(ctx, owner, false))(t)
	if plan.Applied {
		t.Fatal("dry run reported Applied")
	}
	assertPruneLists(t, plan, krA.ID, objA.ID)
	check(t, db.View(ctx, func(r store.Reader) error {
		if _, err := r.Objective(ctx, objA.ID); err != nil {
			t.Fatalf("dry run must not remove anything: %v", err)
		}
		return nil
	}))

	// Apply: removes exactly A, with one audit event per record naming its handle and title.
	applied := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	if !applied.Applied {
		t.Fatal("apply run did not report Applied")
	}
	assertPruneLists(t, applied, krA.ID, objA.ID)

	check(t, db.View(ctx, func(r store.Reader) error {
		if _, err := r.Objective(ctx, objA.ID); err != store.ErrNotFound {
			t.Fatalf("objective A survived prune: err=%v", err)
		}
		if _, err := r.KeyResult(ctx, krA.ID); err != store.ErrNotFound {
			t.Fatalf("kr A survived prune: err=%v", err)
		}
		return nil
	}))
	for id, title := range map[domain.ID]string{objA.ID: "tmp-dup", krA.ID: "Never touched"} {
		row := pruneEventFor(t, svc, id)
		equal(t, "pruned event kind", row.Kind, domain.EventOKRPruned)
		foundTitle := false
		for _, ch := range row.Detail.Changes {
			if ch.Field == "title" && string(ch.Before) == `"`+title+`"` {
				foundTitle = true
			}
		}
		if !foundTitle {
			t.Fatalf("pruned event for %s does not carry title %q: %+v", id, title, row.Detail.Changes)
		}
	}

	// Everything else stays: B (holds a dossier an open alert names), C (open).
	for _, id := range []domain.ID{objB.ID, krB.ID, objC.ID} {
		kept := true
		for _, rec := range applied.Removed {
			if rec.ID == id {
				kept = false
			}
		}
		if !kept {
			t.Fatalf("%s should have been kept", id)
		}
	}

	// Idempotent: a second apply run finds nothing left to remove.
	again := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	if len(again.Removed) != 0 {
		t.Fatalf("second run should be a no-op, removed %+v", again.Removed)
	}
}

// TestOKRPruneRemovesClosedShellsWhoseDossiersMovedAway covers the fix-forward (SPEC §2.6): a
// closed Objective/Key Result whose only dossier was long ago moved to a Key Result under the
// current OKRs — the A1..A10 shape — holds zero dossiers today and nothing open (an Ask, finding,
// or alert only ever names a dossier, and none remains here to name) points at it, so it is
// prunable even though a dossier-created/moved audit trail still mentions it. The Key Result that
// took the dossier, and its still-open Objective, are untouched; the removal's audit events carry
// the moved-out dossier's ID so the history of what once lived here survives in the log (K3).
func TestOKRPruneRemovesClosedShellsWhoseDossiersMovedAway(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)

	// Old shell: one Key Result held one dossier, which was moved to the current OKRs before the
	// shell closed. The shell now holds zero dossiers.
	objOld := unwrap(svc.CreateObjective(ctx, owner, "P1: referable handles", 1))(t)
	krOld := unwrap(svc.CreateKeyResult(ctx, owner, objOld.ID, "Legacy slice"))(t)

	// Current OKRs: open, and the destination of the rehomed dossier.
	objCurrent := unwrap(svc.CreateObjective(ctx, owner, "Current", 2))(t)
	krCurrent := unwrap(svc.CreateKeyResult(ctx, owner, objCurrent.ID, "Current work"))(t)

	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: krOld.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Rehome me"}}))(t)
	d = unwrap(svc.MoveDossier(ctx, owner, d.ID, d.Rev, krCurrent.ID))(t)

	check(t, svc.SetKeyResultClosed(ctx, owner, krOld.ID, true, ""))
	check(t, svc.SetObjectiveClosed(ctx, owner, objOld.ID, true))

	applied := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	if !applied.Applied {
		t.Fatal("apply run did not report Applied")
	}
	assertPruneLists(t, applied, krOld.ID, objOld.ID)

	check(t, db.View(ctx, func(r store.Reader) error {
		if _, err := r.Objective(ctx, objOld.ID); err != store.ErrNotFound {
			t.Fatalf("old objective survived prune: err=%v", err)
		}
		if _, err := r.KeyResult(ctx, krOld.ID); err != store.ErrNotFound {
			t.Fatalf("old kr survived prune: err=%v", err)
		}
		// The current Objective, Key Result, and the dossier itself are untouched.
		if _, err := r.Objective(ctx, objCurrent.ID); err != nil {
			t.Fatalf("current objective: %v", err)
		}
		kr, err := r.KeyResult(ctx, krCurrent.ID)
		if err != nil {
			t.Fatalf("current kr: %v", err)
		}
		equal(t, "current kr closed", kr.Closed, false)
		got, err := r.Dossier(ctx, d.ID)
		if err != nil {
			t.Fatalf("dossier: %v", err)
		}
		equal(t, "dossier kr", got.KRID, krCurrent.ID)
		return nil
	}))

	// Every removal's audit event carries the moved-out dossier's ID.
	for _, id := range []domain.ID{objOld.ID, krOld.ID} {
		row := pruneEventFor(t, svc, id)
		if !slices.Contains(row.Detail.RelatedIDs, d.ID) {
			t.Fatalf("pruned event for %s does not carry moved dossier %s: %+v", id, d.ID, row.Detail.RelatedIDs)
		}
	}
	for _, rec := range applied.Removed {
		if !slices.Contains(rec.MovedDossierIDs, d.ID) {
			t.Fatalf("removed record %+v does not report moved dossier %s", rec, d.ID)
		}
	}

	// Idempotent: a second run finds nothing left to remove.
	again := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	if len(again.Removed) != 0 {
		t.Fatalf("second run should be a no-op, removed %+v", again.Removed)
	}
}

// TestOKRPruneRemovesShellWithOnlyCancelledDossiers covers the fix-forward (SPEC §2.6): a closed
// Key Result whose dossiers are all cancelled — nothing open, no confirmed or delivered dossier
// among them — is prunable together with those cancelled dossiers and their dependent rows (here,
// one dossier's run); the removal's audit event for the Key Result carries the removed dossiers'
// IDs and titles alongside its own handle and title (K3), and each removed dossier gets its own
// paired removal event too.
func TestOKRPruneRemovesShellWithOnlyCancelledDossiers(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)

	obj := unwrap(svc.CreateObjective(ctx, owner, "Archived shell", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, obj.ID, "Only cancelled work"))(t)

	// d1 got as far as a run before it was abandoned; cancelling it revokes that run but leaves
	// the run row behind, a dependent row the prune must also clean up.
	d1 := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "First attempt"}}))(t)
	testutil.SeedRun(t, db, d1, domain.RunWorker, "node", clock.at)
	d1 = unwrap(svc.Dossier(ctx, d1.ID))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{DossierID: d1.ID, BaseRev: &d1.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel, Payload: domain.SteerPayload{}}))(t)
	d1 = unwrap(svc.Dossier(ctx, d1.ID))(t)

	// d2 was cancelled before any work started.
	d2 := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Second attempt"}}))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{DossierID: d2.ID, BaseRev: &d2.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel, Payload: domain.SteerPayload{}}))(t)
	d2 = unwrap(svc.Dossier(ctx, d2.ID))(t)

	equal(t, "d1 state", d1.State, domain.DossierCancelled)
	equal(t, "d2 state", d2.State, domain.DossierCancelled)

	check(t, svc.SetKeyResultClosed(ctx, owner, kr.ID, true, ""))
	check(t, svc.SetObjectiveClosed(ctx, owner, obj.ID, true))

	// Dry run: lists the KR and Objective, and the KR's record names both cancelled dossiers.
	plan := unwrap(svc.OKRPrune(ctx, owner, false))(t)
	if plan.Applied {
		t.Fatal("dry run reported Applied")
	}
	assertPruneLists(t, plan, kr.ID, obj.ID)
	wantRemoved := map[domain.ID]string{d1.ID: d1.DisplayTitle(), d2.ID: d2.DisplayTitle()}
	gotRemoved := map[domain.ID]string{}
	for _, rd := range pruneRecordFor(t, plan, kr.ID).RemovedDossiers {
		gotRemoved[rd.ID] = rd.Title
	}
	if !maps.Equal(wantRemoved, gotRemoved) {
		t.Fatalf("removed dossiers = %+v, want %+v", gotRemoved, wantRemoved)
	}

	applied := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	if !applied.Applied {
		t.Fatal("apply run did not report Applied")
	}
	assertPruneLists(t, applied, kr.ID, obj.ID)

	check(t, db.View(ctx, func(r store.Reader) error {
		if _, err := r.Objective(ctx, obj.ID); err != store.ErrNotFound {
			t.Fatalf("objective survived prune: err=%v", err)
		}
		if _, err := r.KeyResult(ctx, kr.ID); err != store.ErrNotFound {
			t.Fatalf("kr survived prune: err=%v", err)
		}
		if _, err := r.Dossier(ctx, d1.ID); err != store.ErrNotFound {
			t.Fatalf("d1 survived prune: err=%v", err)
		}
		if _, err := r.Dossier(ctx, d2.ID); err != store.ErrNotFound {
			t.Fatalf("d2 survived prune: err=%v", err)
		}
		runs := unwrap(r.Runs(ctx, &d1.ID))(t)
		if len(runs) != 0 {
			t.Fatalf("d1's run survived prune: %+v", runs)
		}
		return nil
	}))

	// The Key Result's own pruned event names both removed dossiers; each dossier also got its
	// own paired pruned event.
	krEvent := pruneEventFor(t, svc, kr.ID)
	if !slices.Contains(krEvent.Detail.RelatedIDs, d1.ID) || !slices.Contains(krEvent.Detail.RelatedIDs, d2.ID) {
		t.Fatalf("kr pruned event does not name both removed dossiers: %+v", krEvent.Detail.RelatedIDs)
	}
	for _, id := range []domain.ID{d1.ID, d2.ID} {
		row := pruneEventFor(t, svc, id)
		equal(t, "pruned dossier entity kind", row.EntityKind, domain.EntityDossier)
	}

	// Idempotent: a second apply run finds nothing left to remove.
	again := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	if len(again.Removed) != 0 {
		t.Fatalf("second run should be a no-op, removed %+v", again.Removed)
	}
}

// TestOKRPruneKeepsShellWithConfirmedDossier covers the explicit exception (SPEC §2.6): a closed
// Key Result holding a confirmed dossier is never prunable, even though confirmed is a terminal
// state like cancelled and even with no open Ask, finding, or alert naming it.
func TestOKRPruneKeepsShellWithConfirmedDossier(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)

	obj := unwrap(svc.CreateObjective(ctx, owner, "Shipped", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, obj.ID, "Has a confirmed dossier"))(t)
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Deliver"}}))(t)
	worker := testutil.SeedRun(t, db, d, domain.RunWorker, "node", clock.at)
	unwrap(svc.RecordReceipt(ctx, actorFor(worker), bundleReceipt(t, worker, string(worker.ID))))(t)
	d = ReviewForTest(t, db, svc, unwrap(svc.Dossier(ctx, d.ID))(t), clock.at)
	unwrap(svc.RecordVerdict(ctx, owner, verdict(d, "approve-confirmed", domain.DecisionApprove)))(t)
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "dossier state", d.State, domain.DossierConfirmed)

	check(t, svc.SetKeyResultClosed(ctx, owner, kr.ID, true, ""))
	check(t, svc.SetObjectiveClosed(ctx, owner, obj.ID, true))

	report := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	if len(report.Removed) != 0 {
		t.Fatalf("kr with a confirmed dossier should be kept, removed %+v", report.Removed)
	}
	check(t, db.View(ctx, func(r store.Reader) error {
		if _, err := r.KeyResult(ctx, kr.ID); err != nil {
			t.Fatalf("kr should survive prune: %v", err)
		}
		if _, err := r.Dossier(ctx, d.ID); err != nil {
			t.Fatalf("confirmed dossier should survive prune: %v", err)
		}
		return nil
	}))
}

// TestOKRPruneHumanOrL3Only covers the principal restriction: a run principal is forbidden.
func TestOKRPruneHumanOrL3Only(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	runActor := domain.Principal{ID: "run-1", Kind: domain.PrincipalRun}
	if _, err := f.svc.OKRPrune(ctx, runActor, false); err != ErrForbidden {
		t.Fatalf("OKRPrune by a run principal = %v, want ErrForbidden", err)
	}
}

func assertPruneLists(t *testing.T, report domain.OKRPruneReport, krID, objID domain.ID) {
	t.Helper()
	if len(report.Removed) != 2 {
		t.Fatalf("removed = %+v, want exactly 2 records", report.Removed)
	}
	var ids []domain.ID
	for _, rec := range report.Removed {
		ids = append(ids, rec.ID)
	}
	if !slices.Contains(ids, krID) || !slices.Contains(ids, objID) {
		t.Fatalf("removed = %+v, want %s and %s", report.Removed, krID, objID)
	}
}

func pruneRecordFor(t *testing.T, report domain.OKRPruneReport, id domain.ID) domain.OKRPruneRecord {
	t.Helper()
	for _, rec := range report.Removed {
		if rec.ID == id {
			return rec
		}
	}
	t.Fatalf("no removed record for %s in %+v", id, report.Removed)
	return domain.OKRPruneRecord{}
}

func pruneEventFor(t *testing.T, svc Service, entityID domain.ID) domain.AuditRow {
	t.Helper()
	rows := unwrap(svc.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventOKRPruned}}))(t)
	for _, row := range rows {
		if row.EntityID == entityID {
			return row
		}
	}
	t.Fatalf("no okr.pruned event for %s", entityID)
	return domain.AuditRow{}
}

// TestOKRPruneTreatsKRUnderClosedObjectiveAsClosed: archiving an Objective closes its Key Results
// with it, even when their own closed flag was never set (the live A1..A10 shape).
func TestOKRPruneTreatsKRUnderClosedObjectiveAsClosed(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)

	obj := unwrap(svc.CreateObjective(ctx, owner, "Archived", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, obj.ID, "Left open"))(t)
	check(t, svc.SetObjectiveClosed(ctx, owner, obj.ID, true))

	plan := unwrap(svc.OKRPrune(ctx, owner, false))(t)
	assertPruneLists(t, plan, kr.ID, obj.ID)
}

func TestOKRPruneKeepsDependenciesOfSurvivingItems(t *testing.T) {
	ctx := t.Context()
	f := casFixture(t, retentionLedger(t), nil)
	svc := f.svc
	upstream := f.create()
	middleKR := unwrap(svc.CreateKeyResult(ctx, owner, f.kr.ObjectiveID, "Middle result"))(t)
	draft := f.draft(upstream.ID)
	draft.KRID = middleKR.ID
	middle := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	survivingObj := unwrap(svc.CreateObjective(ctx, owner, "Surviving objective", 1))(t)
	survivingKR := unwrap(svc.CreateKeyResult(ctx, owner, survivingObj.ID, "Surviving result"))(t)
	draft = f.draft(middle.ID)
	draft.KRID = survivingKR.ID
	survivor := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	for _, d := range []domain.Dossier{upstream, middle} {
		f.steer(f.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
	}
	check(t, svc.SetObjectiveClosed(ctx, owner, f.kr.ObjectiveID, true))
	preview := unwrap(svc.OKRPrune(ctx, owner, false))(t)
	report := unwrap(svc.OKRPrune(ctx, owner, true))(t)
	for _, d := range []domain.Dossier{upstream, middle} {
		if _, err := svc.Dossier(ctx, d.ID); err != nil {
			t.Fatalf("prune removed %d record(s) and lost dependency %s: %v", len(report.Removed), d.Handle.Handle, err)
		}
	}
	equal(t, "surviving dependency", f.dossier(survivor.ID).DependsOn[0], middle.ID)
	equal(t, "preview removed records", len(preview.Removed), 0)
	equal(t, "apply removed records", len(report.Removed), 0)
	equal(t, "kept goals", len(report.Kept), 3)
	if !reflect.DeepEqual(report.Kept, preview.Kept) {
		t.Fatalf("preview kept %v, apply kept %v", preview.Kept, report.Kept)
	}
	for _, rec := range report.Kept {
		if rec.Reason == "" {
			t.Errorf("missing reason for keeping %s", rec.Handle)
		}
	}

	// Once every dependent is eligible too, the entire set can be pruned together.
	f.steer(f.dossier(survivor.ID), domain.SteerCancel, domain.SteerPayload{})
	check(t, svc.SetObjectiveClosed(ctx, owner, survivingObj.ID, true))
	report = unwrap(svc.OKRPrune(ctx, owner, true))(t)
	equal(t, "all closed goals removed together", len(report.Removed), 5)
	equal(t, "remaining kept goals", len(report.Kept), 0)
}
