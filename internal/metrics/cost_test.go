package metrics_test

import (
	"math"
	"strings"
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
		return domain.Run{ID: id, DossierID: &dossier, Role: domain.RunWorker, QueuedAt: started, Cost: cost, CostBasis: &measured}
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
			name: "check zero cannot hide a model without a price",
			runs: []domain.Run{
				settledRun("check", domain.RunVerifier, &dossier, start, end, 0),
				{ID: "unpriced", DossierID: &dossier, Role: domain.RunWorker, Runtime: "local",
					Model: new("unpriced-model"), QueuedAt: start, EndedAt: &end,
					TokenParts: domain.TokenParts{Input: new(int64(100))}},
			},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "unpriced-model", shareReason: "unpriced-model", costN: 1, shareN: 2,
		},
		{
			name:       "no in-window runs",
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "no settled cost", shareReason: "no settled cost", costN: 1,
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
				QueuedAt: start, EndedAt: &end, Outcome: new(domain.RunSucceeded),
			}},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "missing-usage", shareReason: "missing-usage", costN: 1, shareN: 1,
		},
		{
			name: "cost settled before the window is ignored",
			runs: []domain.Run{
				worker,
				settledRun("ancient", domain.RunWorker, &dossier, from.Add(-2*day), from.Add(-time.Microsecond), 100),
				{ID: "ancient-open-cost", Role: domain.RunWorker, QueuedAt: from.Add(-3 * day), EndedAt: new(from.Add(-time.Hour))},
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
			if tc.cost == nil {
				cost.Ratio = nil
				assertUnavailable(t, cost, tc.costReason)
			} else {
				assertMeasuredAt(t, cost, now)
				assertValue(t, cost, *tc.cost)
			}
			if tc.share == nil {
				share.Ratio = nil
				assertUnavailable(t, share, tc.shareReason)
			} else {
				assertMeasuredAt(t, share, now)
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

func TestEstimatedCostAcrossPeriods(t *testing.T) {
	window := domain.TimeRange{From: now.Add(-7 * day), To: now}
	current, previous := now.Add(-day), now.Add(-8*day)
	currentID, previousID := domain.ID("current"), domain.ID("previous")
	model := "example-model"
	run := func(id domain.ID, at time.Time) domain.Run {
		return domain.Run{ID: id, DossierID: &id, Runtime: "local", Model: &model, Role: domain.RunWorker,
			QueuedAt: at, EndedAt: &at, Tokens: new(int64(29_284_000)),
			TokenParts: domain.TokenParts{Input: new(int64(360_000)), CacheRead: new(int64(28_860_000)), Output: new(int64(64_000))}}
	}
	price := domain.ModelPrice{Input: 2, CacheRead: 0.2, Output: 10}
	later := run(currentID, current)
	earlier := run(previousID, previous)
	check := settledRun("check", domain.RunVerifier, &currentID, current, current, 0)
	measured := settledRun("measured", domain.RunWorker, &currentID, current, current, 2)
	measured.Model, measured.Tokens = &model, new(int64(1))
	interrupted := domain.Run{ID: "interrupted", DossierID: &currentID, Role: domain.RunReviewer,
		Runtime: "local", Model: &model, QueuedAt: current, EndedAt: &current}
	pool := func(runtime string, price domain.ModelPrice) domain.PoolSnapshot {
		return domain.PoolSnapshot{Runtime: runtime, ModelCapabilities: []domain.ModelCapability{{Name: model, Price: &price}}}
	}
	fixture := &reader{
		dossiers: []domain.Dossier{confirmed(currentID, current, domain.ConfirmHuman), confirmed(previousID, previous, domain.ConfirmHuman)},
		runs:     []domain.Run{later, earlier, check, measured, interrupted},
		pools:    []domain.PoolSnapshot{pool("local", price), pool("local", price), pool("other", domain.ModelPrice{})},
	}
	reporter := metrics.New(&snapshot{reader: fixture}, &fixedClock{at: now}, 0)
	view, err := reporter.Efficiency(t.Context(), window)
	if err != nil {
		t.Fatal(err)
	}
	assertEstimate := func(label string, r domain.Reading[float64], want float64) {
		t.Helper()
		assertNear(t, label, r, want)
		if r.Basis == nil || *r.Basis != domain.BasisEstimated {
			t.Errorf("%s basis = %v, want estimated", label, r.Basis)
		}
	}
	cost := findMetric(t, view, metrics.CostPerConfirmed)
	assertEstimate("current", cost.Reading, 9.132)
	assertEstimate("prior", cost.Prior, 7.132)
	if cost.Ratio == nil || cost.Ratio.Numerator != 3 || cost.Ratio.Denominator != 4 {
		t.Fatalf("coverage = %+v, want 3/4", cost.Ratio)
	}
	assertEstimate("item", view.DossierCosts[0].CostUSD, 9.132)
	assertEstimate("model use", view.ModelUse[0].CostPerConfirmed, 9.132)

	report := func() metrics.Measurement {
		t.Helper()
		report, err := reporter.Report(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		return get(t, report, metrics.CostPerConfirmed)
	}
	fixture.pools = append(fixture.pools, pool("local", domain.ModelPrice{Input: 3}))
	conflict := report().Reading
	if conflict.Value != nil || !strings.Contains(conflict.Unavailable, "conflicting prices for local/example-model") {
		t.Fatalf("conflict = %+v, want unavailable with model name", conflict)
	}

	fixture.runs = []domain.Run{check}
	deterministic := report()
	assertValue(t, deterministic, 0)
	assertMeasuredAt(t, deterministic, now)
	fixture.runs = append(fixture.runs, interrupted)
	costWithMissing := report()
	if costWithMissing.Reading.Value != nil || costWithMissing.Ratio == nil ||
		costWithMissing.Ratio.Numerator != 1 || costWithMissing.Ratio.Denominator != 2 {
		t.Fatalf("check plus interrupted model run = %+v, want unavailable with 1/2 settled", costWithMissing)
	}
}

func TestCacheWritePrice(t *testing.T) {
	const million = 1_000_000
	id := domain.ID("item")
	run := domain.Run{ID: "run", DossierID: &id, Runtime: "local", Model: new("example-model"), Role: domain.RunWorker, EndedAt: &now, Tokens: new(int64(4 * million)),
		TokenParts: domain.TokenParts{Input: new(int64(million)), CacheWrite: new(int64(million)), CacheRead: new(int64(million)), Output: new(int64(million))}}
	older := run
	older.TokenParts = domain.TokenParts{Input: new(int64(2 * million)), CacheRead: new(int64(million)), Output: new(int64(million))}
	unwritten := run
	unwritten.TokenParts = older.TokenParts
	unwritten.CacheWrite = new(int64(0))
	for _, tc := range []struct {
		name  string
		run   domain.Run
		write *float64
		usd   float64
		note  string
	}{
		{"declared", run, new(4.0), 17, ""},
		{"declared as free", run, new(0.0), 13, ""},
		{"not declared", run, nil, 15, domain.NoteCacheWritesAsInput},
		{"nothing written", unwritten, nil, 15, ""},
		{"earlier run without the part", older, new(4.0), 15, ""},
	} {
		// Two pools with the same declaration agree.
		pool := func() domain.PoolSnapshot {
			price := domain.ModelPrice{Input: 2, CacheRead: 1, Output: 10}
			if tc.write != nil {
				price.CacheWrite = new(*tc.write)
			}
			return domain.PoolSnapshot{Runtime: "local", ModelCapabilities: []domain.ModelCapability{{Name: "example-model", Price: &price}}}
		}
		prices := metrics.ModelPrices([]domain.PoolSnapshot{pool(), pool()})
		for _, amount := range []domain.Reading[float64]{prices.RunAmount(tc.run), prices.DossierCost([]domain.Run{tc.run}, now)} {
			assertNear(t, tc.name, amount, tc.usd)
			if amount.Basis == nil || *amount.Basis != domain.BasisEstimated || amount.Note != tc.note {
				t.Errorf("%s = %+v, want an estimate with note %q", tc.name, amount, tc.note)
			}
		}
	}
}
