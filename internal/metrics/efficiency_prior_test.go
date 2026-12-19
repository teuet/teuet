package metrics_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

// seqIDs is a trivial domain.IDGenerator for standing up a kernel.Service in tests.
type seqIDs struct{ n int }

func (g *seqIDs) NewID() domain.ID {
	g.n++
	return domain.ID(fmt.Sprintf("id-%d", g.n))
}

// insertConfirmedDossier records a confirmed dossier with one settled worker run costing amount,
// both landing at confirmedAt, under a shared objective/KR.
func insertConfirmedDossier(t *testing.T, db store.Database, id domain.ID, confirmedAt time.Time, amount float64) {
	t.Helper()
	actor := domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}
	digit := fmt.Sprintf("%x", len(id)%16)
	artifactSHA := domain.Hash(strings.Repeat(digit, 64))
	basis := domain.ConfirmProbe
	costBasis := domain.BasisMeasured
	outcome := domain.RunSucceeded
	d := domain.Dossier{
		ID: id, KRID: "kr-prior", Owner: actor.ID, Rev: 1,
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Deliver " + string(id)},
			SHA256: domain.Hash(strings.Repeat("a", 64))},
		Weight: domain.WeightLight, State: domain.DossierConfirmed, WaitingOn: domain.WaitNone,
		PolicyPackVer: "phase0-v1",
		Delivery:      &domain.Delivery{ArtifactSHA256: artifactSHA, IntentRev: 1, DeliveredAt: confirmedAt},
		ConfirmedAt:   &confirmedAt, ConfirmBasis: &basis,
		CreatedBy: actor, CreatedAt: confirmedAt, LastEventAt: confirmedAt,
	}
	created := domain.AuditRow{EventID: domain.ID("ev-dossier-" + id), Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: d.ID, Actor: actor, At: confirmedAt}
	created.DossierID = &d.ID
	rev := d.Rev
	created.DossierRev = &rev
	run := domain.Run{
		ID: domain.ID("run-" + id), DossierID: &id, Role: domain.RunWorker, Runtime: "local",
		NodeID: "node-a", LeaseEpoch: 1, RouterStateVer: "phase1-static", PolicyPackVer: "phase0-v1",
		IntentRev: 1, Cost: &amount, CostBasis: &costBasis, StartedAt: confirmedAt, EndedAt: &confirmedAt, Outcome: &outcome,
	}
	if err := db.Update(t.Context(), func(tx store.Tx) error {
		art := domain.Artifact{
			SHA256: artifactSHA, Type: domain.ArtifactCommit, SchemaVer: 1,
			CASRef: "cas:sha256:" + string(artifactSHA), Size: 16, RetentionClass: "delivery", SecretScan: domain.ScanClean,
		}
		if err := tx.InsertArtifact(t.Context(), art, domain.AuditRow{EventID: domain.ID("ev-art-" + id), Kind: domain.EventArtifactRecorded, EntityKind: domain.EntityArtifact, EntityID: domain.ID(artifactSHA), Actor: actor, At: confirmedAt}); err != nil {
			return err
		}
		if err := tx.InsertDossier(t.Context(), d, created); err != nil {
			return err
		}
		return tx.InsertRun(t.Context(), run, domain.AuditRow{EventID: domain.ID("ev-run-" + id), Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun, EntityID: run.ID, Actor: actor, At: confirmedAt})
	}); err != nil {
		t.Fatal(err)
	}
}

func openPriorLedger(t *testing.T) store.Database {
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
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := db.Update(t.Context(), func(tx store.Tx) error {
		o := domain.Objective{ID: "o-prior", Title: "Prior-window example", CreatedBy: actor, CreatedAt: start}
		if err := tx.InsertObjective(t.Context(), o, domain.AuditRow{EventID: "ev-o-prior", Kind: domain.EventOKREntered, EntityKind: domain.EntityObjective, EntityID: o.ID, Actor: actor, At: start}); err != nil {
			return err
		}
		kr := domain.KeyResult{ID: "kr-prior", ObjectiveID: o.ID, Title: "Prior-window KR", CreatedBy: actor, CreatedAt: start}
		return tx.InsertKeyResult(t.Context(), kr, domain.AuditRow{EventID: "ev-kr-prior", Kind: domain.EventOKREntered, EntityKind: domain.EntityKeyResult, EntityID: kr.ID, Actor: actor, At: start})
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestEfficiencyPriorWindowAndUncappedBudget: SPEC §5.2 items 6–7. A metric with samples in both
// windows carries Prior equal to the value measured over the earlier window; Prior is unavailable
// with a reason when the earlier window is empty; with no spend cap configured, NowView.BudgetCapped
// is false and the budget reading is unavailable.
func TestEfficiencyPriorWindowAndUncappedBudget(t *testing.T) {
	db := openPriorLedger(t)
	priorConfirmedAt := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	curConfirmedAt := time.Date(2026, 1, 24, 0, 0, 0, 0, time.UTC)
	insertConfirmedDossier(t, db, "d-prior", priorConfirmedAt, 4)
	insertConfirmedDossier(t, db, "d-cur", curConfirmedAt, 10)

	// Both windows carry a sample: the current window's cost-per-confirmed Prior equals the
	// value measured directly over the earlier window.
	window := domain.TimeRange{From: time.Date(2026, 1, 17, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)}
	priorWindow := domain.TimeRange{From: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 1, 17, 0, 0, 0, 0, time.UTC)}
	asOf := window.To

	view, err := metrics.New(db, &fixedClock{at: asOf}, 0).Efficiency(t.Context(), window)
	if err != nil {
		t.Fatal(err)
	}
	cost := findMetric(t, view, metrics.CostPerConfirmed)
	if cost.Reading.Value == nil || *cost.Reading.Value != 10 {
		t.Fatalf("cost reading = %+v, want 10", cost.Reading)
	}
	if cost.Prior.Value == nil {
		t.Fatalf("cost prior = %+v, want a measured value", cost.Prior)
	}

	priorView, err := metrics.New(db, &fixedClock{at: priorWindow.To}, 0).Efficiency(t.Context(), priorWindow)
	if err != nil {
		t.Fatal(err)
	}
	wantPrior := findMetric(t, priorView, metrics.CostPerConfirmed)
	if wantPrior.Reading.Value == nil || *wantPrior.Reading.Value != 4 {
		t.Fatalf("direct prior-window reading = %+v, want 4", wantPrior.Reading)
	}
	if *cost.Prior.Value != *wantPrior.Reading.Value {
		t.Fatalf("cost.Prior = %v, want the prior-window measurement %v", *cost.Prior.Value, *wantPrior.Reading.Value)
	}

	// An even later window's prior window holds no confirmed dossier: Prior is unavailable with a reason.
	emptyPriorWindow := domain.TimeRange{From: time.Date(2026, 2, 21, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC)}
	laterView, err := metrics.New(db, &fixedClock{at: emptyPriorWindow.To}, 0).Efficiency(t.Context(), emptyPriorWindow)
	if err != nil {
		t.Fatal(err)
	}
	laterCost := findMetric(t, laterView, metrics.CostPerConfirmed)
	if laterCost.Prior.Value != nil || laterCost.Prior.Unavailable == "" {
		t.Fatalf("cost prior over an empty earlier window = %+v, want unavailable with a reason", laterCost.Prior)
	}

	// With no spend cap configured, Now reports BudgetCapped=false and an unavailable budget,
	// never a sentinel amount, through the same kernel read the CLI and web clients use.
	svc := kernel.New(db, &fixedClock{at: asOf}, &seqIDs{}, kernel.Config{}, nil, nil)
	now, err := svc.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if now.BudgetCapped {
		t.Error("BudgetCapped = true, want false with no cap configured")
	}
	if now.Budget.Value != nil || now.Budget.Unavailable == "" {
		t.Fatalf("Budget = %+v, want unavailable with a reason, never a sentinel amount", now.Budget)
	}
}

func findMetric(t *testing.T, view domain.EfficiencyView, name metrics.Name) domain.MetricReading {
	t.Helper()
	for _, group := range [][]domain.MetricReading{view.Primary, view.Diagnostic, view.Weight} {
		for _, m := range group {
			if m.Name == string(name) {
				return m
			}
		}
	}
	t.Fatalf("metric %s not found", name)
	return domain.MetricReading{}
}
