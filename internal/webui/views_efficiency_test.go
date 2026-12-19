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

func ptrTime(t time.Time) *time.Time { return &t }

// coverageShapedEfficiency gives cost_per_confirmed_dossier and meta_overhead_share a Ratio that
// is run-settlement coverage, not the fraction behind their own dollar/percentage value — the
// shape a live payload takes whenever some intersecting runs in the window are unsettled.
func coverageShapedEfficiency(base domain.EfficiencyView) domain.EfficiencyView {
	now := base.AsOf
	measured := domain.BasisMeasured
	base.Primary = []domain.MetricReading{
		{
			Name: "cost_per_confirmed_dossier", Category: "primary",
			Reading:    domain.Reading[float64]{Value: ptrFloat(6.07), Basis: &measured, Freshness: &now},
			Ratio:      &domain.MetricRatio{Numerator: 2405, Denominator: 3094},
			SampleSize: 3094, Evidence: domain.EmptyEvidence(),
		},
	}
	base.Weight = []domain.MetricReading{
		{
			Name: "meta_overhead_share", Category: "weight",
			Reading:    domain.Reading[float64]{Value: ptrFloat(0.289), Basis: &measured, Freshness: &now},
			Ratio:      &domain.MetricRatio{Numerator: 2425, Denominator: 3122},
			SampleSize: 3122, Evidence: domain.EmptyEvidence(),
		},
	}
	base.Diagnostic = nil
	return base
}

// TestInsightsFractionsMatchValues: cost_per_confirmed_dossier and meta_overhead_share carry a
// Ratio that counts run-settlement coverage, a different fraction from the value shown beside it
// ($6.07, 28.9%). Printed as a bare "(n/d)" that fraction reads as if it were that value's own
// numerator/denominator, when 2405/3094 and 2425/3122 are neither — the row must label what the
// counts are, not leave them bare (SPEC §4.3, §13.1, §13.3).
func TestInsightsFractionsMatchValues(t *testing.T) {
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := coverageShapedEfficiency(mock.efficiency)
	base := mock.handler(t)
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, eff)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"]`)
	browser.AssertClean(t)

	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	cost := js(`return document.querySelector('tr[data-metric="cost_per_confirmed_dossier"]').innerText`)
	if !strings.Contains(cost, "$6.07") {
		t.Errorf("cost row missing its value: %s", cost)
	}
	if !strings.Contains(cost, "2405/3094") || !strings.Contains(cost, "runs settled") {
		t.Errorf("cost row's 2405/3094 coverage ratio is not labelled as runs settled: %s", cost)
	}

	share := js(`return document.querySelector('tr[data-metric="meta_overhead_share"]').innerText`)
	if !strings.Contains(share, "28.9%") {
		t.Errorf("meta-overhead row missing its value: %s", share)
	}
	if !strings.Contains(share, "2425/3122") || !strings.Contains(share, "runs settled") {
		t.Errorf("meta-overhead row's 2425/3122 coverage ratio is not labelled as runs settled: %s", share)
	}
	browser.AssertClean(t)
}

// TestInsightsRangeShowsDataSince: when the ledger's oldest dossier is younger than a window, that
// window and every longer one read back no further than history_since and so show the same
// numbers as a shorter one — the page must say "Data since <date>" and disable the windows that
// reach past it, instead of leaving them looking stuck on identical values (SPEC §5.2 item 7).
func TestInsightsRangeShowsDataSince(t *testing.T) {
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := mock.efficiency
	since := eff.AsOf.Add(-13 * 24 * time.Hour)
	eff.HistorySince = ptrTime(since)
	base := mock.handler(t)
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, eff)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"]`)
	browser.AssertClean(t)

	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	footer := js(`return document.querySelector('[data-key="footer"]').innerText`)
	wantDate := since.UTC().Format("2006-01-02")
	if !strings.Contains(footer, "Data since") || !strings.Contains(footer, wantDate) {
		t.Errorf("footer does not name the history start date %s: %s", wantDate, footer)
	}

	// 7d still reaches no further back than the 13-day history: it stays enabled. 14d, 28d and 90d
	// all reach past it and show nothing more than a window ending at history_since would, so each
	// must be disabled.
	for _, d := range []string{"7", "14", "28", "90"} {
		disabled := js(`return document.querySelector('[data-days="` + d + `"]').disabled`)
		want := "false"
		if d != "7" {
			want = "true"
		}
		if disabled != want {
			t.Errorf("window button %sd disabled=%s, want %s", d, disabled, want)
		}
	}
	browser.AssertClean(t)
}
