package steer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	dossierID     domain.ID = "dossier"
	fixturePolicy           = "test-v1"
)

var testEpoch = time.Date(2026, time.January, 2, 3, 4, 5, 123456000, time.UTC)
var artifactHash = domain.Hash(strings.Repeat("a", 64))

type testIDs struct{ seq atomic.Int64 }

func (ids *testIDs) NewID() domain.ID { return domain.ID(fmt.Sprintf("id-%04d", ids.seq.Add(1))) }

type testLifecycleHook struct {
	apply      func(context.Context, store.Tx, domain.Dossier, domain.Steer) (domain.Dossier, error)
	interrupts *bool
}

func (h testLifecycleHook) ApplySteerEffect(ctx context.Context, tx store.Tx, d domain.Dossier, s domain.Steer) (domain.Dossier, error) {
	return h.apply(ctx, tx, d, s)
}

func (h testLifecycleHook) Interrupts(_ context.Context, _ store.Tx, _ domain.Dossier, _ domain.Steer) (bool, error) {
	return h.interrupts != nil && *h.interrupts, nil
}

type fixture struct {
	path       string
	db         store.Database
	processor  Processor
	lifecycle  Lifecycle
	interrupts bool
}

func newFixture(t *testing.T, state domain.DossierState) *fixture {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	db, err := store.OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})

	objective := domain.Objective{ID: "objective", Title: "Objective", CreatedBy: owner, CreatedAt: testEpoch}
	kr := domain.KeyResult{ID: "kr", ObjectiveID: objective.ID, Title: "Key result", CreatedBy: owner, CreatedAt: testEpoch}
	artifact := domain.Artifact{SHA256: artifactHash, Type: domain.ArtifactCommit, SchemaVer: 1,
		CASRef: "cas:example", Size: 1, RetentionClass: "test", SecretScan: domain.ScanClean}
	dossier := domain.Dossier{
		ID: dossierID, KRID: kr.ID, Owner: owner.ID, Rev: 1,
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "initial goal"}, SHA256: artifactHash},
		State:  state, WaitingOn: domain.WaitNone, PolicyPackVer: fixturePolicy,
		CreatedBy: owner, CreatedAt: testEpoch, LastEventAt: testEpoch,
	}
	if state == domain.DossierParked {
		dossier.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "initial park"}
	}
	if state == domain.DossierDelivered || state == domain.DossierConfirmed {
		dossier.Delivery = &domain.Delivery{ArtifactSHA256: artifactHash, IntentRev: 1, DeliveredAt: testEpoch}
	}
	if state == domain.DossierConfirmed {
		dossier.ConfirmedAt, dossier.ConfirmBasis = &testEpoch, ptr(domain.ConfirmHuman)
	}

	if err := db.Update(ctx, func(tx store.Tx) error {
		if err := tx.InsertObjective(ctx, objective, seedEvent(domain.EventOKREntered, domain.EntityObjective, objective.ID, testEpoch)); err != nil {
			return err
		}
		if err := tx.InsertKeyResult(ctx, kr, seedEvent(domain.EventOKREntered, domain.EntityKeyResult, kr.ID, testEpoch)); err != nil {
			return err
		}
		if err := tx.InsertArtifact(ctx, artifact, seedEvent(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(artifact.SHA256), testEpoch)); err != nil {
			return err
		}
		event := seedEvent(domain.EventDossierCreated, domain.EntityDossier, dossier.ID, testEpoch)
		event.DossierID, event.DossierRev = &dossier.ID, &dossier.Rev
		return tx.InsertDossier(ctx, dossier, event)
	}); err != nil {
		t.Fatal(err)
	}
	ids := &testIDs{}
	f := &fixture{path: path, db: db, processor: New(ids)}
	f.lifecycle = testLifecycleHook{apply: testLifecycle(ids), interrupts: &f.interrupts}
	return f
}

func seedEvent(kind domain.EventKind, entity domain.EntityKind, id domain.ID, at time.Time) domain.AuditRow {
	return domain.AuditRow{EventID: "seed-" + id, Kind: kind, EntityKind: entity, EntityID: id, Actor: owner, At: at}
}

func openFixtureDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	execTest(t, db, "PRAGMA journal_mode=WAL")
	return db
}

func execTest(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) apply(ctx context.Context, actor domain.Principal, req Request, at time.Time) (Result, error) {
	var result Result
	err := f.db.Update(ctx, func(tx store.Tx) error {
		var err error
		result, err = f.processor.Apply(ctx, tx, f.lifecycle, actor, req, at)
		return err
	})
	return result, err
}

type snapshot struct {
	dossier   domain.Dossier
	steers    []domain.Steer
	conflicts []domain.SteerConflict
	audit     []domain.AuditRow
}

func (f *fixture) read(t *testing.T) snapshot {
	t.Helper()
	ctx := t.Context()
	var state snapshot
	err := f.db.View(ctx, func(tx store.Reader) (err error) {
		if state.dossier, err = tx.Dossier(ctx, dossierID); err != nil {
			return err
		}
		if state.steers, err = tx.Steers(ctx, dossierID); err != nil {
			return err
		}
		if state.conflicts, err = tx.Conflicts(ctx, ptr(dossierID)); err != nil {
			return err
		}
		state.audit, err = tx.Audit(ctx, store.AuditFilter{DossierID: ptr(dossierID)})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (s snapshot) events(kind domain.EventKind) []domain.AuditRow {
	var events []domain.AuditRow
	for _, event := range s.audit {
		if event.Kind == kind {
			events = append(events, event)
		}
	}
	return events
}

func testLifecycle(ids *testIDs) func(context.Context, store.Tx, domain.Dossier, domain.Steer) (domain.Dossier, error) {
	return func(ctx context.Context, tx store.Tx, d domain.Dossier, s domain.Steer) (domain.Dossier, error) {
		next := d
		next.Rev++
		next.LastEventAt = s.CreatedAt
		change := domain.FieldChange{}
		switch s.Scope {
		case domain.SteerPriority:
			next.Priority = s.Payload.Priority
			change = diff("priority", d.Priority, next.Priority)
		case domain.SteerApproach:
			next.Approach = *s.Payload.Approach
			change = diff("approach", d.Approach, next.Approach)
		case domain.SteerGoalAcceptance:
			next.MinModelTier = s.Payload.ModelTierAfter(d.MinModelTier)
			if s.Payload.RequiredCapabilities != nil {
				next.RequiredCapabilities = *s.Payload.RequiredCapabilities
			}
			if s.Payload.Intent == nil {
				change = diff("required_capabilities", d.RequiredCapabilities, next.RequiredCapabilities)
				break
			}
			next.Intent.IntentDraft = *s.Payload.Intent
			next.Intent.Rev++
			next.Intent.SHA256 = domain.Hash(fmt.Sprintf("%x", sha256.Sum256([]byte(encode(s.Payload.Intent)))))
			change = diff("intent", d.Intent, next.Intent)
		case domain.SteerPark:
			next.State, next.ParkReason = domain.DossierParked, s.Payload.Park
			change = diff("state", d.State, next.State)
		case domain.SteerReactivate:
			next.State, next.ParkReason = domain.DossierOpen, nil
			change = diff("state", d.State, next.State)
		case domain.SteerCancel:
			next.State, next.ParkReason = domain.DossierCancelled, nil
			change = diff("state", d.State, next.State)
		default:
			return domain.Dossier{}, fmt.Errorf("unexpected effect for %q", s.Scope)
		}
		event := domain.AuditRow{EventID: ids.NewID(), Kind: domain.EventDossierSteered, EntityKind: domain.EntityDossier,
			EntityID: d.ID, DossierID: &d.ID, DossierRev: &next.Rev, Actor: s.Author, At: s.CreatedAt,
			Detail: domain.EventDetail{Changes: []domain.FieldChange{change}}}
		return next, tx.UpdateDossier(ctx, d.Rev, next, event)
	}
}

func ptr[T any](v T) *T { return &v }

func encode(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func diff(field string, before, after any) domain.FieldChange {
	return domain.FieldChange{Field: field, Before: json.RawMessage(encode(before)), After: json.RawMessage(encode(after))}
}
