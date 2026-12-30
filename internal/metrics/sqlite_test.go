package metrics_test

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func TestSQLiteCostMetrics(t *testing.T) {
	asOf := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	start := asOf.Add(-20 * 24 * time.Hour)
	end := asOf.Add(-10 * 24 * time.Hour)
	db := openCostLedger(t, asOf, start, end)

	clock := &fixedClock{at: asOf}
	report, err := metrics.New(db, clock, 0).Report(t.Context(), domain.TimeRange{})
	if err != nil {
		t.Fatal(err)
	}
	if clock.reads != 1 || report.MetricDefVer != metrics.DefinitionVersion {
		t.Fatalf("clock reads=%d def=%d", clock.reads, report.MetricDefVer)
	}
	cost := get(t, report, metrics.CostPerConfirmed)
	share := get(t, report, metrics.MetaOverheadShare)
	assertMeasuredAt(t, cost, asOf)
	assertMeasuredAt(t, share, asOf)
	assertValue(t, cost, 8)
	assertValue(t, share, 0.25)
	if cost.Ratio == nil || *cost.Ratio != (metrics.Ratio{Numerator: 1, Denominator: 1}) ||
		share.Ratio == nil || *share.Ratio != (metrics.Ratio{Numerator: 2, Denominator: 2}) ||
		cost.SampleSize != 1 || share.SampleSize != 2 {
		t.Fatalf("cost=%+v ratio=%v share=%+v ratio=%v", cost, cost.Ratio, share, share.Ratio)
	}
	if !slices.Equal(cost.NamedDossiers, []domain.ID{"d-cost"}) || !slices.Equal(share.NamedDossiers, []domain.ID{"d-cost"}) {
		t.Fatalf("named cost=%v share=%v", cost.NamedDossiers, share.NamedDossiers)
	}
	wantEvents := []domain.ID{"ev-coord-done", "ev-worker-done", "ev-worker-receipt"}
	assertEvents(t, cost, wantEvents...)
	assertEvents(t, share, wantEvents...)
	if !slices.Equal(cost.Evidence.ArtifactHashes, []domain.Hash{deliverySHA}) {
		t.Fatalf("cost artifacts = %v", cost.Evidence.ArtifactHashes)
	}

	insertOpenRun(t, db, start.Add(24*time.Hour))
	partial, err := metrics.New(db, &fixedClock{at: asOf}, 0).Report(t.Context(), domain.TimeRange{})
	if err != nil {
		t.Fatal(err)
	}
	cost = get(t, partial, metrics.CostPerConfirmed)
	share = get(t, partial, metrics.MetaOverheadShare)
	if cost.Reading.Value != nil || cost.Reading.Unavailable != "unsettled run (1)" {
		t.Fatalf("partial cost = %+v", cost)
	}
	assertValue(t, share, 0.25)
	if cost.Ratio == nil || cost.Ratio.Numerator != 0 || cost.Ratio.Denominator != 1 {
		t.Fatalf("blocked cost coverage = %+v", cost.Ratio)
	}
	if cost.SampleSize != 1 || share.SampleSize != 3 {
		t.Fatalf("blocked samples cost=%d share=%d", cost.SampleSize, share.SampleSize)
	}
}

func TestReportAndEfficiencyShareEvidence(t *testing.T) {
	start, end := now.Add(-2*day), now.Add(-day)
	db := openCostLedger(t, now, start, end)
	dossier, human := domain.ID("d-cost"), domain.ID("human-1")
	actor := domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
	if err := db.Update(t.Context(), func(tx store.Tx) error {
		v := domain.Verdict{
			ID: "relayed", DossierID: dossier, ArtifactSHA256: deliverySHA, IntentRev: 1,
			Decision: domain.DecisionReject, Provenance: domain.VerdictHumanRelayed, Principal: actor,
			OnBehalfOf: &human, SourceMsgID: "msg-1", Quote: "needs a check",
			Unsolicited: true, IdempotencyKey: "relayed", CreatedAt: end, DeniedAt: &now,
		}
		ev := audit("ev-relayed", domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, actor, end)
		ev.Detail.ActiveCorrection, ev.Detail.HumanIntervention = true, true
		if err := tx.InsertVerdict(t.Context(), v, ev); err != nil {
			return err
		}
		for _, other := range []domain.AuditRow{
			action("solicited", domain.EventSteerApplied, end, false, true),
			action("blind", domain.EventSteerApplied, end, true, true),
			action("before", domain.EventSteerApplied, end.Add(-time.Microsecond), true, true),
			action("after", domain.EventSteerApplied, end.Add(time.Microsecond), true, true),
		} {
			other.EntityKind, other.EntityID = domain.EntitySteer, other.EventID
			if other.EventID == "blind" {
				other.Detail.BlindSampleID = new(domain.ID("sample"))
			}
			if err := tx.AppendEvent(t.Context(), other); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	window := domain.TimeRange{From: end.Add(-time.Nanosecond), To: end.Add(time.Nanosecond)}
	for _, tc := range []struct {
		name   string
		asOf   time.Time
		events []domain.ID
	}{
		{"before denial", end, []domain.ID{"ev-relayed"}},
		{"at denial", now, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := metrics.New(db, &fixedClock{at: tc.asOf}, 0)
			report, err := r.Report(t.Context(), window)
			if err != nil {
				t.Fatal(err)
			}
			corrections := get(t, report, metrics.ActiveCorrections)
			assertRatio(t, corrections, len(tc.events), 1)
			assertEvents(t, corrections, tc.events...)
			assertEvents(t, get(t, report, metrics.HumanInterventions), "blind", "ev-relayed", "solicited")
			view, err := r.Efficiency(t.Context(), window)
			if err != nil {
				t.Fatal(err)
			}
			if view.Window != report.Window || view.AsOf != report.AsOf || view.MetricDefVer != report.MetricDefVer ||
				view.ContractVersion != report.ContractVersion || !reflect.DeepEqual(view.ConfirmedByBasis, report.ConfirmedByBasis) ||
				!reflect.DeepEqual(view.Repositories, report.Repositories) || view.Repositories == nil {
				t.Fatalf("Efficiency metadata differs from Report: %+v", view)
			}
			rows := slices.Concat(view.Primary, view.Diagnostic, view.Weight)
			for _, m := range report.Measurements {
				i := slices.IndexFunc(rows, func(row domain.MetricReading) bool { return row.Name == string(m.Name) })
				if i < 0 {
					t.Fatalf("Efficiency is missing %s", m.Name)
				}
				row := rows[i]
				if !reflect.DeepEqual(row.Reading, m.Reading) || row.SampleSize != m.SampleSize ||
					!reflect.DeepEqual(row.Ratio, (*domain.MetricRatio)(m.Ratio)) ||
					!slices.Equal(row.NamedDossiers, m.NamedDossiers) || !slices.Equal(row.ObservationIDs, m.ObservationIDs) ||
					!slices.Equal(row.Evidence.EventIDs, m.Evidence.EventIDs) || !slices.Equal(row.Evidence.ArtifactHashes, m.Evidence.ArtifactHashes) ||
					row.Evidence.EventIDs == nil || row.Evidence.ArtifactHashes == nil {
					t.Fatalf("Efficiency %s = %+v, Report = %+v", m.Name, row, m)
				}
			}
		})
	}
}

var deliverySHA = domain.Hash(strings.Repeat("ab", 32))

func openCostLedger(t *testing.T, asOf, start, end time.Time) store.Database {
	t.Helper()
	db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	actor := domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}
	dossierID := domain.ID("d-cost")
	basis := domain.ConfirmProbe
	d := domain.Dossier{
		ID: dossierID, KRID: "kr-1", Owner: actor.ID, Rev: 1,
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Deliver the example"},
			SHA256: domain.Hash(strings.Repeat("a", 64))},
		State: domain.DossierConfirmed, WaitingOn: domain.WaitNone,
		PolicyPackVer: "phase0-v1",
		Delivery:      &domain.Delivery{ArtifactSHA256: deliverySHA, IntentRev: 1, DeliveredAt: end},
		ConfirmedAt:   &end, ConfirmBasis: &basis,
		CreatedBy: actor, CreatedAt: start, LastEventAt: end,
	}
	created := audit("ev-dossier", domain.EventDossierCreated, domain.EntityDossier, d.ID, actor, end)
	created.DossierID = &d.ID
	rev := d.Rev
	created.DossierRev = &rev
	worker := settledRun("run-worker", domain.RunWorker, &dossierID, start, end, 6)
	coordinator := settledRun("run-coord", domain.RunCoordinator, nil, start, end, 2)
	if err := db.Update(t.Context(), func(tx store.Tx) error {
		o := domain.Objective{ID: "o-1", Title: "Example objective", CreatedBy: actor, CreatedAt: start}
		if err := tx.InsertObjective(t.Context(), o, audit("ev-o", domain.EventOKREntered, domain.EntityObjective, o.ID, actor, start)); err != nil {
			return err
		}
		kr := domain.KeyResult{ID: "kr-1", ObjectiveID: o.ID, Title: "Example result", CreatedBy: actor, CreatedAt: start}
		if err := tx.InsertKeyResult(t.Context(), kr, audit("ev-kr", domain.EventOKREntered, domain.EntityKeyResult, kr.ID, actor, start)); err != nil {
			return err
		}
		art := domain.Artifact{
			SHA256: deliverySHA, Type: domain.ArtifactCommit, SchemaVer: 1,
			CASRef: "cas:sha256:" + string(deliverySHA), Size: 16, RetentionClass: "delivery", SecretScan: domain.ScanClean,
		}
		if err := tx.InsertArtifact(t.Context(), art, audit("ev-art", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(deliverySHA), actor, end)); err != nil {
			return err
		}
		if err := tx.InsertDossier(t.Context(), d, created); err != nil {
			return err
		}
		if err := tx.InsertRun(t.Context(), worker, audit("ev-worker-done", domain.EventRunCompleted, domain.EntityRun, worker.ID, actor, end)); err != nil {
			return err
		}
		if err := tx.AppendEvent(t.Context(), audit("ev-worker-start", domain.EventRunCompleted, domain.EntityRun, worker.ID, actor, start)); err != nil {
			return err
		}
		if err := tx.AppendEvent(t.Context(), audit("ev-worker-receipt", domain.EventRunReceipt, domain.EntityRun, worker.ID, actor, end)); err != nil {
			return err
		}
		return tx.InsertRun(t.Context(), coordinator, audit("ev-coord-done", domain.EventRunCompleted, domain.EntityRun, coordinator.ID, actor, end))
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func insertOpenRun(t *testing.T, db store.Database, started time.Time) {
	t.Helper()
	dossierID := domain.ID("d-cost")
	actor := domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}
	open := domain.Run{
		ID: "run-open", DossierID: &dossierID, Role: domain.RunWorker, Runtime: "local",
		NodeID: "node-a", LeaseEpoch: 1, RouterStateVer: "phase1-static", PolicyPackVer: "phase0-v1",
		IntentRev: 1, ReservedCost: 100, QueuedAt: started,
	}
	if err := db.Update(t.Context(), func(tx store.Tx) error {
		return tx.InsertRun(t.Context(), open, audit("ev-open", domain.EventRunStarted, domain.EntityRun, open.ID, actor, started))
	}); err != nil {
		t.Fatal(err)
	}
}

func settledRun(id domain.ID, role domain.RunRole, dossier *domain.ID, start, end time.Time, cost float64) domain.Run {
	amount := cost
	basis := domain.BasisMeasured
	outcome := domain.RunSucceeded
	intent := domain.Revision(0)
	if dossier != nil {
		intent = 1
	}
	return domain.Run{
		ID: id, DossierID: dossier, Role: role, Runtime: "local",
		NodeID: "node-a", LeaseEpoch: 1, RouterStateVer: "phase1-static", PolicyPackVer: "phase0-v1",
		IntentRev: intent, ReservedCost: 0, Cost: &amount, CostBasis: &basis,
		QueuedAt: start, EndedAt: &end, Outcome: &outcome,
	}
}

func audit(id domain.ID, kind domain.EventKind, entity domain.EntityKind, record domain.ID, actor domain.Principal, at time.Time) domain.AuditRow {
	return domain.AuditRow{EventID: id, Kind: kind, EntityKind: entity, EntityID: record, Actor: actor, At: at}
}
