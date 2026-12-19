package metrics_test

import (
	"math"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestCostMetrics(t *testing.T) {
	from := now.Add(-28 * day)
	start := from.Add(day)
	end := from.Add(2 * day)
	measured := domain.BasisMeasured
	dossier := domain.ID("d-confirmed")
	other := domain.ID("d-other")

	open := func(id domain.ID, started time.Time, cost *float64) domain.Run {
		return domain.Run{ID: id, DossierID: &dossier, Role: domain.RunWorker, StartedAt: started, Cost: cost, CostBasis: &measured}
	}

	worker := settledRun("worker", domain.RunWorker, &dossier, start, end, 4)
	reviewer := settledRun("reviewer", domain.RunReviewer, &other, start, end, 2)
	coordinator := settledRun("coordinator", domain.RunCoordinator, nil, start, end, 1)
	auditor := settledRun("auditor", domain.RunAuditor, nil, start, end, 0.5)
	proposer := settledRun("proposer", domain.RunProposer, nil, start, end, 0.5)
	estimated := settledRun("estimated", domain.RunWorker, &dossier, start, end, 4)
	estimated.CostBasis = new(domain.BasisEstimated)
	base := []domain.Run{worker, reviewer, coordinator, auditor, proposer}

	for _, tc := range []struct {
		name        string
		runs        []domain.Run
		dossiers    []domain.Dossier
		events      []domain.AuditRow
		cost        *float64
		share       *float64
		costReason  string
		shareReason string
		costN       int
		shareN      int
		costEvents  []domain.ID
	}{
		{
			name: "execution plus meta over one confirmation",
			runs: base,
			dossiers: []domain.Dossier{
				confirmed(dossier, end, domain.ConfirmProbe),
			},
			events: []domain.AuditRow{
				{EventID: "done-worker", Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun, EntityID: "worker", At: end},
				{EventID: "receipt-worker", Kind: domain.EventRunReceipt, EntityKind: domain.EntityRun, EntityID: "worker", At: end},
				{EventID: "ignored-start", Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun, EntityID: "worker", At: start},
			},
			cost: new(8.0), share: new(0.25), costN: 1, shareN: 5,
			costEvents: []domain.ID{"done-worker", "receipt-worker"},
		},
		{
			name: "small confirmation cohort reports dollars and zero meta share",
			runs: []domain.Run{worker},
			dossiers: []domain.Dossier{
				confirmed("c1", end, domain.ConfirmHuman),
				confirmed("c2", end, domain.ConfirmHuman),
			},
			cost: new(2.0), share: new(0.0), costN: 2, shareN: 1,
		},
		{
			name:       "no confirmations leave the share defined",
			runs:       []domain.Run{worker, coordinator},
			costReason: "no confirmed dossiers",
			share:      new(1.0 / 5.0), shareN: 2,
		},
		{
			name:     "measured zero cost is not missing",
			runs:     []domain.Run{settledRun("zero", domain.RunWorker, &dossier, start, end, 0)},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(0.0), shareReason: "settled cost in the window is zero", costN: 1, shareN: 1,
		},
		{
			name:     "no in-window runs",
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(0.0), shareReason: "no settled cost", costN: 1,
		},
		{
			name:     "open run is left out of both metrics",
			runs:     append(append([]domain.Run{}, base...), open("still-open", start, new(4.0))),
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(8.0), share: new(0.25), costN: 1, shareN: 6,
		},
		{
			name:       "estimated basis is unavailable",
			runs:       []domain.Run{estimated},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "estimated", shareReason: "estimated", costN: 1, shareN: 1,
		},
		{
			name: "nil cost on a finished run is unavailable",
			runs: []domain.Run{{
				ID: "missing-usage", DossierID: &dossier, Role: domain.RunWorker,
				StartedAt: start, EndedAt: &end, Outcome: new(domain.RunSucceeded),
			}},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "missing-usage", shareReason: "missing-usage", costN: 1, shareN: 1,
		},
		{
			name: "cost settled before the window is ignored",
			runs: []domain.Run{
				worker,
				settledRun("ancient", domain.RunWorker, &dossier, from.Add(-2*day), from.Add(-time.Microsecond), 100),
				{ID: "ancient-open-cost", Role: domain.RunWorker, StartedAt: from.Add(-3 * day), EndedAt: new(from.Add(-time.Hour))},
			},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0), share: new(0.0), costN: 1, shareN: 1,
		},
		{
			name:     "settlement at the inclusive window start counts",
			runs:     []domain.Run{settledRun("boundary", domain.RunCoordinator, nil, from.Add(-day), from, 4)},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0), share: new(1.0), costN: 1, shareN: 1,
		},
		{
			name:       "settlement at the exclusive window end blocks",
			runs:       []domain.Run{settledRun("edge", domain.RunWorker, &dossier, start, now, 4)},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "edge", shareReason: "edge", costN: 1, shareN: 1,
		},
		{
			name:     "run starting at the window end is outside",
			runs:     []domain.Run{worker, open("next", now, nil)},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0), share: new(0.0), costN: 1, shareN: 1,
		},
		{
			name:     "open run that started before the window is counted as missing coverage",
			runs:     []domain.Run{worker, open("held", from.Add(-day), nil)},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0), share: new(0.0), costN: 1, shareN: 2,
		},
		{
			name:       "run still open at the window end blocks even if it later has a timestamp",
			runs:       []domain.Run{settledRun("straddle", domain.RunWorker, &dossier, start, now.Add(time.Hour), 9)},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "straddle", shareReason: "straddle", costN: 1, shareN: 1,
		},
		{
			name: "confirmation outside the window is not the denominator",
			runs: []domain.Run{worker, coordinator},
			dossiers: []domain.Dossier{
				confirmed("old", from.Add(-time.Microsecond), domain.ConfirmHuman),
				confirmed(dossier, end, domain.ConfirmProbe),
			},
			cost: new(5.0), share: new(1.0 / 5.0), costN: 1, shareN: 2,
		},
		{
			name: "missing run ids are ordered in the reason",
			runs: []domain.Run{
				open("run-b", start, nil),
				open("run-a", start, nil),
			},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "run-a, run-b", shareReason: "run-a, run-b", costN: 1, shareN: 2,
		},
		{
			name:       "non-finite cost is unavailable",
			runs:       []domain.Run{settledRun("nan", domain.RunWorker, &dossier, start, end, math.NaN())},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "nan", shareReason: "nan", costN: 1, shareN: 1,
		},
		{
			name: "settled shadow run is excluded from primary cost_per_confirmed but counted as meta overhead",
			runs: []domain.Run{
				worker,
				func() domain.Run {
					r := settledRun("shadow-settled", domain.RunWorker, &dossier, start, end, 4)
					r.ShadowProposalID = new(domain.ID("prop-1"))
					return r
				}(),
			},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0), share: new(0.5), costN: 1, shareN: 2,
		},
		{
			name: "open shadow run never invalidates primary cost_per_confirmed",
			runs: []domain.Run{
				worker,
				func() domain.Run {
					r := open("shadow-open", start, nil)
					r.ShadowProposalID = new(domain.ID("prop-1"))
					return r
				}(),
			},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0),
			share:    new(0.0),
			costN:    1, shareN: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := read(t, &reader{dossiers: tc.dossiers, runs: tc.runs, events: tc.events}, domain.TimeRange{})
			cost := get(t, report, metrics.CostPerConfirmed)
			share := get(t, report, metrics.MetaOverheadShare)
			assertMeasuredAt(t, cost, now)
			assertMeasuredAt(t, share, now)
			if tc.cost == nil {
				assertUnavailable(t, cost, tc.costReason)
			} else {
				assertValue(t, cost, *tc.cost)
			}
			if tc.share == nil {
				assertUnavailable(t, share, tc.shareReason)
			} else {
				assertValue(t, share, *tc.share)
			}
			if cost.SampleSize != tc.costN || share.SampleSize != tc.shareN {
				t.Fatalf("samples cost=%d share=%d, want %d and %d", cost.SampleSize, share.SampleSize, tc.costN, tc.shareN)
			}
			if tc.costEvents != nil {
				assertEvents(t, cost, tc.costEvents...)
			}
		})
	}
}
