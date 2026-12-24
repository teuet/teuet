package store

import (
	"context"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestVerifyAuditChainReportsHighWaterMark pins the replay `teuet ledger verify` relies on: a
// healthy ledger's outbox cursors and per-dossier revisions pass, and the reported high-water
// mark is the greatest outbox cursor written.
func TestVerifyAuditChainReportsHighWaterMark(t *testing.T) {
	onBothStores(t, testVerifyAuditChainReportsHighWaterMark)
}

func testVerifyAuditChainReportsHighWaterMark(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	ledger := open()

	d := makeDossier("dossier-1")
	must(t, ledger.Update(ctx, func(tx Tx) error {
		o := domain.Objective{ID: "o-1", Title: "Objective", CreatedBy: testActor, CreatedAt: testTime, Handle: domain.NewHandle("", "O", 1)}
		must(t, tx.InsertObjective(ctx, o, event("ev-o", domain.EventOKREntered, domain.EntityObjective, o.ID)))
		kr := domain.KeyResult{ID: "kr-1", ObjectiveID: "o-1", Title: "Result", CreatedBy: testActor, CreatedAt: testTime, Handle: domain.NewHandle("O1", "KR", 1)}
		must(t, tx.InsertKeyResult(ctx, kr, event("ev-kr", domain.EventOKREntered, domain.EntityKeyResult, kr.ID)))
		return tx.InsertDossier(ctx, d, dossierEvent("ev-1", domain.EventDossierCreated, d))
	}))
	next := d
	next.Rev = 2
	must(t, ledger.Update(ctx, func(tx Tx) error {
		return tx.UpdateDossier(ctx, d.Rev, next, dossierEvent("ev-2", domain.EventDossierSteered, next))
	}))

	var report AuditChainReport
	must(t, ledger.View(ctx, func(r Reader) error {
		var err error
		report, err = VerifyAuditChain(ctx, r)
		return err
	}))
	if report.HighWaterMark != 4 {
		t.Fatalf("got high-water mark %d, want 4", report.HighWaterMark)
	}
}

// TestVerifyAuditChainDetectsNonContiguousRevision pins the per-dossier invariant: a dossier
// revision that skips ahead (rather than advancing by exactly one) is reported, not silently
// accepted.
func TestVerifyAuditChainDetectsNonContiguousRevision(t *testing.T) {
	ctx := t.Context()
	fakeReader := skippingRevisionReader{dossierID: "dossier-1"}
	_, err := VerifyAuditChain(ctx, fakeReader)
	if err == nil {
		t.Fatal("expected a non-contiguous dossier revision to be rejected")
	}
}

// skippingRevisionReader wraps nothing (every Reader method but Audit panics if called): it
// exists only to feed VerifyAuditChain a synthetic, invariant-breaking audit log without a real
// ledger round-trip.
type skippingRevisionReader struct {
	Reader
	dossierID domain.ID
}

func (f skippingRevisionReader) Audit(context.Context, AuditFilter) ([]domain.AuditRow, error) {
	rev1, rev3 := domain.Revision(1), domain.Revision(3)
	return []domain.AuditRow{
		{EventID: "ev-1", DossierID: &f.dossierID, DossierRev: &rev1},
		{EventID: "ev-2", DossierID: &f.dossierID, DossierRev: &rev3},
	}, nil
}

func (f skippingRevisionReader) Outbox(context.Context, int64, int) ([]domain.OutboxRow, error) {
	return nil, nil
}
