package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// The top-ten cost table names each item by its handle and display title, never by its goal.
func TestInsightsTopTenShowsTitleNotGoal(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	const title = "Budget becomes observe-only"
	goal := "Make the US-dollar budget observe-only: it must never gate dispatch. " + strings.Repeat("Do: 1. In internal/dispatch/cost.go ", 20)
	eff := liveShapedEfficiency(newGovMockState().efficiency)
	measured, now := domain.BasisMeasured, eff.AsOf
	cost := domain.Reading[float64]{Value: ptrFloat(5), Basis: &measured, Freshness: &now}
	eff.DossierCosts = []domain.DossierCostRow{{DossierID: "dos-1", Handle: "O2.KR3.W4", Title: title, State: domain.DossierConfirmed, CostUSD: cost, MetaUSD: cost, RunCount: 3}}
	goals := domain.GoalsView{ContractVersion: domain.ReadContractVersion, AsOf: now, DAG: []domain.DAGNode{{DossierID: "dos-1", Goal: goal, State: domain.DossierConfirmed}}}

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
	browser.WaitSelector(t, `[data-table="top-items"] tbody tr`)
	row := `document.querySelector('[data-table="top-items"] tbody tr')`
	if got := browser.EvalString(t, `String(`+row+`.querySelector('.cost-title').textContent)`); got != title || len(got) >= 100 {
		t.Errorf("title cell = %q, want %q", got, title)
	}
	if got := browser.EvalString(t, `String(`+row+`.querySelector('a').getAttribute('href'))`); got != "#/work/O2.KR3.W4" {
		t.Errorf("handle link = %q", got)
	}
	browser.AssertClean(t)
}
