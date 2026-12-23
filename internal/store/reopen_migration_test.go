package store

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestBlindSampleWronglyJudgedAndReopenRoundTrip verifies migration 202612232310 and dossier reopen
// state transitions across both SQLite and Postgres dialects.
func TestBlindSampleWronglyJudgedAndReopenRoundTrip(t *testing.T) {
	testLedgerDialects(t, testBlindSampleWronglyJudgedAndReopenRoundTrip)
}

func testBlindSampleWronglyJudgedAndReopenRoundTrip(t *testing.T, open func() TeamDatabase) {
	ctx := t.Context()
	db := open()
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	cat := domain.AuditIntentDeviation
	reviewer := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	basis := domain.ConfirmHuman

	obj := domain.Objective{
		ID: "obj-reopen", Title: "Reopen objective", Priority: 1,
		CreatedBy: reviewer, CreatedAt: now,
	}
	kr := domain.KeyResult{
		ID: "kr-reopen", ObjectiveID: obj.ID, Title: "Reopen KR",
		CreatedBy: reviewer, CreatedAt: now,
	}
	art := domain.Artifact{
		SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Type:   domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas/a", Size: 10,
		RetentionClass: "standard", SecretScan: domain.ScanClean,
	}
	d := domain.Dossier{
		ID: "d-reopen", Rev: 1, KRID: kr.ID, Owner: "alice",
		Intent: domain.Intent{
			Rev: 1, Goal: "Fix bug", Acceptance: []domain.Check{},
			SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
		RepoTargets: []domain.RepoTarget{},
		State:       domain.DossierConfirmed, WaitingOn: domain.WaitNone,
		Attempts: []domain.Attempt{}, PolicyPackVer: "policy-v1",
		Delivery:    &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: 1, DeliveredAt: now},
		ConfirmedAt: &now, ConfirmBasis: &basis,
		CreatedBy: reviewer, CreatedAt: now, LastEventAt: now,
		DependsOn: []domain.ID{}, Tags: []string{},
	}
	sample := domain.BlindSample{
		ID: "bs-reopen", WeekKey: "2026-W22", DossierID: d.ID,
		State: domain.BlindSampleMissedDrift, MissedCategory: &cat,
		Notes: "wrong result", EvidenceRefs: []string{"file.go:10"},
		Reviewer: &reviewer, SelectedAt: now, ReviewedAt: &later,
	}

	must(t, db.Update(ctx, func(tx Tx) error {
		if err := tx.InsertObjective(ctx, obj, event("ev-obj", domain.EventOKREntered, domain.EntityObjective, obj.ID)); err != nil {
			return err
		}
		if err := tx.InsertKeyResult(ctx, kr, event("ev-kr", domain.EventOKREntered, domain.EntityKeyResult, kr.ID)); err != nil {
			return err
		}
		if err := tx.InsertArtifact(ctx, art, event("ev-art", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256))); err != nil {
			return err
		}
		dev := event("ev-d", domain.EventDossierCreated, domain.EntityDossier, d.ID)
		dev.DossierID, dev.DossierRev = &d.ID, &d.Rev
		if err := tx.InsertDossier(ctx, d, dev); err != nil {
			return err
		}
		return tx.InsertBlindSample(ctx, sample, event("ev-bs", domain.EventBlindSampleSelected, domain.EntityBlindSample, sample.ID))
	}))

	// Reopen dossier to running on rev 2, then mark blind sample wrongly_judged.
	reopened := d
	reopened.Rev = 2
	reopened.Intent.Rev = 2
	reopened.State = domain.DossierRunning
	reopened.ConfirmedAt = nil
	reopened.ConfirmBasis = nil
	reopened.LastEventAt = later

	wrongly := sample
	wrongly.State = domain.BlindSampleWronglyJudged

	must(t, db.Update(ctx, func(tx Tx) error {
		ev := event("ev-reopen", domain.EventDossierReopened, domain.EntityDossier, d.ID)
		ev.DossierID = &d.ID
		ev.DossierRev = &reopened.Rev
		if err := tx.UpdateDossier(ctx, d.Rev, reopened, ev); err != nil {
			return err
		}
		bsEv := event("ev-bs-wrong", domain.EventBlindSampleReviewed, domain.EntityBlindSample, sample.ID)
		bsEv.DossierID = &d.ID
		return tx.UpdateBlindSample(ctx, domain.BlindSampleMissedDrift, wrongly, bsEv)
	}))

	// Reopen database handle to verify durability across restart on both SQLite and Postgres.
	reopenedDB := open()
	must(t, reopenedDB.View(ctx, func(r Reader) error {
		gotD, err := r.Dossier(ctx, d.ID)
		if err != nil {
			return err
		}
		if gotD.State != domain.DossierRunning || gotD.Intent.Rev != 2 || gotD.ConfirmedAt != nil {
			t.Fatalf("got dossier = %+v, want running intent rev 2", gotD)
		}
		gotS, err := r.BlindSample(ctx, sample.ID)
		if err != nil {
			return err
		}
		if gotS.State != domain.BlindSampleWronglyJudged {
			t.Fatalf("got blind sample state = %q, want wrongly_judged", gotS.State)
		}
		return nil
	}))
}
