package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// Each test below checks that a view reads honestly off the data it is given: a cost or quota figure
// is either the real measured reading or omitted/explained, never a placeholder, and the right status
// glyph is used for an item whose state has already moved past the verdict shown.

// TestFleetSpendLineOmitsCappedReference: a capped budget prints nothing on the spend line --
// never a dollar figure derived from the reference cap (SPEC; cost never gates), and never a
// label with no value (K7). The real cost-per-item figure lives on Insights' own verdict strip;
// Fleet does not fetch the Efficiency view to borrow it (see TestFleetDoesNotRequestEfficiencyView).
func TestFleetSpendLineOmitsCappedReference(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	view.BudgetCapped = true
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
	browser.Wait(t, `document.querySelector('.fleet-budget').dataset.mode !== 'loading'`)
	browser.AssertClean(t)

	budget := browser.EvalString(t, `document.querySelector('.fleet-budget').textContent`)
	if budget != "" {
		t.Errorf("budget line = %q, want it omitted for a capped budget", budget)
	}
}

// TestFleetWorkerRowSeparatorSpacing: a worker row's "handle · title · stage" separators
// render with visible space on both sides. display:flex puts each of fleet-title/fleet-stage in its
// own flex item, so with white-space: nowrap a UA trims the separator's own leading space (it sits at
// that item's own line start), printing "handle· title" with no gap before "·" even though the DOM
// text itself always held one (textContent-only checks miss this -- it is a rendering defect).
func TestFleetWorkerRowSeparatorSpacing(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	view := fleetFixture(true)
	var served atomic.Pointer[domain.NowView]
	served.Store(&view)
	srv := fleetShell(t, &served)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/fleet")
	browser.WaitSelector(t, `[data-view="fleet"] .fleet-worker a.fleet-item`)
	browser.AssertClean(t)

	got := browser.EvalString(t, `(() => {
		const link = document.querySelector('[data-view="fleet"] .fleet-worker a.fleet-item');
		// Each separator is its own .fleet-sep node: measure the "·" inside it against the piece before it.
		const gaps = [...link.querySelectorAll('.fleet-sep')].map((sep) => {
			const tn = sep.firstChild;
			const idx = tn.data.indexOf('·');
			const r = document.createRange();
			r.setStart(tn, idx);
			r.setEnd(tn, idx + 1);
			return r.getBoundingClientRect().left - sep.previousElementSibling.getBoundingClientRect().right;
		});
		return gaps.join(',');
	})()`)
	parts := strings.Split(got, ",")
	if len(parts) != 2 {
		t.Fatalf("unexpected separator gap result: %q", got)
	}
	for i, label := range []string{"handle -> title", "title -> stage"} {
		gap, err := strconv.ParseFloat(parts[i], 64)
		if err != nil {
			t.Fatalf("separator gap %s not a number: %q", label, got)
		}
		if gap < 1.0 {
			t.Errorf("separator gap %s = %.2fpx, want a visible space (>=1px) before the ·, got %q", label, gap, got)
		}
	}
}

// boardWithConfirmedRow builds a one-dossier BoardView whose single row is State: confirmed, for the
// landed-approval override below.
func boardWithConfirmedRow(dossierID, handle, title string) *domain.BoardView {
	return &domain.BoardView{ContractVersion: domain.ReadContractVersion, Lanes: []domain.BoardLane{{
		KeyResults: []domain.BoardKR{{Rows: []domain.BoardCell{
			{DossierID: domain.ID(dossierID), Handle: handle, Title: title, State: domain.DossierConfirmed},
		}}},
	}}}
}

// TestActivityConfirmLandedItemReadsLanded: a plain "approve" verdict decision (the kernel
// did not pair it with the landing within its window) whose item is already confirmed on the Board
// reads and glyphs as a landing ("✓ Landed"), not the generic KR/objective "◆ Approved" --
// ◆ is reserved for KR/objective changes, never a delivery that in fact landed.
func TestActivityConfirmLandedItemReadsLanded(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	board := boardWithConfirmedRow("d-O3.KR1.W5", "O3.KR1.W5", "Ship the thing")
	var served atomic.Pointer[domain.TeamView]
	served.Store(feedView(feedLine("approve-1", "approve", time.Minute, "O3.KR1.W5")))
	srv := activityShell(t, &served, board)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/activity")
	browser.WaitSelector(t, `.feed-entry`)
	browser.AssertClean(t)

	glyph := browser.EvalString(t, `document.querySelector('.feed-entry .feed-glyph').textContent`)
	verbs := browser.EvalString(t, `document.querySelector('.feed-entry .feed-verbs').textContent`)
	if glyph != "✓" {
		t.Errorf("glyph = %q, want ✓ (landed) for an approve verdict whose item is already confirmed", glyph)
	}
	if !strings.Contains(verbs, "Landed") || strings.Contains(verbs, "Approved") {
		t.Errorf("verbs = %q, want \"Landed\", not \"Approved\"", verbs)
	}
}

// TestEfficiencyObjectiveCostKeepsUnavailable: the per-Objective cost rollup never folds
// an unmeasured item's cost into the total as a silent $0: an Objective with only unmeasured items
// shows no figure (with the reason), and one with a mix shows the measured total labelled with its
// coverage, not an understated grand total.
func TestEfficiencyObjectiveCostKeepsUnavailable(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := mock.efficiency
	now := eff.AsOf
	measured := domain.BasisMeasured
	reading := func(v float64) domain.Reading[float64] {
		return domain.Reading[float64]{Value: ptrFloat(v), Basis: &measured, Freshness: &now}
	}
	unavail := domain.Unavailable[float64]("run cost not reported", now)

	eff.DossierCosts = []domain.DossierCostRow{
		{DossierID: "dos-1", Handle: "O1.KR1.W1", State: domain.DossierConfirmed, CostUSD: reading(10), MetaUSD: reading(1), RunCount: 2},
		{DossierID: "dos-2", Handle: "O1.KR1.W2", State: domain.DossierConfirmed, CostUSD: unavail, MetaUSD: unavail, RunCount: 1},
		{DossierID: "dos-3", Handle: "O2.KR1.W1", State: domain.DossierConfirmed, CostUSD: unavail, MetaUSD: unavail, RunCount: 1},
	}
	goals := domain.GoalsView{ContractVersion: domain.ReadContractVersion, AsOf: now, DAG: []domain.DAGNode{
		{DossierID: "dos-1", Handle: "O1.KR1.W1", ObjectiveID: "obj-1", Goal: "g1"},
		{DossierID: "dos-2", Handle: "O1.KR1.W2", ObjectiveID: "obj-1", Goal: "g2"},
		{DossierID: "dos-3", Handle: "O2.KR1.W1", ObjectiveID: "obj-2", Goal: "g3"},
	}, Objectives: []domain.ObjectiveProgress{
		{Objective: domain.Objective{ID: "obj-1", Title: "Objective one", Handle: domain.Handle{Handle: "O1"}}},
		{Objective: domain.Objective{ID: "obj-2", Title: "Objective two", Handle: domain.Handle{Handle: "O2"}}},
	}}

	inner := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	mux := http.NewServeMux()
	mux.Handle("/", inner.Config.Handler)
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, goals) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-table="objective-rollup"] tbody tr`)
	browser.AssertClean(t)

	obj1 := browser.EvalString(t, `document.querySelector('[data-objective-id="obj-1"]').textContent`)
	if !strings.Contains(obj1, "$10.00") {
		t.Errorf("obj-1 rollup row = %q, want the measured $10.00 total", obj1)
	}
	// The coverage sentence never sits inline in the Total cell (it would squeeze and misalign
	// the row); the cell carries a short marker instead, with the full count in its title attribute and the
	// table's own footnote.
	coverageTitle := browser.EvalString(t, `document.querySelector('[data-objective-id="obj-1"] .cost-partial').title`)
	if !strings.Contains(coverageTitle, "1 of 2 items measured") {
		t.Errorf("obj-1 total cell title = %q, want the coverage note (1 of 2 items measured)", coverageTitle)
	}

	obj2 := browser.EvalString(t, `document.querySelector('[data-objective-id="obj-2"]').textContent`)
	if strings.Contains(obj2, "$0.00") {
		t.Errorf("obj-2 rollup row = %q, an all-unavailable Objective must never show $0.00", obj2)
	}
	if !strings.Contains(obj2, "run cost not reported") {
		t.Errorf("obj-2 rollup row = %q, want the unavailable reason instead of a figure", obj2)
	}
}

// TestFleetHeadlineShowsUnavailableReasonAndStaleness: when the quota reading itself is
// unavailable (no pool contributed to the aggregate, e.g. reason no_closed_pools), the sentence names
// the kernel's own reason plainly instead of the fixed "no pools reported" that printed regardless of
// why. A stale minimum states its own age rather than reading like a live percent.
func TestFleetHeadlineShowsUnavailableReasonAndStaleness(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	// allPoolsMeasured replaces fleetFixture's default pools (one measured, one unavailable -- which
	// would otherwise take the "quota unknown on N pools" branch first) with pools that all have a
	// remaining-fraction reading, so the sentence actually exercises the quota clause below.
	allPoolsMeasured := func(view *domain.NowView) {
		frac := 0.9
		measured := domain.BasisMeasured
		view.Pools = domain.Measured([]domain.PoolSnapshot{
			{ID: "pool-1", NodeID: "node-1", Runtime: "claude-code", Circuit: domain.CircuitClosed,
				RemainingFraction: domain.Reading[float64]{Value: &frac, Freshness: &view.AsOf, Basis: &measured},
				RemainingUnits:    domain.Unavailable[int]("units unavailable", view.AsOf), UpdatedAt: view.AsOf},
		}, view.AsOf)
	}

	t.Run("unavailable reason", func(t *testing.T) {
		view := fleetFixture(true)
		allPoolsMeasured(&view)
		view.Quota = domain.Unavailable[float64]("no_closed_pools", view.AsOf)
		var served atomic.Pointer[domain.NowView]
		served.Store(&view)
		srv := fleetShell(t, &served)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/fleet")
		browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
		browser.AssertClean(t)

		sentence := browser.EvalString(t, `document.querySelector('.fleet-sentence').textContent`)
		if !strings.Contains(sentence, "no pool is currently usable") {
			t.Errorf("sentence = %q, want the kernel's own reason (no pool is currently usable)", sentence)
		}
		if strings.Contains(sentence, "no pools reported") {
			t.Errorf("sentence = %q, must not fall back to the generic \"no pools reported\" text", sentence)
		}
	})

	t.Run("stale minimum", func(t *testing.T) {
		view := fleetFixture(true)
		allPoolsMeasured(&view)
		frac := 0.42
		measured := domain.BasisMeasured
		old := view.AsOf.Add(-3 * time.Hour)
		view.Quota = domain.Reading[float64]{Value: &frac, Freshness: &old, Basis: &measured, Stale: true}
		var served atomic.Pointer[domain.NowView]
		served.Store(&view)
		srv := fleetShell(t, &served)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		browser := cdp.Start(t, ctx, chromeBin)
		browser.Navigate(t, srv.URL+"/#/fleet")
		browser.WaitSelector(t, `[data-view="fleet"] .fleet-online .blk`)
		browser.AssertClean(t)

		sentence := browser.EvalString(t, `document.querySelector('.fleet-sentence').textContent`)
		if !strings.Contains(sentence, "42%") {
			t.Errorf("sentence = %q, want the stale quota's own percent (42%%)", sentence)
		}
		if !strings.Contains(sentence, "ago") {
			t.Errorf("sentence = %q, want the stale reading's age, not a bare current-looking percent", sentence)
		}
	})
}

func TestEfficiencyWrongShareAtDesktopAndPhoneWidths(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		eff := newGovMockState().efficiency
		eff.AuditHealth.WrongShare = domain.WrongShare{
			Reviewed: 3, Wrong: 1, Dismissed: 1,
			Share: domain.Measured(1.0/3, eff.AsOf), Low: ptrFloat(.061), High: ptrFloat(.792),
			NamedDossiers: []domain.ID{"dos-1"},
		}
		return eff
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	page := cdp.Start(t, ctx, chromeBin)
	for _, width := range []int{1280, 390} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			setViewport(t, page, width, 900, width == 390)
			page.Navigate(t, srv.URL+"/#/insights/efficiency")
			page.WaitSelector(t, ".wrong-share-line")
			line := page.EvalString(t, `document.querySelector('.wrong-share-line').textContent`)
			for _, want := range []string{"Reviewed 3", "judged wrong 1", "dismissed by the L3 1", "Share 33%", "95% interval 6% to 79%"} {
				if !strings.Contains(line, want) {
					t.Errorf("line %q lacks %q", line, want)
				}
			}
			link := page.EvalString(t, `(() => {
				const a = document.querySelector('[data-metric="wrong_share"] a');
				return a ? a.getAttribute('href') + ' ' + a.textContent : '';
			})()`)
			if link != "#/dossier/dos-1 dos-1" {
				t.Errorf("wrong item link = %q", link)
			}
			layout := page.EvalString(t, `(() => {
				const r = document.querySelector('.wrong-share-line').getBoundingClientRect();
				return String(r.width > 0 && r.height > 0 && r.left >= 0 && r.right <= innerWidth);
			})()`)
			if layout != "true" {
				t.Errorf("wrong-share line does not fit viewport: %q", layout)
			}
			page.AssertClean(t)
		})
	}
}
