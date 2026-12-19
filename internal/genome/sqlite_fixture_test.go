package genome

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type seqIDs struct {
	prefix string
	next   int
}

func (g *seqIDs) NewID() domain.ID {
	g.next++
	if g.prefix == "" {
		return domain.ID(fmt.Sprintf("id-%04d", g.next))
	}
	return domain.ID(fmt.Sprintf("%s-%04d", g.prefix, g.next))
}

func openGenomeLedger(t *testing.T, path string) store.Database {
	t.Helper()
	db, err := store.OpenSQLite(t.Context(), path)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, db.Close()) })
	return db
}

func withGenomeTx(t *testing.T, run func(context.Context, store.Tx)) {
	t.Helper()
	ctx := t.Context()
	db := openGenomeLedger(t, filepath.Join(t.TempDir(), "ledger.db"))
	requireNoError(t, db.Update(ctx, func(tx store.Tx) error {
		run(ctx, tx)
		return nil
	}))
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixtureEvent(kind domain.EventKind, entity domain.EntityKind, id domain.ID, at time.Time) domain.AuditRow {
	return domain.AuditRow{EventID: domain.ID(kind) + "/" + id, Kind: kind, EntityKind: entity, EntityID: id, Actor: humanActor, At: at}
}

func seedKeyResult(t *testing.T, tx store.Tx, now time.Time) domain.ID {
	t.Helper()
	ctx := t.Context()
	obj := domain.Objective{ID: "objective", Title: "Objective", CreatedBy: humanActor, CreatedAt: now}
	kr := domain.KeyResult{ID: "kr", ObjectiveID: obj.ID, Title: "Key result", CreatedBy: humanActor, CreatedAt: now}
	requireNoError(t, tx.InsertObjective(ctx, obj, fixtureEvent(domain.EventOKREntered, domain.EntityObjective, obj.ID, now)))
	requireNoError(t, tx.InsertKeyResult(ctx, kr, fixtureEvent(domain.EventOKREntered, domain.EntityKeyResult, kr.ID, now)))
	return kr.ID
}

func seedConfirmedDossierEvidence(t *testing.T, tx store.Tx, now time.Time) domain.Hash {
	t.Helper()
	artifact := domain.Artifact{
		SHA256: domain.Hash(strings.Repeat("a", 64)), Type: domain.ArtifactAcceptanceReceipt,
		SchemaVer: 1, CASRef: "receipt", RetentionClass: "default", SecretScan: domain.ScanClean,
	}
	requireNoError(t, tx.InsertArtifact(t.Context(), artifact, fixtureEvent(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(artifact.SHA256), now)))
	return artifact.SHA256
}

func genomeDossier(id, krID domain.ID, created time.Time) domain.Dossier {
	return domain.Dossier{
		ID: id, KRID: krID, Owner: humanActor.ID, Rev: 1,
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Confirm work"}, SHA256: domain.Hash(strings.Repeat("b", 64))},
		Weight: domain.WeightLight, State: domain.DossierOpen, WaitingOn: domain.WaitNone, PolicyPackVer: "policy-v1",
		CreatedBy: humanActor, CreatedAt: created, LastEventAt: created,
	}
}

func insertGenomeDossier(t *testing.T, tx store.Tx, d domain.Dossier) {
	t.Helper()
	e := fixtureEvent(domain.EventDossierCreated, domain.EntityDossier, d.ID, d.LastEventAt)
	e.DossierID, e.DossierRev = &d.ID, &d.Rev
	requireNoError(t, tx.InsertDossier(t.Context(), d, e))
}
