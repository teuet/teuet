package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// observationReason is the sentence the page shows for the code L0 gives.
const observationReason = "There are no Git observations in this window."

// liveShapedEfficiency mirrors a live payload: a healthy autonomy number, an over-cap
// meta-overhead share, an unavailable defect rate and an unavailable linkage rate.
func liveShapedEfficiency(base domain.EfficiencyView) domain.EfficiencyView {
	now := base.AsOf
	measured, estimated := domain.BasisMeasured, domain.BasisEstimated
	noObservations := func(name string) domain.MetricReading {
		return domain.MetricReading{Name: name, Category: "weight", Reading: domain.Unavailable[float64](metrics.ReasonCode("no_window_observations", nil), now), Evidence: domain.EmptyEvidence()}
	}
	base.Primary = []domain.MetricReading{
		{Name: "post_confirmation_defect_rate", Category: "primary", Reading: domain.Unavailable[float64]("no mature confirmations for ledger-reported defects", now), Evidence: domain.EmptyEvidence()},
		{Name: "cost_per_confirmed_dossier", Category: "primary", Reading: domain.Reading[float64]{Value: ptrFloat(5.07), Basis: &estimated, Freshness: &now}, SampleSize: 21, Evidence: domain.EmptyEvidence()},
	}
	base.Diagnostic = []domain.MetricReading{
		{Name: "human_interventions_per_confirmed", Category: "diagnostic", Reading: domain.Reading[float64]{Value: ptrFloat(1.9), Basis: &measured, Freshness: &now}, Ratio: &domain.MetricRatio{Numerator: 40, Denominator: 21}, SampleSize: 21, Evidence: domain.EmptyEvidence()},
	}
	base.Weight = []domain.MetricReading{
		{Name: "meta_overhead_share", Category: "weight", Reading: domain.Reading[float64]{Value: ptrFloat(0.443), Basis: &measured, Freshness: &now}, SampleSize: 30, Evidence: domain.EmptyEvidence()},
		noObservations("linkage_rate"),
	}
	return base
}

// TestEfficiencyVerdictStripAndFullTables: the first screen answers "saving effort without hurting
// quality, and what is off target"; headlines are not repeated and a theme without values keeps its table.
func TestEfficiencyVerdictStripAndFullTables(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	estimated := domain.BasisEstimated
	eff.SharedSupervisorCost = &domain.Reading[float64]{Value: ptrFloat(2.0), Basis: &estimated, Freshness: &eff.AsOf}
	base := mock.handler(t)
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, eff)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-key="footer"]`)
	browser.AssertClean(t)

	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	// Verdict strip: over-cap metric named first with its cap; the four key numbers each appear once.
	if got := js(`return document.querySelector('[data-section="verdict"] [data-off-target]')?.dataset.offTarget`); got != "meta_overhead_share" {
		t.Errorf("off-target metrics = %q, want meta_overhead_share", got)
	}
	off := js(`return document.querySelector('[data-section="verdict"] [data-off-target]')?.innerText`)
	for _, want := range []string{"Off target", "Meta-overhead share", "44.3%", "15.0%"} {
		if !strings.Contains(off, want) {
			t.Errorf("off-target line missing %q: %s", want, off)
		}
	}
	if got := js(`return [...document.querySelectorAll('[data-section="verdict"] [data-verdict]')].map((c) => c.dataset.verdict).sort().join(',')`); got !=
		"cost_per_confirmed_dossier,human_interventions_per_confirmed,meta_overhead_share,post_confirmation_defect_rate" {
		t.Errorf("verdict blocks = %q", got)
	}
	if got := js(`return document.querySelector('[data-verdict="cost_per_confirmed_dossier"] [data-basis="estimated"]')?.textContent`); got != "est." {
		t.Errorf("cost headline basis = %q, want est.", got)
	}

	if got := js(`return document.querySelector('[data-verdict="post_confirmation_defect_rate"]').textContent`); !strings.Contains(got, "no mature confirmations") {
		t.Errorf("unavailable defect block must carry its reason: %s", got)
	}

	// No duplicated headline: one table row per metric, no hero kpi inside a group.
	if got := js(`return [...document.querySelectorAll('[data-metric]')].map((r) => r.dataset.metric).filter((n, i, a) => a.indexOf(n) !== i).join(',')`); got != "" {
		t.Errorf("metrics rendered twice: %s", got)
	}
	if got := js(`return document.querySelectorAll('[data-section^="theme-"] .kpi-block, [data-hero]').length`); got != "0" {
		t.Errorf("groups still repeat a headline kpi (%s)", got)
	}
	if got := js(`return (document.querySelector('[data-section="theme-cost"]').innerText.match(/\$5\.07/g) || []).length`); got != "1" {
		t.Errorf("cost value appears %s times in its group, want 1", got)
	}
	if got := js(`return document.querySelector('[data-section="theme-cost"] [data-key="shared-supervisor-cost"]')?.innerText`); !strings.Contains(got, "$2.00") || !strings.Contains(got, "est.") {
		t.Errorf("shared supervisor cost line = %q, want $2.00 and est.", got)
	}

	// A theme whose metrics are all unavailable keeps its table: the row is there with all five
	// cells and its reason, nothing is folded into a line.
	if got := js(`return document.querySelectorAll('[data-section="theme-throughput"] tr[data-metric="linkage_rate"] > td').length`); got != "5" {
		t.Fatalf("linkage row cells = %s, want 5", got)
	}
	group := js(`return document.querySelector('[data-section="theme-throughput"]').textContent`)
	for _, want := range []string{"Auto-linkage rate", "Not available", observationReason} {
		if !strings.Contains(group, want) {
			t.Errorf("throughput table missing %q: %s", want, group)
		}
	}

	// Per-tier predictability is a table: samples, expected wall and tokens, p95 ratios.
	if got := js(`return document.querySelectorAll('[data-section="predictability"] tr[data-tier]').length`); got == "0" {
		t.Errorf("predictability table has no tier rows")
	}
	browser.AssertClean(t)
}

// TestEfficiencyReasonsSayWhen: a figure without data says why and from when, in both languages.
func TestEfficiencyReasonsSayWhen(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		at := view.AsOf
		view.Primary[0].Reading = domain.Unavailable[float64](`{"code":"no_mature_confirmations","days":30,"from":"2027-01-09"}`, at)
		row := domain.ProfileWorkType{WorkType: "all", Worker: true, Complexity: domain.ComplexityS, Runs: 5, SuccessRate: domain.Measured(.5, at), ReworkRate: domain.Measured(.5, at), MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: domain.Measured(1.5, at)}
		view.Profiles = []domain.ModelProfile{{Runtime: "codex", Model: "alice", Effort: "high", Runs: 5, DeclaredCostShare: domain.Unavailable[float64]("no declared cost", at), ByWorkType: []domain.ProfileWorkType{row}}}
		view.ProfilesTotal = domain.ListCount{Total: 1}
		return view
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chrome)
	for _, tc := range []struct {
		lang string
		want []string
	}{
		{"en", []string{"no confirmation is 30 days old yet; the first one is on 2027-01-09", "no pool declares a cost for this model now"}},
		{"zh", []string{"还没有满 30 天的确认记录，最早的一条将于 2027-01-09 期满", "目前没有运行池为该模型声明成本"}},
	} {
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.Eval(t, `localStorage.setItem("teuet.lang", "`+tc.lang+`")`)
		browser.Navigate(t, srv.URL+"/?"+tc.lang+"#/insights/efficiency")
		browser.WaitSelector(t, `[data-table="profiles"] tbody tr`)
		text := browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').textContent + [...document.querySelectorAll('.note')].map((n) => n.ariaLabel).join(' ')`)
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s page misses %q", tc.lang, want)
			}
		}
		if strings.Contains(text, "no_mature_confirmations") {
			t.Errorf("%s page shows the code of the reason", tc.lang)
		}
	}
}
