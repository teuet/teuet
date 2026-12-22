package webui_test

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// Final UI review (C): numbers are defined once in L0, verified live at 1280 and 390.

// TestMetaOverheadPartsSumToHeadline (requirement 1): every row of Attributable Cost's Objective
// rollup -- named Objectives and the Other residual alike -- divides by the same total settled
// cost meta_overhead_share's own headline divides by, so their Share figures sum back to the
// headline instead of landing short of it.
func TestMetaOverheadPartsSumToHeadline(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	at := eff.AsOf
	for i := range eff.Weight {
		if eff.Weight[i].Name == "meta_overhead_share" {
			eff.Weight[i].Reading = domain.Reading[float64]{Value: ptrFloat(0.30), Basis: eff.Weight[i].Reading.Basis, Freshness: &at}
		}
	}
	eff.MetaOverheadTotals = &domain.MetaOverheadTotals{SettledUSD: 1000, MetaUSD: 300}
	eff.DossierCosts = []domain.DossierCostRow{
		{DossierID: "dos-a", Handle: "d-a", Title: "Dossier A", State: domain.DossierConfirmed, RunCount: 1,
			CostUSD: domain.Measured(400.0, at), MetaUSD: domain.Measured(40.0, at)},
		{DossierID: "dos-b", Handle: "d-b", Title: "Dossier B", State: domain.DossierConfirmed, RunCount: 1,
			CostUSD: domain.Measured(300.0, at), MetaUSD: domain.Measured(60.0, at)},
	}
	goals := domain.GoalsView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Objectives: []domain.ObjectiveProgress{
			{Objective: domain.Objective{ID: "obj-a", Title: "Objective A", Handle: domain.Handle{Handle: "OBJ-A"}}},
			{Objective: domain.Objective{ID: "obj-b", Title: "Objective B", Handle: domain.Handle{Handle: "OBJ-B"}}},
		},
		DAG: []domain.DAGNode{
			{DossierID: "dos-a", Handle: "d-a", ObjectiveID: "obj-a", Title: "Dossier A"},
			{DossierID: "dos-b", Handle: "d-b", ObjectiveID: "obj-b", Title: "Dossier B"},
		},
	}

	base := mock.handler(t)
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, eff) })
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, goals) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-table="objective-rollup"] tr[data-objective-id]`)
	browser.AssertClean(t)

	rows := browser.EvalString(t, `[...document.querySelectorAll('[data-table="objective-rollup"] tr[data-objective-id]')]
		.map((tr) => tr.dataset.objectiveId + '=' + tr.querySelector('[data-share]')?.dataset.share).join(',')`)
	parts := strings.Split(rows, ",")
	if len(parts) < 3 {
		t.Fatalf("objective rollup rows = %q, want at least 3 (two named Objectives plus Other)", rows)
	}
	var sum float64
	byID := map[string]float64{}
	for _, p := range parts {
		kv := strings.SplitN(p, "=", 2)
		v, err := strconv.ParseFloat(kv[1], 64)
		if err != nil {
			t.Fatalf("row %q has no numeric share: %v", p, err)
		}
		byID[kv[0]] = v
		sum += v
	}
	if math.Abs(sum-0.30) > 0.01 {
		t.Errorf("rollup shares sum to %.4f, want the 30%% headline (rows: %q)", sum, rows)
	}
	if math.Abs(byID["obj-a"]-0.04) > 0.005 || math.Abs(byID["obj-b"]-0.06) > 0.005 {
		t.Errorf("named-objective shares = %+v, want obj-a≈0.04 obj-b≈0.06 (one denominator, not each row's own total)", byID)
	}
	if _, ok := byID[""]; !ok {
		t.Errorf("no Other row (empty objective id) absorbing the cost unattributed to a named Objective: %q", rows)
	}
}

// TestAttributableCostRowsDoNotOverlapAtPhone: at 390px, every field of an Attributable Cost
// Objective-rollup row (Objective, Items, Total, Meta, Share) is its own label/value unit -- no
// two cells in the same row occupy overlapping screen space, so a value never draws over another
// row's label (e.g. "Total $645.15 Meta $4.97" over "Meta share").
func TestAttributableCostRowsDoNotOverlapAtPhone(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	at := eff.AsOf
	eff.MetaOverheadTotals = &domain.MetaOverheadTotals{SettledUSD: 1000, MetaUSD: 271}
	// Wide dollar figures: a fixed 15% column width (table-layout:fixed) is narrower than these
	// figures render at, so -- unless every field wraps onto its own line -- a long number's
	// rendered text overflows its own cell's box, past the 14px gap, and draws over the next
	// cell's box (e.g. "Total $645.15 Meta $4.97" over "Meta share").
	eff.DossierCosts = []domain.DossierCostRow{
		{DossierID: "dos-a", Handle: "d-a", Title: "Dossier A", State: domain.DossierConfirmed, RunCount: 1,
			CostUSD: domain.Measured(645.15, at), MetaUSD: domain.Measured(4.97, at)},
		{DossierID: "dos-b", Handle: "d-b", Title: "Dossier B", State: domain.DossierConfirmed, RunCount: 1,
			CostUSD: domain.Measured(123456.78, at), MetaUSD: domain.Measured(17000.50, at)},
	}
	goals := domain.GoalsView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Objectives: []domain.ObjectiveProgress{
			{Objective: domain.Objective{ID: "obj-a", Title: "Objective A", Handle: domain.Handle{Handle: "OBJ-A"}}},
			{Objective: domain.Objective{ID: "obj-b", Title: "Objective B", Handle: domain.Handle{Handle: "OBJ-B"}}},
		},
		DAG: []domain.DAGNode{
			{DossierID: "dos-a", Handle: "d-a", ObjectiveID: "obj-a", Title: "Dossier A"},
			{DossierID: "dos-b", Handle: "d-b", ObjectiveID: "obj-b", Title: "Dossier B"},
		},
	}
	// A real shell (real index.html, carrying the viewport meta tag mobile emulation needs) --
	// mock.handler(t)'s own test shell has no such tag and the goals/efficiency views it serves
	// by default don't carry this fixture's Objective mapping, so both are overridden here.
	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	mux.Handle("/api/", mock.handler(t))
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, eff) })
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, goals) })
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 900, true)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-table="objective-rollup"] tr[data-objective-id]`)
	browser.AssertClean(t)

	if got := browser.EvalInt(t, `document.documentElement.scrollWidth`); got > 390 {
		t.Errorf("page overflows at 390px: %d (objective-rollup rows are not wrapping as label/value units)", got)
	}

	// A cell's own box (getBoundingClientRect) only reports its fixed 15%-width column -- not
	// whether a long number's rendered text actually overflows that box into a neighbor, so this
	// measures each cell's rendered content extent (Range.getBoundingClientRect) against every
	// other cell's own box in the same row.
	overlaps := browser.EvalInt(t, `(() => {
		const contentRect = (td) => { const r = document.createRange(); r.selectNodeContents(td); return r.getBoundingClientRect(); };
		let n = 0;
		for (const tr of document.querySelectorAll('[data-table="objective-rollup"] tr[data-objective-id]')) {
			const cells = [...tr.children];
			for (let i = 0; i < cells.length; i++) {
				for (let j = 0; j < cells.length; j++) {
					if (i === j) continue;
					const a = contentRect(cells[i]), b = cells[j].getBoundingClientRect();
					if (a.width === 0 || b.width === 0) continue;
					const intersects = a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom;
					if (intersects) n++;
				}
			}
		}
		return n;
	})()`)
	if overlaps != 0 {
		t.Errorf("at 390px, %d pair(s) of cells' rendered content overlaps a sibling cell's box in an objective-rollup row, want 0", overlaps)
	}
}

// TestMetaOverheadPerObjectiveSumsToHeadline: the per-objective breakdown reads as a share of the
// window's total settled cost -- its own column header says so -- and, named Objectives plus the
// unattributed Other row together, sums back to the meta_overhead_share headline (SPEC §13.3):
// the headline and the parts share one denominator and one run set, computed once in L0.
func TestMetaOverheadPerObjectiveSumsToHeadline(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	at := eff.AsOf
	for i := range eff.Weight {
		if eff.Weight[i].Name == "meta_overhead_share" {
			eff.Weight[i].Reading = domain.Reading[float64]{Value: ptrFloat(0.271), Basis: eff.Weight[i].Reading.Basis, Freshness: &at}
		}
	}
	eff.MetaOverheadTotals = &domain.MetaOverheadTotals{SettledUSD: 1000, MetaUSD: 271}
	eff.DossierCosts = []domain.DossierCostRow{
		{DossierID: "dos-a", Handle: "d-a", Title: "Dossier A", State: domain.DossierConfirmed, RunCount: 1,
			CostUSD: domain.Measured(200.0, at), MetaUSD: domain.Measured(2.0, at)},
		{DossierID: "dos-b", Handle: "d-b", Title: "Dossier B", State: domain.DossierConfirmed, RunCount: 1,
			CostUSD: domain.Measured(200.0, at), MetaUSD: domain.Measured(17.0, at)},
	}
	goals := domain.GoalsView{
		ContractVersion: domain.ReadContractVersion, AsOf: at,
		Objectives: []domain.ObjectiveProgress{
			{Objective: domain.Objective{ID: "obj-a", Title: "Objective A", Handle: domain.Handle{Handle: "OBJ-A"}}},
			{Objective: domain.Objective{ID: "obj-b", Title: "Objective B", Handle: domain.Handle{Handle: "OBJ-B"}}},
		},
		DAG: []domain.DAGNode{
			{DossierID: "dos-a", Handle: "d-a", ObjectiveID: "obj-a", Title: "Dossier A"},
			{DossierID: "dos-b", Handle: "d-b", ObjectiveID: "obj-b", Title: "Dossier B"},
		},
	}

	base := mock.handler(t)
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, eff) })
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, goals) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-table="objective-rollup"] tr[data-objective-id]`)
	browser.AssertClean(t)

	// The column itself reads as a share of the total, not an ambiguous "Meta share" a reader
	// could mistake for a share of that row's own total.
	header := browser.EvalString(t, `document.querySelector('[data-table="objective-rollup"] thead th:last-child').textContent`)
	if !strings.Contains(strings.ToLower(header), "of total") {
		t.Errorf("objective-rollup share header = %q, want it to read as a share of the total", header)
	}

	rows := browser.EvalString(t, `[...document.querySelectorAll('[data-table="objective-rollup"] tr[data-objective-id]')]
		.map((tr) => tr.dataset.objectiveId + '=' + tr.querySelector('[data-share]')?.dataset.share).join(',')`)
	parts := strings.Split(rows, ",")
	if len(parts) < 3 {
		t.Fatalf("objective rollup rows = %q, want at least 3 (two named Objectives plus Other)", rows)
	}
	var sum float64
	byID := map[string]float64{}
	for _, p := range parts {
		kv := strings.SplitN(p, "=", 2)
		v, err := strconv.ParseFloat(kv[1], 64)
		if err != nil {
			t.Fatalf("row %q has no numeric share: %v", p, err)
		}
		byID[kv[0]] = v
		sum += v
	}
	if math.Abs(sum-0.271) > 0.01 {
		t.Errorf("rollup shares sum to %.4f, want the 27.1%% headline (rows: %q)", sum, rows)
	}
	if math.Abs(byID["obj-a"]-0.002) > 0.001 || math.Abs(byID["obj-b"]-0.017) > 0.001 {
		t.Errorf("named-objective shares = %+v, want obj-a≈0.002 obj-b≈0.017 (one denominator, not each row's own total)", byID)
	}
	if _, ok := byID[""]; !ok {
		t.Errorf("no Other row (empty objective id) absorbing the cost unattributed to a named Objective: %q", rows)
	}
}

// TestProfilesGroupByTaskTypeOnly: Model profiles groups strictly by a dossier's task_type --
// never a routing context tag such as a language -- and every dossier with no task_type set
// falls under one "other" row, listed last, not sorted in wherever it lands alphabetically.
func TestProfilesGroupByTaskTypeOnly(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		at := view.AsOf
		all := domain.ProfileWorkType{WorkType: "all", Runs: 3, SuccessRate: domain.Measured(.5, at), ReworkRate: domain.Measured(.5, at), MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: domain.Measured(1.5, at)}
		frontend := domain.ProfileWorkType{WorkType: "frontend", Runs: 1, SuccessRate: domain.Measured(.92, at), ReworkRate: domain.Measured(.08, at), MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: domain.Measured(1.5, at)}
		other := frontend
		other.WorkType = "other"
		view.Profiles = []domain.ModelProfile{{Runtime: "claude", Model: "sonnet", Effort: "medium", Runs: 3, ByWorkType: []domain.ProfileWorkType{all, frontend, other}}}
		view.ProfilesTotal = domain.ListCount{Total: 1}
		return view
	})
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chrome)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `.profile-table tbody tr`)
	browser.AssertClean(t)

	types := browser.EvalString(t, `[...document.querySelectorAll('.profile-table tbody tr .profile-type')].map((td) => td.textContent.trim()).join(',')`)
	gotParts := strings.Split(types, ",")
	if len(gotParts) != 3 || gotParts[0] != "All types" || gotParts[1] != "frontend" || gotParts[2] != "Other" {
		t.Errorf("profile-type column = %q, want [All types, frontend, Other] in that order (other last, never \"Unspecified\")", types)
	}
	if strings.Contains(types, "Unspecified") {
		t.Errorf("profile-type column = %q, must not still read \"Unspecified\"", types)
	}
}

// TestEffectiveWindowShownInText (requirement 2): when the ledger's recorded history is shorter
// than a headline's own requested window, the effective window actually behind the number is
// named in visible page text on both Fleet and Insights -- never only a title attribute a mouse
// has to hover to see.
func TestEffectiveWindowShownInText(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	t.Run("fleet", func(t *testing.T) {
		view := fleetFixture(true)
		cost, measured := 7.14, domain.BasisMeasured
		var served atomic.Pointer[domain.NowView]
		served.Store(&view)
		srv := fleetShell(t, &served, func(mux *http.ServeMux) {
			mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, domain.TeamView{
					ContractVersion: domain.ReadContractVersion, AsOf: view.AsOf,
					CostPerConfirmedItem: domain.Reading[float64]{Value: &cost, Basis: &measured, Freshness: &view.AsOf},
					CostWindowDays:       7, CostWindowAllHistory: true,
				})
			})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/fleet")
		browser.WaitSelector(t, `.fleet-cost`)
		browser.Wait(t, `document.querySelector('.fleet-cost').textContent.includes('$7.14')`)
		got := browser.EvalString(t, `document.querySelector('.fleet-cost').textContent`)
		if !strings.Contains(got, "7") || !strings.Contains(got, "all history") {
			t.Errorf("fleet cost line = %q, want the effective 7d window and \"all history\" in visible text", got)
		}
		browser.AssertClean(t)
	})

	t.Run("insights", func(t *testing.T) {
		mock := newGovMockState()
		asOf := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
		since := asOf.Add(-7 * 24 * time.Hour)
		srv := insightsServer(t, func(int) domain.EfficiencyView {
			eff := liveShapedEfficiency(mock.efficiency)
			eff.AsOf = asOf
			eff.HistorySince = &since
			return eff
		})
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.WaitSelector(t, `[data-view="efficiency"]`)
		browser.Wait(t, `document.querySelector('[data-key="window-note"]').textContent.trim() !== ''`)
		got := browser.EvalString(t, `document.querySelector('[data-key="window-note"]').textContent`)
		if !strings.Contains(got, "7") || !strings.Contains(got, "all history") {
			t.Errorf("insights window note = %q, want the effective 7d window and \"all history\" in visible text", got)
		}
		// Never only in a tooltip: the active window button also carries the reason as its title,
		// but the note above must carry the same information as plain text a reader need not hover for.
		if browser.EvalString(t, `document.querySelector('[data-key="window-note"]').tagName`) == "" {
			t.Fatal("window note node missing")
		}
		browser.AssertClean(t)
	})
}

// TestEvidenceCountsLabelled (requirement 3): a bare "evidence (n)" never stands with no
// definition of what n counts; every such control on Efficiency and Evolution names its unit.
func TestEvidenceCountsLabelled(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	asOf := mock.efficiency.AsOf

	t.Run("efficiency", func(t *testing.T) {
		srv := insightsServer(t, func(int) domain.EfficiencyView {
			eff := liveShapedEfficiency(mock.efficiency)
			eff.Evidence = domain.Evidence{EventIDs: eventIDs(9569), ArtifactHashes: []domain.Hash{}}
			return eff
		})
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.WaitSelector(t, `[data-key="footer"] .evidence-link`)
		got := browser.EvalString(t, `document.querySelector('[data-key="footer"] .evidence-link').getAttribute('aria-label') || document.querySelector('[data-key="footer"] .evidence-link').textContent`)
		if !strings.Contains(got, "9569 events") {
			t.Errorf("efficiency evidence label = %q, want it to name 9569 events", got)
		}
		browser.AssertClean(t)
	})

	t.Run("evolution", func(t *testing.T) {
		base := mock.handler(t)
		mux := http.NewServeMux()
		mux.Handle("/", base)
		mux.HandleFunc("/api/v1/views/evolution", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, http.StatusOK, domain.EvolutionView{
				ContractVersion: domain.ReadContractVersion, AsOf: asOf,
				Evidence: domain.Evidence{EventIDs: eventIDs(2369), ArtifactHashes: []domain.Hash{}},
			})
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/insights/evolution")
		browser.WaitSelector(t, `[data-key="meta"] .evidence-link`)
		got := browser.EvalString(t, `document.querySelector('[data-key="meta"] .evidence-link').textContent`)
		if !strings.Contains(got, "2369 events") {
			t.Errorf("evolution evidence label = %q, want it to name 2369 events", got)
		}
		browser.AssertClean(t)
	})
}

// TestCostNumbersNeverWrap (requirement 4, browser at 390): a dollar figure in Attributable Cost
// never wraps mid-number at phone width; every numeric cell stays on one line with tabular digits.
func TestCostNumbersNeverWrap(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		eff := liveShapedEfficiency(mock.efficiency)
		at := eff.AsOf
		eff.DossierCosts = []domain.DossierCostRow{
			{DossierID: "dos-wide", Handle: "d-wide", Title: "A dossier with a long attributable cost figure", State: domain.DossierConfirmed, RunCount: 3,
				CostUSD: domain.Measured(647.23, at), MetaUSD: domain.Measured(47.23, at)},
		}
		return eff
	})
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-table="top-items"] td.num`)
	browser.AssertClean(t)

	bad := browser.EvalString(t, `[...document.querySelectorAll('.insights-body .num, .insights-body .tabular')]
		.filter((n) => !n.querySelector('.reading-unavail'))
		.filter((n) => getComputedStyle(n).whiteSpace !== 'nowrap')
		.map((n) => n.textContent.trim()).join('; ')`)
	if bad != "" {
		t.Errorf("numeric cells without white-space:nowrap at 390px: %s", bad)
	}
	if got := browser.EvalInt(t, `document.documentElement.scrollWidth`); got > 390 {
		t.Errorf("page overflows at 390px: %d", got)
	}
	text := browser.EvalString(t, `document.querySelector('[data-table="top-items"]').textContent`)
	if !strings.Contains(text, "$647.23") || !strings.Contains(text, "$47.23") {
		t.Errorf("top-items text = %q, want the full $647.23 and $47.23 figures intact", text)
	}
}

// TestEmptyMetricColumnsHidden (requirement 5): a Delta or Target column with nothing in any of a
// table's rows is dropped from that table, not printed as dead width; a column some row can fill
// still renders.
func TestEmptyMetricColumnsHidden(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		eff := liveShapedEfficiency(mock.efficiency)
		at := eff.AsOf
		measured := domain.BasisMeasured
		// Diagnostic/autonomy metrics: no numeric cap defined for any of them, and no prior-window
		// reading, so neither Delta nor Target has anything to show for this table.
		eff.Diagnostic = []domain.MetricReading{
			{Name: "human_interventions_per_confirmed", Category: "diagnostic", Reading: domain.Reading[float64]{Value: ptrFloat(1.9), Basis: &measured, Freshness: &at}, SampleSize: 21, Evidence: domain.EmptyEvidence()},
			{Name: "ai_decision_overturn_rate", Category: "diagnostic", Reading: domain.Reading[float64]{Value: ptrFloat(0.1), Basis: &measured, Freshness: &at}, SampleSize: 21, Evidence: domain.EmptyEvidence()},
		}
		// Weight/cost metrics: meta_overhead_share carries a defined cap (15%), so its table keeps a Target column.
		for i := range eff.Weight {
			if eff.Weight[i].Name == "meta_overhead_share" {
				eff.Weight[i].Prior = domain.Reading[float64]{}
			}
		}
		return eff
	})
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-metric="human_interventions_per_confirmed"]`)
	browser.AssertClean(t)

	autonomyCols := browser.EvalString(t, `document.querySelector('[data-metric="human_interventions_per_confirmed"]').closest('table').dataset.cols`)
	if strings.Contains(autonomyCols, "delta") || strings.Contains(autonomyCols, "target") {
		t.Errorf("autonomy table columns = %q, want neither delta nor target (no row has either)", autonomyCols)
	}
	autonomyHeadN := browser.EvalInt(t, `document.querySelector('[data-metric="human_interventions_per_confirmed"]').closest('table').querySelectorAll('thead th').length`)
	if autonomyHeadN != 3 {
		t.Errorf("autonomy table header cells = %d, want 3 (metric, value, n)", autonomyHeadN)
	}

	weightCols := browser.EvalString(t, `document.querySelector('[data-metric="meta_overhead_share"]').closest('table').dataset.cols`)
	if !strings.Contains(weightCols, "target") {
		t.Errorf("weight table columns = %q, want target (meta_overhead_share has a defined cap)", weightCols)
	}
}

// TestModelProfilesTableOneRowPerProfileAndType (requirement 6): the Model profiles table renders
// one row per (profile, task type), the task-type label prints once per row rather than under
// every metric column, the all-types summary row is labelled "all", and grouping is by task type
// only -- a routing context tag such as a language never becomes its own row.
func TestModelProfilesTableOneRowPerProfileAndType(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		at := view.AsOf
		all := domain.ProfileWorkType{WorkType: "all", Worker: true, Complexity: domain.ComplexityS, Runs: 50, SuccessRate: domain.Measured(.5, at), ReworkRate: domain.Measured(.5, at), MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: domain.Measured(1.5, at)}
		bugfix := domain.ProfileWorkType{WorkType: "bugfix", Worker: true, Complexity: domain.ComplexityS, Runs: 25, SuccessRate: domain.Measured(.92, at), ReworkRate: domain.Measured(.08, at), MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: domain.Measured(1.5, at)}
		docs := bugfix
		docs.WorkType, docs.Complexity = "docs", domain.ComplexityM
		view.Profiles = []domain.ModelProfile{{Runtime: "claude", Model: "sonnet", Effort: "medium", Runs: 50, DeclaredCostShare: domain.Measured(.25, at), ByWorkType: []domain.ProfileWorkType{all, bugfix, docs}}}
		view.ProfilesTotal = domain.ListCount{Total: 1}
		return view
	})
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chrome)
	for _, tc := range []struct {
		width  int
		mobile bool
	}{{1280, false}, {390, true}} {
		setViewport(t, browser, tc.width, 900, tc.mobile)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.WaitSelector(t, `.profile-table tbody tr`)

		if got := browser.EvalInt(t, `document.querySelectorAll('.profile-table tbody tr').length`); got != 3 {
			t.Fatalf("at %dpx, profile rows = %d, want 3 (all, bugfix, docs)", tc.width, got)
		}
		// "bugfix" prints exactly once per its row (its own task-type cell), never once per metric column.
		if got := browser.EvalInt(t, `[...document.querySelectorAll('.profile-table tbody tr')].reduce((n, tr) => n + (tr.textContent.match(/bugfix/g) || []).length, 0)`); got != 1 {
			t.Errorf("at %dpx, \"bugfix\" occurrences across the table = %d, want exactly 1", tc.width, got)
		}
		if got := browser.EvalString(t, `document.querySelector('.profile-table tbody tr:first-child').textContent`); !strings.Contains(got, "All types") {
			t.Errorf("at %dpx, first row = %q, want it labelled \"All types\"", tc.width, got)
		}
		if got := browser.EvalString(t, `document.querySelector('.profile-table tbody tr:nth-child(2) .profile-type').textContent`); got != "bugfix · S" {
			t.Errorf("at %dpx, worker task label = %q, want bugfix · S", tc.width, got)
		}
		if got := browser.EvalString(t, `document.querySelector('.profile-table td[data-label="Declared cost share"]').textContent`); got != "25.0%" {
			t.Errorf("at %dpx, declared cost share = %q, want 25.0%%", tc.width, got)
		}
		browser.WaitSelector(t, `.profile-table td[data-label="First pass"]`)
		if tc.mobile {
			if width := browser.EvalInt(t, `document.documentElement.scrollWidth`); width > tc.width {
				t.Errorf("page overflows at %dpx: %d", tc.width, width)
			}
		}
		browser.AssertClean(t)
	}
}
