package metrics_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestConfirmedCostCoverage(t *testing.T) {
	at := now.Add(-day)
	first, second := domain.ID("first"), domain.ID("second")
	unknown := domain.Run{ID: "unknown", Role: domain.RunWorker, DossierID: &second,
		Model: new("retired"), Tokens: new(int64(100)), QueuedAt: at, EndedAt: &at}
	fixture := &reader{
		dossiers: []domain.Dossier{confirmed(first, at, domain.ConfirmHuman), confirmed(second, at, domain.ConfirmHuman)},
		runs: []domain.Run{
			settledRun("first", domain.RunWorker, &first, at, at, 4),
			settledRun("second", domain.RunWorker, &second, at, at, 9),
			unknown,
		},
	}
	check := func(want float64) metrics.Measurement {
		t.Helper()
		report := read(t, fixture, domain.TimeRange{})
		cost := get(t, report, metrics.CostPerConfirmed)
		if cost.SampleSize != 2 || cost.Ratio == nil || *cost.Ratio != (metrics.Ratio{Numerator: 1, Denominator: 2}) {
			t.Errorf("item coverage = %+v", cost)
		}
		assertValue(t, cost, want)
		return cost
	}
	check(4)
	unknown.ID, unknown.DossierID = "shared", nil
	fixture.runs = append(fixture.runs, unknown, settledRun("coord", domain.RunCoordinator, nil, at, at, 2))
	if cost := check(5); !strings.Contains(cost.Reading.Note, "missing shared run") {
		t.Errorf("shared run note = %q", cost.Reading.Note)
	}
	share := get(t, read(t, fixture, domain.TimeRange{}), metrics.MetaOverheadShare)
	assertValue(t, share, 2.0/15)
	if share.SampleSize != 5 || share.Ratio == nil || *share.Ratio != (metrics.Ratio{Numerator: 3, Denominator: 5}) {
		t.Errorf("run coverage = %+v", share)
	}
}

func TestConfirmedCostMissingCauses(t *testing.T) {
	at := now.Add(-day)
	id := domain.ID("item")
	fixture := &reader{dossiers: []domain.Dossier{confirmed(id, at, domain.ConfirmHuman)}}
	for _, model := range []string{"old", "older", "oldest", "", "", "priced", "priced", "conflict"} {
		fixture.runs = append(fixture.runs, domain.Run{ID: domain.ID(model), DossierID: &id, Role: domain.RunWorker,
			Model: new(model), QueuedAt: at, EndedAt: &at, Tokens: new(int64(1))})
	}
	for _, rate := range []float64{1, 2} {
		fixture.pools = append(fixture.pools, domain.PoolSnapshot{ModelCapabilities: []domain.ModelCapability{
			{Name: "priced", Price: &domain.ModelPrice{Input: 1}}, {Name: "conflict", Price: &domain.ModelPrice{Input: rate}},
		}})
	}
	report := read(t, fixture, domain.TimeRange{})
	for _, name := range []metrics.Name{metrics.CostPerConfirmed, metrics.MetaOverheadShare} {
		m := get(t, report, name)
		if m.Reading.Value != nil || m.Reading.Unavailable != "no price declared (3), missing model (2), missing token breakdown (2)" {
			t.Errorf("%s = %+v", name, m.Reading)
		}
	}
}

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
			cost: new(6.0), share: new(0.25), costN: 1, shareN: 5,
			costEvents: []domain.ID{"done-worker", "receipt-worker"},
		},
		{
			name: "small confirmation cohort reports dollars and zero meta share",
			runs: []domain.Run{worker, settledRun("check", domain.RunVerifier, new(domain.ID("c2")), start, end, 0)},
			dossiers: []domain.Dossier{
				confirmed(dossier, end, domain.ConfirmHuman),
				confirmed("c2", end, domain.ConfirmHuman),
			},
			cost: new(2.0), share: new(0.0), costN: 2, shareN: 2,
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
			costReason: "no price declared (1)", shareReason: "no price declared (1)", costN: 1, shareN: 2,
		},
		{
			name:       "no in-window runs",
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "no settled cost", shareReason: "no settled cost", costN: 1,
		},
		{
			name:       "open run excludes its item but leaves priced overhead",
			runs:       append(append([]domain.Run{}, base...), open("still-open", start, new(4.0))),
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "unsettled run (1)", share: new(0.25), costN: 1, shareN: 6,
		},
		{
			name:       "estimated basis is unavailable",
			runs:       []domain.Run{estimated},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "missing run cost (1)", shareReason: "missing run cost (1)", costN: 1, shareN: 1,
		},
		{
			name: "nil cost on a finished run is unavailable",
			runs: []domain.Run{{
				ID: "missing-usage", DossierID: &dossier, Role: domain.RunWorker,
				QueuedAt: start, EndedAt: &end, Outcome: new(domain.RunSucceeded),
			}},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "missing run cost (1)", shareReason: "missing run cost (1)", costN: 1, shareN: 1,
		},
		{
			name: "confirmed item run settled before the window counts in cost_per_confirmed but not meta share",
			runs: []domain.Run{
				worker,
				settledRun("ancient", domain.RunWorker, &dossier, from.Add(-2*day), from.Add(-time.Microsecond), 100),
				{ID: "ancient-open-cost", Role: domain.RunWorker, QueuedAt: from.Add(-3 * day), EndedAt: new(from.Add(-time.Hour))},
			},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(104.0), share: new(0.0), costN: 1, shareN: 1,
		},
		{
			name:     "settlement at the inclusive window start counts",
			runs:     []domain.Run{settledRun("boundary", domain.RunCoordinator, &dossier, from.Add(-day), from, 4)},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0), share: new(1.0), costN: 1, shareN: 1,
		},
		{
			name:       "settlement at the exclusive window end blocks",
			runs:       []domain.Run{settledRun("edge", domain.RunWorker, &dossier, start, now, 4)},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "unsettled run (1)", shareReason: "unsettled run (1)", costN: 1, shareN: 1,
		},
		{
			name:     "run starting at the window end is outside",
			runs:     []domain.Run{worker, open("next", now, nil)},
			dossiers: []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			cost:     new(4.0), share: new(0.0), costN: 1, shareN: 1,
		},
		{
			name:       "open run that started before the window is counted as missing coverage",
			runs:       []domain.Run{worker, open("held", from.Add(-day), nil)},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "unsettled run (1)", share: new(0.0), costN: 1, shareN: 2,
		},
		{
			name:       "run still open at the window end blocks even if it later has a timestamp",
			runs:       []domain.Run{settledRun("straddle", domain.RunWorker, &dossier, start, now.Add(time.Hour), 9)},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "unsettled run (1)", shareReason: "unsettled run (1)", costN: 1, shareN: 1,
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
			name: "unsettled runs are counted together",
			runs: []domain.Run{
				open("run-b", start, nil),
				open("run-a", start, nil),
			},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "unsettled run (2)", shareReason: "unsettled run (2)", costN: 1, shareN: 2,
		},
		{
			name:       "non-finite cost is unavailable",
			runs:       []domain.Run{settledRun("nan", domain.RunWorker, &dossier, start, end, math.NaN())},
			dossiers:   []domain.Dossier{confirmed(dossier, end, domain.ConfirmHuman)},
			costReason: "missing run cost (1)", shareReason: "missing run cost (1)", costN: 1, shareN: 1,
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
			for _, m := range []metrics.Measurement{cost, share} {
				if m.SampleSize > 0 && (m.Ratio == nil || m.Ratio.Denominator != m.SampleSize) {
					t.Errorf("%s coverage = %+v, sample = %d", m.Name, m.Ratio, m.SampleSize)
				}
			}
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
		runs:     []domain.Run{later, earlier, check, measured},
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
	if cost.Ratio == nil || cost.Ratio.Numerator != 1 || cost.Ratio.Denominator != 1 {
		t.Fatalf("coverage = %+v, want 1/1", cost.Ratio)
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
	if conflict.Value != nil || !strings.Contains(conflict.Unavailable, "conflicting prices (1)") {
		t.Fatalf("conflict = %+v, want counted price conflict", conflict)
	}

	fixture.runs = []domain.Run{check}
	deterministic := report()
	assertValue(t, deterministic, 0)
	assertMeasuredAt(t, deterministic, now)
	fixture.runs = append(fixture.runs, interrupted)
	costWithMissing := report()
	if costWithMissing.Reading.Value != nil || costWithMissing.Ratio == nil ||
		costWithMissing.Ratio.Numerator != 0 || costWithMissing.Ratio.Denominator != 1 {
		t.Fatalf("check plus interrupted model run = %+v, want unavailable with 0/1 items priced", costWithMissing)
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

func TestConfirmedItemCostIncludesPriorRoundsAndSupervisor(t *testing.T) {
	window := domain.TimeRange{From: now.Add(-7 * day), To: now}
	before := window.From.Add(-2 * day)
	inWin := now.Add(-day)
	confirmedID := domain.ID("d-confirmed")
	unconfirmedID := domain.ID("d-open")
	supModel := "example-supervisor"
	supPrice := domain.ModelPrice{Output: 2}
	pools := []domain.PoolSnapshot{{
		Runtime:           "claude",
		ModelCapabilities: []domain.ModelCapability{{Name: supModel, Price: &supPrice}},
	}}
	hostedEvent := func(id domain.ID, at time.Time, item domain.ID, model string, outTokens int64) domain.AuditRow {
		return domain.AuditRow{
			EventID: id, Kind: domain.EventHostedTokenUsage, EntityKind: domain.EntityMember, EntityID: "alice", At: at,
			Detail: domain.EventDetail{TokenIncrease: &domain.HostedTokenUsage{
				Session: "s1", Model: model, Item: item,
				Tokens: new(outTokens), TokenParts: domain.TokenParts{Output: new(outTokens)},
			}},
		}
	}

	t.Run("confirmed item runs plus supervisor", func(t *testing.T) {
		fixture := &reader{
			dossiers: []domain.Dossier{confirmed(confirmedID, inWin, domain.ConfirmHuman)},
			runs: []domain.Run{
				settledRun("r-work", domain.RunWorker, &confirmedID, inWin.Add(-time.Hour), inWin, 3),
				settledRun("r-rev", domain.RunReviewer, &confirmedID, inWin.Add(-time.Hour), inWin, 2),
			},
			events: []domain.AuditRow{hostedEvent("ev-sup", inWin, "", supModel, 1_000_000)},
			pools:  pools,
		}
		view, err := metrics.New(&snapshot{reader: fixture}, &fixedClock{at: now}, 0).Efficiency(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		cost := findMetric(t, view, metrics.CostPerConfirmed)
		assertNear(t, "cost", cost.Reading, 7.0)
		if cost.Reading.Basis == nil || *cost.Reading.Basis != domain.BasisEstimated {
			t.Fatalf("basis = %v, want estimated", cost.Reading.Basis)
		}
		if view.SharedSupervisorCost == nil {
			t.Fatal("SharedSupervisorCost = nil, want 2.0")
		}
		assertNear(t, "shared supervisor", *view.SharedSupervisorCost, 2.0)
		if view.SharedSupervisorCost.Basis == nil || *view.SharedSupervisorCost.Basis != domain.BasisEstimated {
			t.Fatalf("shared supervisor basis = %v, want estimated", view.SharedSupervisorCost.Basis)
		}
	})

	t.Run("tied supervisor belongs to item while untied is shared and shown on its own", func(t *testing.T) {
		secondID := domain.ID("d-confirmed-2")
		fixture := &reader{
			dossiers: []domain.Dossier{
				confirmed(confirmedID, inWin, domain.ConfirmHuman),
				confirmed(secondID, inWin, domain.ConfirmHuman),
			},
			runs: []domain.Run{
				settledRun("r-1", domain.RunWorker, &confirmedID, inWin.Add(-time.Hour), inWin, 5),
				settledRun("r-2", domain.RunWorker, &secondID, inWin.Add(-time.Hour), inWin, 5),
			},
			events: []domain.AuditRow{
				hostedEvent("ev-tied", before, confirmedID, supModel, 1_000_000), // $2 tied to confirmedID (before period)
				hostedEvent("ev-shared", inWin, "", supModel, 1_000_000),         // $2 untied in period
				hostedEvent("ev-old-shared", before, "", supModel, 5_000_000),    // $10 untied before period (excluded)
			},
			pools: pools,
		}
		view, err := metrics.New(&snapshot{reader: fixture}, &fixedClock{at: now}, 0).Efficiency(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		// (5 + 5 + 2 tied + 2 shared) / 2 confirmed = 7.0; shared on its own = 2.0.
		cost := findMetric(t, view, metrics.CostPerConfirmed)
		assertNear(t, "cost", cost.Reading, 7.0)
		if view.SharedSupervisorCost == nil {
			t.Fatal("SharedSupervisorCost = nil, want 2.0")
		}
		assertNear(t, "shared supervisor", *view.SharedSupervisorCost, 2.0)
	})

	t.Run("unpriced tied usage excludes the whole item", func(t *testing.T) {
		second := domain.ID("second")
		fixture := &reader{
			dossiers: []domain.Dossier{confirmed(confirmedID, inWin, domain.ConfirmHuman), confirmed(second, inWin, domain.ConfirmHuman)},
			runs: []domain.Run{
				settledRun("first", domain.RunWorker, &confirmedID, inWin, inWin, 5),
				settledRun("second", domain.RunWorker, &second, inWin, inWin, 9),
			},
			events: []domain.AuditRow{
				hostedEvent("tied", before, second, "retired", 1_000_000),
				hostedEvent("shared", inWin, "", supModel, 1_000_000),
				hostedEvent("missing", inWin, "", "retired", 1_000_000),
			},
			pools: pools,
		}
		view, err := metrics.New(&snapshot{reader: fixture}, &fixedClock{at: now}, 0).Efficiency(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		cost := findMetric(t, view, metrics.CostPerConfirmed)
		assertNear(t, "cost", cost.Reading, 6)
		if cost.Ratio == nil || *cost.Ratio != (domain.MetricRatio{Numerator: 1, Denominator: 2}) ||
			cost.Reading.Basis == nil || *cost.Reading.Basis != domain.BasisEstimated ||
			!strings.Contains(cost.Reading.Note, "missing shared supervisor usage") {
			t.Fatalf("cost = %+v", cost)
		}
		assertNear(t, "shared supervisor", *view.SharedSupervisorCost, 2)
	})

	t.Run("rework round before the period", func(t *testing.T) {
		rework := settledRun("r-rework", domain.RunWorker, &confirmedID, before.Add(-time.Hour), before, 3)
		rework.Provenance = new(domain.RunFromRework)
		fixture := &reader{
			dossiers: []domain.Dossier{confirmed(confirmedID, inWin, domain.ConfirmHuman)},
			runs: []domain.Run{
				rework,
				settledRun("r-final", domain.RunWorker, &confirmedID, inWin.Add(-time.Hour), inWin, 2),
			},
		}
		report := read(t, fixture, window)
		cost := get(t, report, metrics.CostPerConfirmed)
		assertValue(t, cost, 5.0)
	})

	t.Run("unconfirmed item excluded from confirmed cost but visible in dossier costs", func(t *testing.T) {
		fixture := &reader{
			dossiers: []domain.Dossier{
				confirmed(confirmedID, inWin, domain.ConfirmHuman),
				{ID: unconfirmedID, State: domain.DossierRunning, CreatedAt: before},
			},
			runs: []domain.Run{
				settledRun("r-conf", domain.RunWorker, &confirmedID, inWin.Add(-time.Hour), inWin, 5),
				settledRun("r-open", domain.RunWorker, &unconfirmedID, inWin.Add(-time.Hour), inWin, 10),
			},
			events: []domain.AuditRow{hostedEvent("ev-sup-open", inWin, unconfirmedID, supModel, 1_000_000)},
			pools:  pools,
		}
		view, err := metrics.New(&snapshot{reader: fixture}, &fixedClock{at: now}, 0).Efficiency(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		cost := findMetric(t, view, metrics.CostPerConfirmed)
		assertNear(t, "cost", cost.Reading, 5.0)
		foundOpen := false
		for _, row := range view.DossierCosts {
			if row.DossierID == unconfirmedID {
				foundOpen = true
				assertNear(t, "open dossier cost", row.CostUSD, 10.0)
			}
		}
		if !foundOpen {
			t.Fatalf("unconfirmed item %s missing from DossierCosts: %+v", unconfirmedID, view.DossierCosts)
		}
	})

	t.Run("no confirmed item", func(t *testing.T) {
		fixture := &reader{
			dossiers: []domain.Dossier{{ID: unconfirmedID, State: domain.DossierRunning, CreatedAt: before}},
			runs:     []domain.Run{settledRun("r-open", domain.RunWorker, &unconfirmedID, inWin.Add(-time.Hour), inWin, 5)},
			events:   []domain.AuditRow{hostedEvent("ev-sup", inWin, "", supModel, 1_000_000)},
			pools:    pools,
		}
		view, err := metrics.New(&snapshot{reader: fixture}, &fixedClock{at: now}, 0).Efficiency(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		cost := findMetric(t, view, metrics.CostPerConfirmed)
		if cost.Reading.Value != nil || !strings.Contains(cost.Reading.Unavailable, "no confirmed dossiers") {
			t.Fatalf("cost = %+v, want unavailable with no confirmed dossiers", cost.Reading)
		}
		if view.SharedSupervisorCost == nil {
			t.Fatal("SharedSupervisorCost = nil, want 2.0 even with no confirmed items")
		}
		assertNear(t, "shared supervisor", *view.SharedSupervisorCost, 2.0)
	})

	t.Run("missing supervisor model price", func(t *testing.T) {
		fixture := &reader{
			dossiers: []domain.Dossier{confirmed(confirmedID, inWin, domain.ConfirmHuman)},
			runs:     []domain.Run{settledRun("r-conf", domain.RunWorker, &confirmedID, inWin.Add(-time.Hour), inWin, 5)},
			events:   []domain.AuditRow{hostedEvent("ev-sup-unpriced", inWin, "", "unpriced-supervisor", 1_000_000)},
		}
		view, err := metrics.New(&snapshot{reader: fixture}, &fixedClock{at: now}, 0).Efficiency(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		cost := findMetric(t, view, metrics.CostPerConfirmed)
		assertNear(t, "cost", cost.Reading, 5)
		if !strings.Contains(cost.Reading.Note, "missing shared supervisor usage") {
			t.Fatalf("cost = %+v, want missing shared supervisor usage", cost.Reading)
		}
		if view.SharedSupervisorCost == nil || view.SharedSupervisorCost.Value != nil ||
			!strings.Contains(view.SharedSupervisorCost.Unavailable, "no price declared (1)") {
			t.Fatalf("SharedSupervisorCost = %+v, want counted missing price", view.SharedSupervisorCost)
		}
	})
}
