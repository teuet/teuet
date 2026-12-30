package kernel

import (
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestEfficiencyViewBoundedWorkLiveSize seeds a live-size ledger (far more confirmed dossiers and
// settled runs than the window would need to answer) and asserts EfficiencyView's own cost stays
// flat, not proportional to the ledger's size: a single bulk read of verdicts and one of steers
// (never one query per dossier, pinned by the VerdictsOf()/AllSteers() store-hook counters), and
// a bounded, gzip-budgeted payload (the owner's wall-clock <=300ms budget itself is a separate,
// TEUET_PERF=1-gated measurement of live server time, not asserted here; see 4b16a61).
func TestEfficiencyViewBoundedWorkLiveSize(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	const dossierCount = 2000
	base := f.clock.at.Add(-time.Hour)
	for i := range dossierCount {
		id := domain.ID(fmt.Sprintf("live-%05d", i))
		confirmedAt := base.Add(time.Duration(i) * time.Millisecond)
		d := domain.Dossier{
			ID: id, KRID: f.kr.ID, Owner: owner.ID, Rev: 1,
			Intent: domain.Intent{IntentDraft: domain.IntentDraft{
				Goal: fmt.Sprintf("Live-size work item %05d", i), Title: fmt.Sprintf("Item %05d", i),
			}},
			State: domain.DossierConfirmed, ConfirmedAt: &confirmedAt,
			CreatedAt: confirmedAt, LastEventAt: confirmedAt,
			Handle: domain.Handle{Ordinal: i + 1, Handle: fmt.Sprintf("%s.W%d", f.kr.Handle.Handle, i+1)},
		}
		put(&f.db.tx.dossiers, id, d)

		measured := domain.BasisMeasured
		cost := float64(i%97) + 1
		run := domain.Run{
			ID: domain.ID(fmt.Sprintf("run-%05d", i)), DossierID: &id, Role: domain.RunWorker, Runtime: "local",
			Model: new("example"), Outcome: new(domain.RunSucceeded),
			QueuedAt: confirmedAt.Add(-time.Minute), EndedAt: &confirmedAt, Cost: &cost, CostBasis: &measured,
		}
		put(&f.db.tx.runs, run.ID, run)
	}
	window := domain.TimeRange{From: base.Add(-time.Minute), To: f.clock.at.Add(time.Hour)}

	beforeDossiers, beforeRuns, beforeAudit := f.db.tx.dossierReads, f.db.tx.runReads, f.db.tx.metricAuditReads
	before := f.db.tx.allVerdictsCalls
	beforeSteers := f.db.tx.allSteersCalls
	view := unwrap(f.svc.EfficiencyView(ctx, window))(t)
	calls := f.db.tx.allVerdictsCalls - before
	steerCalls := f.db.tx.allSteersCalls - beforeSteers

	// Both windows and the model profiles use the same decisions.
	const wantCalls = 1
	if dossiers, runs, audit := f.db.tx.dossierReads-beforeDossiers, f.db.tx.runReads-beforeRuns, f.db.tx.metricAuditReads-beforeAudit; dossiers != 1 || runs != 1 || audit != 1 {
		t.Fatalf("bulk reads of dossiers, runs, audit = %d, %d, %d, want one each", dossiers, runs, audit)
	}
	if calls != wantCalls {
		t.Fatalf("VerdictsOf() calls = %d, want exactly %d (independent of the %d seeded dossiers)", calls, wantCalls, dossierCount)
	}
	if steerCalls != wantCalls {
		t.Fatalf("AllSteers() calls = %d, want exactly %d (independent of the %d seeded dossiers)", steerCalls, wantCalls, dossierCount)
	}

	if view.DossierCostsTotal.Total != dossierCount {
		t.Fatalf("dossier_costs_total.total = %d, want %d", view.DossierCostsTotal.Total, dossierCount)
	}
	if !view.DossierCostsTotal.HasMore {
		t.Fatal("dossier_costs_total.has_more = false, want true: the cost-row cap must have dropped rows")
	}
	if len(view.DossierCosts) >= dossierCount {
		t.Fatalf("dossier_costs length = %d, want fewer than the %d seeded dossiers: the cap did not apply", len(view.DossierCosts), dossierCount)
	}

	if size := gzipSize(t, view); size > goalsPayloadBudgetGzipBytes {
		t.Fatalf("efficiency view gzip payload = %d bytes, want <= %d (%d cost rows of %d total)", size, goalsPayloadBudgetGzipBytes, len(view.DossierCosts), view.DossierCostsTotal.Total)
	}
}
