package webui_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestEfficiencyShowsEveryFigure: every section, row and column of the page is there on the
// desktop and on the phone, whatever data it has. A figure without a value says "Not available"
// with its reason one hover, key press or tap away, an incomplete one is marked "partial" with its
// counts, and a figure that can never stand says "does not apply".
func TestEfficiencyShowsEveryFigure(t *testing.T) {
	t.Parallel()
	browser := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		at := view.AsOf
		view.Primary[1].Reading = domain.Unavailable[float64]("no_cost_in_sample", at)
		view.Primary[1].Ratio = &domain.MetricRatio{Numerator: 0, Denominator: 2}
		view.Weight[0].Ratio = &domain.MetricRatio{Numerator: 119, Denominator: 160}
		view.Weight[1].Reading = domain.Unavailable[float64](metrics.ReasonCode("no_window_observations_baseline_excluded", map[string]any{"excluded": 3}), at)
		view.ModelUse = []domain.ModelUseRow{{
			Runtime: "codex", Model: "bob-lite", Role: domain.RunReviewer, Runs: 5,
			Tokens: domain.Partial(1200.0, domain.Coverage{Counted: 3, Of: 5}, "no run reported usage", at), RuntimeTokenShare: domain.Measured(1.0, at),
			FirstPassRate:      domain.Unavailable[float64]("worker runs only", at),
			TokensPerConfirmed: domain.Unavailable[float64]("no_confirmed_in_sample", at),
			CostPerConfirmed:   domain.Unavailable[float64]("no_cost_in_sample", at),
		}}
		return view
	})
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	for _, width := range []int{1280, 390} {
		setViewport(t, browser, width, 844, width == 390)
		browser.Navigate(t, fmt.Sprintf("%s/?w=%d#/insights/efficiency", srv.URL, width))
		browser.WaitSelector(t, `[data-view="efficiency"] [data-key="footer"]`)

		if got := js(`return ['verdict', 'landing-to-confirmation', 'item-elapsed', 'theme-autonomy', 'theme-quality', 'theme-throughput', 'theme-cost',
			'token-waste', 'token-report', 'model-use', 'model-profiles', 'audit-health', 'predictability', 'dossier-costs']
			.filter((name) => !document.querySelector('[data-section="' + name + '"]')?.offsetHeight).join(',')`); got != "" {
			t.Errorf("%dpx: sections not shown: %s", width, got)
		}
		if got := js(`return ['human_interventions_per_confirmed', 'ai_decision_overturn_rate', 'active_corrections_per_confirmed', 'ask_response_median_seconds',
			'ask_response_p95_seconds', 'post_confirmation_defect_rate', 'audit_precision', 'audit_catch_rate', 'linkage_rate', 'cost_per_confirmed_dossier',
			'meta_overhead_share', 'active_global_rule_count']
			.filter((name) => [...(document.querySelector('tr[data-metric="' + name + '"]')?.children || [])].filter((td) => getComputedStyle(td).display !== 'none').length !== 5).join(',')`); got != "" {
			t.Errorf("%dpx: metric rows without all five cells: %s", width, got)
		}
		if got := js(`return [...document.querySelectorAll('[data-view="efficiency"] tbody td')]
			.filter((td) => ['', '—', '-'].includes(td.textContent.trim())).map((td) => td.closest('[data-section]')?.dataset.section + ':' + td.closest('tr').textContent.slice(0, 30)).join(' | ')`); got != "" {
			t.Errorf("%dpx: blank or dash cells: %s", width, got)
		}
		text := browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').textContent`)
		for _, raw := range []string{"no_window_observations", "no_confirmed_in_sample", "no_cost_in_sample", `{"code"`} {
			if strings.Contains(text, raw) {
				t.Errorf("%dpx: raw code %q on the page", width, raw)
			}
		}

		// The reason of a missing figure: in the title for hover, and under the words after Enter or a tap.
		linkage := `document.querySelector('tr[data-metric="linkage_rate"] .metric-value details')`
		const reason = "There are no Git observations that count in this window; 3 commit(s) from before registration are left out."
		if got := js(`const d = ` + linkage + `; return [d.querySelector('summary').textContent, d.querySelector('summary').title, d.querySelector('summary').tabIndex, d.open].join('|')`); got != "Not available|"+reason+"|0|false" {
			t.Errorf("%dpx: closed reason = %q", width, got)
		}
		browser.Click(t, `tr[data-metric="linkage_rate"] .metric-value summary`)
		if got := js(`const r = ` + linkage + `.querySelector('.reading-unavail-reason'); return r.parentElement.open + '|' + (r.getBoundingClientRect().height > 0) + '|' + r.textContent`); got != "true|true|"+reason {
			t.Errorf("%dpx: opened reason = %q", width, got)
		}

		if got := js(`return document.querySelector('tr[data-metric="meta_overhead_share"] [data-partial]')?.textContent`); got != "partial 119 of 160 runs priced" {
			t.Errorf("%dpx: partial mark = %q", width, got)
		}
		if got := js(`return document.querySelector('[data-section="model-use"] td[data-label="Tokens"] [data-partial]')?.textContent`); got != "partial 3 of 5 runs" {
			t.Errorf("%dpx: model-use partial coverage = %q, want partial 3 of 5 runs", width, got)
		}
		if got := js(`return document.querySelectorAll('tr[data-metric="cost_per_confirmed_dossier"] [data-partial], [data-verdict="cost_per_confirmed_dossier"] [data-partial]').length`); got != "0" {
			t.Errorf("%dpx: unavailable cost metric carries %s partial marks, want 0", width, got)
		}
		if got := js(`const td = document.querySelector('[data-section="model-use"] td[data-label="First pass"]'); return td.textContent + '|' + td.querySelectorAll('[data-unavailable]').length`); got != "does not apply|0" {
			t.Errorf("%dpx: reviewer first pass = %q, want does not apply and no missing mark", width, got)
		}
		if got := browser.EvalInt(t, `document.documentElement.scrollWidth`); got > width {
			t.Errorf("%dpx: page overflows to %d", width, got)
		}
		if width == 1280 {
			if got := js(`return new Set([...document.querySelectorAll('.metric-table')].map((tb) =>
				[...tb.querySelectorAll('thead th')].map((th) => Math.round(th.getBoundingClientRect().left) + ':' + Math.round(th.getBoundingClientRect().width)).join(' '))).size`); got != "1" {
				t.Errorf("metric tables have %s different column layouts, want 1", got)
			}
		}
		browser.AssertClean(t)
	}

	// The five codes read as plain sentences in both languages.
	browser.Eval(t, fmt.Sprintf(`(async () => {
		const {setLang} = await import("/lib/i18n.js?v=%[1]s");
		const {humanToken} = await import("/lib/components.js?v=%[1]s");
		window.sentences = (lang) => { setLang(lang); return ['no_window_observations', '{"code":"no_window_observations_baseline_excluded","excluded":3}',
			'no_cost_in_sample', 'no_confirmed_in_sample', 'token_parts_not_reported'].map((code) => humanToken('reason', code)); };
	})()`, webui.AssetsVersion()))
	browser.Wait(t, `typeof window.sentences === 'function'`)
	if got := js(`return sentences('en').filter((s) => !/^[A-Z][^_{]*\.$/.test(s)).join(' | ')`); got != "" {
		t.Errorf("en reasons are not plain sentences: %s", got)
	}
	if got := js(`return sentences('zh').filter((s) => !/^[^_{a-z]*[\u4e00-\u9fff][^_{]*。$/.test(s)).join(' | ')`); got != "" {
		t.Errorf("zh reasons are not plain sentences: %s", got)
	}
}
