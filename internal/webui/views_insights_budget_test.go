package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// TestInsightsCostRollupTopTenAndPageBudget: with a live-size fixture (150 items under 5 objectives) the
// cost section is a per-Objective rollup plus the ten dearest items, never one block per item; no
// "measured" pill appears; the trajectory SVG scales to its container; the page stays within budget.
func TestInsightsCostRollupTopTenAndPageBudget(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	now := eff.AsOf
	measured := domain.BasisMeasured
	reading := func(v float64) domain.Reading[float64] {
		return domain.Reading[float64]{Value: ptrFloat(v), Basis: &measured, Freshness: &now}
	}
	const objectives, items = 5, 150
	goals := domain.GoalsView{ContractVersion: domain.ReadContractVersion, AsOf: now, DAG: []domain.DAGNode{}}
	for o := 1; o <= objectives; o++ {
		goals.Objectives = append(goals.Objectives, domain.ObjectiveProgress{Objective: domain.Objective{ID: domain.ID(fmt.Sprintf("obj-%d", o)), Title: fmt.Sprintf("Objective title %d", o), Handle: domain.Handle{Handle: fmt.Sprintf("O%d", o)}}})
	}
	eff.DossierCosts = nil
	for i := 0; i < items; i++ {
		id := domain.ID(fmt.Sprintf("dos-%03d", i))
		goals.DAG = append(goals.DAG, domain.DAGNode{DossierID: id, Handle: fmt.Sprintf("O%d.KR1.W%d", i%objectives+1, i), Goal: fmt.Sprintf("Work item number %d", i), ObjectiveID: domain.ID(fmt.Sprintf("obj-%d", i%objectives+1)), State: domain.DossierConfirmed})
		eff.DossierCosts = append(eff.DossierCosts, domain.DossierCostRow{DossierID: id, State: domain.DossierConfirmed, CostUSD: reading(float64(i) + 1), MetaUSD: reading(float64(i) / 4), RunCount: i%7 + 1})
	}

	inner := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	mux := http.NewServeMux()
	mux.Handle("/", inner.Config.Handler)
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, goals) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	height := func() int { n, _ := strconv.Atoi(js(`return document.documentElement.scrollHeight`)); return n }

	for _, vp := range []struct{ width, budget int }{{1280, 3000}, {390, 5000}} {
		browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": vp.width, "height": 900, "deviceScaleFactor": 1, "mobile": vp.width < 600}, nil)
		browser.Navigate(t, srv.URL+fmt.Sprintf("/?w=%d#/insights/efficiency", vp.width))
		browser.WaitSelector(t, `[data-view="efficiency"] [data-table="top-items"]`)

		if got := js(`return document.querySelectorAll('[data-section="dossier-costs"] [data-table="top-items"] tbody tr').length`); got != "10" {
			t.Errorf("%dpx: top-item rows = %s, want 10", vp.width, got)
		}
		if got := js(`return document.querySelectorAll('[data-section="dossier-costs"] [data-dossier-id]').length`); got != "10" {
			t.Errorf("%dpx: item rows on the page = %s, want at most 10", vp.width, got)
		}
		if got := js(`return document.querySelectorAll('[data-table="objective-rollup"] tbody tr').length`); got != strconv.Itoa(objectives) {
			t.Errorf("%dpx: rollup rows = %s, want %d", vp.width, got, objectives)
		}
		if got := js(`return document.querySelector('[data-table="top-items"] tbody tr a').getAttribute('href')`); got != "#/work/O5.KR1.W149" {
			t.Errorf("%dpx: dearest item link = %s", vp.width, got)
		}
		if got := js(`return document.querySelector('[data-key="all-items"]').innerText`); !strings.Contains(got, "(150)") {
			t.Errorf("%dpx: all-items evidence line = %q", vp.width, got)
		}
		if got := js(`return document.querySelectorAll('.pill-measured, [data-basis="measured"].pill').length`); got != "0" {
			t.Errorf("%dpx: %s measured pills rendered", vp.width, got)
		}
		if got := js(`return /\bmeasured\b/i.test(document.querySelector('[data-section="dossier-costs"]').innerText)`); got != "false" {
			t.Errorf("%dpx: cost section still prints \"measured\"", vp.width)
		}
		if h := height(); h >= vp.budget {
			t.Errorf("%dpx: efficiency page is %dpx tall, budget %d", vp.width, h, vp.budget)
		}

		browser.Navigate(t, srv.URL+fmt.Sprintf("/?e=%d#/insights/evolution", vp.width))
		browser.WaitSelector(t, `[data-view="evolution"] .evo-track`)
		if got := js(`return String(document.querySelector('.evo-track-dots').getBoundingClientRect().right <= document.documentElement.clientWidth + 1)`); got != "true" {
			t.Errorf("%dpx: version track overflows the viewport", vp.width)
		}
	}
	browser.AssertClean(t)
}
