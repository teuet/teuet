package store

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestKeyResultMoveRehomesHandlesAndNeverReissuesOrdinals(t *testing.T) {
	onBothStores(t, testKeyResultMoveRehomesHandlesAndNeverReissuesOrdinals)
}

func testKeyResultMoveRehomesHandlesAndNeverReissuesOrdinals(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d := makeDossier("d-1")
	d.Ordinal, d.Handle = 1, domain.NewHandle("O1.KR1", "W", 1)
	must(t, db.Update(ctx, func(tx Tx) error {
		for i, id := range []domain.ID{"o-1", "o-2"} {
			o := domain.Objective{ID: id, Title: "Objective", CreatedBy: testActor, CreatedAt: testTime, Handle: domain.NewHandle("", "O", i+1)}
			must(t, tx.InsertObjective(ctx, o, event("ev-"+id, domain.EventOKREntered, domain.EntityObjective, id)))
		}
		kr := domain.KeyResult{ID: "kr-1", ObjectiveID: "o-1", Title: "Result", CreatedBy: testActor, CreatedAt: testTime, Handle: domain.NewHandle("O1", "KR", 1)}
		must(t, tx.InsertKeyResult(ctx, kr, event("ev-kr", domain.EventOKREntered, domain.EntityKeyResult, kr.ID)))
		return tx.InsertDossier(ctx, d, dossierEvent("ev-d", domain.EventDossierCreated, d))
	}))

	plan := &domain.Expected{Points: []domain.ExpectedPoint{{On: "2030-01-01"}, {On: "2030-02-01", Value: 2.5}},
		Setting: domain.Setting{By: testActor, At: testTime}}
	must(t, db.Update(ctx, func(tx Tx) error {
		kr, err := tx.KeyResult(ctx, "kr-1")
		must(t, err)
		kr.ObjectiveID, kr.Ordinal, kr.Handle, kr.Recheck = "o-2", 1, domain.NewHandle("O2", "KR", 1), "25"
		kr.StartsOn, kr.Expected = "2030-01-01", plan
		return tx.SetKeyResult(ctx, kr, event("ev-move", domain.EventOKRMoved, domain.EntityKeyResult, kr.ID))
	}))

	kr := readValue(t, db, func(r Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, "kr-1") })
	equal(t, kr.Recheck, "25")
	equal(t, kr.StartsOn, "2030-01-01")
	equal(t, kr.Expected, plan)
	must(t, db.Update(ctx, func(tx Tx) error {
		o, err := tx.Objective(ctx, "o-1")
		must(t, err)
		equal(t, o.Expected, (*domain.Expected)(nil)) // a goal without a plan reads as without one
		o.StartsOn, o.Expected = "2030-01-01", plan
		return tx.SetObjective(ctx, o, event("ev-plan", domain.EventOKREdited, domain.EntityObjective, o.ID))
	}))
	o := readValue(t, db, func(r Reader) (domain.Objective, error) { return r.Objective(ctx, "o-1") })
	equal(t, o.StartsOn, "2030-01-01")
	equal(t, o.Expected, plan)
	got := readValue(t, db, func(r Reader) (domain.Dossier, error) { return r.Dossier(ctx, "d-1") })
	equal(t, got.Handle.Handle, "O2.KR1.W1")
	former := readValue(t, db, func(r Reader) ([]domain.FormerHandle, error) { return r.FormerHandles(ctx) })
	equal(t, former, []domain.FormerHandle{
		{Handle: "O1.KR1", Kind: domain.EntityKeyResult, ID: "kr-1", ParentID: "o-1", Ordinal: 1},
		{Handle: "O1.KR1.W1", Kind: domain.EntityDossier, ID: "d-1", ParentID: "kr-1", Ordinal: 1},
	})
	must(t, db.Update(ctx, func(tx Tx) error {
		krN, err := tx.NextOrdinal(ctx, domain.EntityKeyResult, "o-1")
		must(t, err)
		equal(t, krN, 2) // the vacated O1.KR1 stays taken
		dN, err := tx.NextOrdinal(ctx, domain.EntityDossier, "kr-1")
		must(t, err)
		equal(t, dN, 2)
		return nil
	}))
}

func TestPrunedObjectiveDoesNotReuseHandle(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		ctx := t.Context()
		db := open()
		add := func(id domain.ID, want int) {
			t.Helper()
			must(t, db.Update(ctx, func(tx Tx) error {
				n, err := tx.NextOrdinal(ctx, domain.EntityObjective, "")
				must(t, err)
				equal(t, n, want)
				o := domain.Objective{ID: id, Title: string(id), CreatedBy: testActor, CreatedAt: testTime,
					Handle: domain.NewHandle("", "O", n), Closed: true}
				return tx.InsertObjective(ctx, o, event(id+"-added", domain.EventOKREntered, domain.EntityObjective, id))
			}))
		}
		prune := func(id domain.ID) {
			t.Helper()
			must(t, db.Update(ctx, func(tx Tx) error {
				return tx.DeleteObjective(ctx, id, event(id+"-pruned", domain.EventOKRPruned, domain.EntityObjective, id))
			}))
		}
		add("first", 1)
		add("second", 2)
		prune("first")
		add("third", 3)
		prune("third")
		add("fourth", 4)
	})
}
