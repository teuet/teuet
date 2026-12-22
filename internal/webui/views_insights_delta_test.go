package webui_test

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// setPriorFixture locates human_interventions_per_confirmed in eff.Diagnostic and overrides its
// current and prior-window readings so the verdict tile's delta can be exercised deterministically.
func setPriorFixture(eff domain.EfficiencyView, value float64, prior *domain.Reading[float64]) domain.EfficiencyView {
	now := eff.AsOf
	measured := domain.BasisMeasured
	for i := range eff.Diagnostic {
		if eff.Diagnostic[i].Name != "human_interventions_per_confirmed" {
			continue
		}
		eff.Diagnostic[i].Reading = domain.Reading[float64]{Value: ptrFloat(value), Basis: &measured, Freshness: &now}
		if prior != nil {
			eff.Diagnostic[i].Prior = *prior
		} else {
			eff.Diagnostic[i].Prior = domain.Reading[float64]{}
		}
	}
	return eff
}

// TestInsightsTilesShowDeltaAgainstPriorWindow (WP-5 required test 1, SPEC §4.3, updated for L3
// rev3 fix #4): a verdict tile's delta is value - prior, formatted to the metric's own precision,
// coloured by the metric's good direction. When the prior itself is unavailable the tile shows no
// delta node at all (empty, no arrow, no "no prior data" text repeated per tile) — the page states
// that once, under the tiles, instead (TestInsightsNoPriorDataOnceWithMixedPriors's job).
func TestInsightsTilesShowDeltaAgainstPriorWindow(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	now := time.Now().UTC()
	measured := domain.BasisMeasured
	const sel = `[data-verdict="human_interventions_per_confirmed"] .metric-delta`

	cases := []struct {
		name     string
		prior    *domain.Reading[float64]
		wantAttr string
		wantText string
	}{
		{
			name:     "good",
			prior:    &domain.Reading[float64]{Value: ptrFloat(1.94), Basis: &measured, Freshness: &now},
			wantAttr: "good",
			wantText: "0.21",
		},
		{
			name:     "bad",
			prior:    &domain.Reading[float64]{Value: ptrFloat(1.50), Basis: &measured, Freshness: &now},
			wantAttr: "bad",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	for i, c := range cases {
		eff := setPriorFixture(liveShapedEfficiency(newGovMockState().efficiency), 1.73, c.prior)
		srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })
		browser.Navigate(t, srv.URL+"/?c="+strconv.Itoa(i)+"#/insights/efficiency")
		browser.WaitSelector(t, sel)

		if got := browser.EvalString(t, `document.querySelector('`+sel+`').dataset.delta`); got != c.wantAttr {
			t.Errorf("%s: delta direction = %q, want %q", c.name, got, c.wantAttr)
		}
		if c.wantText != "" {
			if got := browser.EvalString(t, `document.querySelector('`+sel+`').innerText`); !strings.Contains(got, c.wantText) {
				t.Errorf("%s: delta text = %q, want to contain %q", c.name, got, c.wantText)
			}
		}
	}

	// No prior at all: the tile shows no .metric-delta node, not an "unavailable" one carrying text.
	eff := setPriorFixture(liveShapedEfficiency(newGovMockState().efficiency), 1.73, nil)
	srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	browser.Navigate(t, srv.URL+"/?c=no-prior#/insights/efficiency")
	browser.WaitSelector(t, `[data-verdict="human_interventions_per_confirmed"]`)
	if got := browser.EvalString(t, `String(document.querySelectorAll('`+sel+`').length)`); got != "0" {
		t.Errorf("no-prior: tile rendered %s .metric-delta node(s), want 0 (empty, stated once under the tiles instead)", got)
	}
	browser.AssertClean(t)
}

// TestInsightsVerdictComesFirstAndRowsCarryNoFiller (WP-5 required test 2, SPEC §4.3): the header
// stays title+window-switch so the verdict sentence sits near the page top; every provenance line
// (window range, metric_def, basis chips, evidence) lives in one footer; metric rows carry no Basis
// column, no "named items" line, no "lower/higher is better" text, and Repository Scan Freshness is gone.
func TestInsightsVerdictComesFirstAndRowsCarryNoFiller(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	srv := httptest.NewServer(mock.handler(t))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	num := func(expr string) float64 { f, _ := strconv.ParseFloat(js(expr), 64); return f }

	for _, vp := range []struct {
		width, budget int
		mobile        bool
	}{{1280, 200, false}, {390, 260, true}} {
		setViewport(t, browser, vp.width, 900, vp.mobile)
		browser.Navigate(t, srv.URL+"/?w="+strconv.Itoa(vp.width)+"#/insights/efficiency")
		browser.WaitSelector(t, `[data-section="verdict"] .off-target`)

		if got := num(`return document.querySelector('[data-section="verdict"] .off-target').getBoundingClientRect().top`); got > float64(vp.budget) {
			t.Errorf("%dpx: verdict sentence top = %.0fpx, want <= %dpx", vp.width, got, vp.budget)
		}
	}

	text := browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').innerText`)
	for _, unwanted := range []string{"named items", "lower is better", "higher is better", "Repository Scan Freshness"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("efficiency view must not show %q", unwanted)
		}
	}
	if got := js(`return [...document.querySelectorAll('.metric-table thead th')].some((th) => th.textContent.trim() === 'Basis')`); got != "false" {
		t.Errorf("metric table still has a Basis column header")
	}

	footer := browser.EvalString(t, `document.querySelector('[data-key="footer"]').textContent`)
	if !strings.Contains(footer, "Metric definition") {
		t.Errorf("footer missing the metric definition version: %q", footer)
	}
	if !strings.Contains(footer, "28 days") && !strings.Contains(footer, "→") {
		t.Errorf("footer missing the window range: %q", footer)
	}
	// The window range and metric_def must not also appear above the verdict (outside the footer).
	above := browser.EvalString(t, `document.querySelector('[data-section="verdict"]').previousElementSibling?.textContent || ''`)
	if strings.Contains(above, "metric_def") {
		t.Errorf("metric_def printed above the verdict instead of in the footer: %q", above)
	}
	browser.AssertClean(t)
}

// TestEvolutionIsOneTrackPerLayerWithHumanParamsFolded (WP-5 required test 3, SPEC §4.3): each
// layer renders one track whose dots equal its promotions, each dot followed by who/when; there is
// no separate Timeline list; exactly one dot per layer is marked live; human-only parameters stay
// folded behind a count line until opened.
func TestEvolutionIsOneTrackPerLayerWithHumanParamsFolded(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	srv := httptest.NewServer(mock.handler(t))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	browser.Navigate(t, srv.URL+"/#/insights/evolution")
	browser.WaitSelector(t, `[data-section="trajectory"] .evo-track`)

	// No separate Timeline list of work-rows alongside the tracks.
	if n := js(`return document.querySelectorAll('[data-section="trajectory"] [data-key="timeline"]').length`); n != "0" {
		t.Errorf("a separate timeline list still exists")
	}

	mock.mu.Lock()
	router := mock.evolution.RouterTrajectory
	policy := mock.evolution.PolicyVersions
	mock.mu.Unlock()

	for _, layer := range []struct {
		key string
		n   int
	}{{"router_state", len(router)}, {"policy_pack", len(policy)}} {
		sel := `[data-section="trajectory"] .evo-track[data-layer="` + layer.key + `"]`
		if n := js(`return document.querySelectorAll('` + sel + ` .evo-dot-wrap').length`); n != strconv.Itoa(layer.n) {
			t.Errorf("%s: dot count = %s, want %d (one per promotion)", layer.key, n, layer.n)
		}
		if n := js(`return document.querySelectorAll('` + sel + ` .evo-dot-wrap[data-live="true"]').length`); n != "1" {
			t.Errorf("%s: live dots = %s, want exactly 1", layer.key, n)
		}
		if got := js(`const d = document.querySelectorAll('` + sel + ` .evo-dot-wrap'); return d[d.length-1].dataset.live`); got != "true" {
			t.Errorf("%s: the right-most (newest) dot is not the one marked live", layer.key)
		}
		if got := js(`return document.querySelector('` + sel + ` .evo-dot-wrap .evo-dot-caption').textContent.length > 0`); got != "true" {
			t.Errorf("%s: dot caption (who/when/why) is empty", layer.key)
		}
	}

	// Human-only parameters are folded behind a count line until opened.
	if got := js(`return document.querySelector('[data-forbidden-zone]').open`); got != "false" {
		t.Errorf("human-only parameters details open = %s, want false by default", got)
	}
	if got := js(`return document.querySelector('[data-forbidden-zone] summary').textContent`); !strings.Contains(got, "human-only parameters") {
		t.Errorf("forbidden-zone summary = %q, want a human-only parameters count line", got)
	}
	visibleBefore := browser.EvalString(t, `document.querySelector('[data-view="evolution"]').innerText`)
	if strings.Contains(visibleBefore, "metric_definitions") {
		t.Errorf("human-only parameter names are visible before the fold is opened")
	}
	browser.Eval(t, `document.querySelector('[data-forbidden-zone]').open = true`)
	visibleAfter := browser.EvalString(t, `document.querySelector('[data-view="evolution"]').innerText`)
	if !strings.Contains(visibleAfter, "metric_definitions") {
		t.Errorf("human-only parameter names did not become visible after the fold opened")
	}
	browser.AssertClean(t)
}

// TestInsightsNoPriorDataSaidOnceNotPerRow (L3 rev2 fix #1, updated for L3 rev3 fix #4, SPEC §4.3):
// the system is younger than one window in the common case, so every metric's Prior is unavailable.
// When that holds for every metric in the window the Delta column and the per-tile delta line
// disappear everywhere and the page says so exactly once, in the footer — never "no prior data"
// repeated on every tile and row. Once some metric does carry prior data, metrics with it show a
// real delta and metrics without it show an empty delta cell (not their own "no prior data" line);
// the once-only footer message gives way to a single "under the tiles" note instead.
func TestInsightsNoPriorDataSaidOnceNotPerRow(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	// Case 1: liveShapedEfficiency never sets Prior on any metric, i.e. nothing in the window compares.
	eff := liveShapedEfficiency(newGovMockState().efficiency)
	srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	browser.Navigate(t, srv.URL+"/?c=none#/insights/efficiency")
	browser.WaitSelector(t, `[data-key="footer"]`)

	if got := js(`return document.querySelectorAll('.metric-delta').length`); got != "0" {
		t.Errorf("no metric has prior data, yet %s .metric-delta nodes were rendered", got)
	}
	if got := js(`return [...document.querySelectorAll('.metric-table thead th')].some((th) => th.textContent.trim() === 'Delta')`); got != "false" {
		t.Errorf("metric table still has a Delta column header when nothing in the window has prior data")
	}
	footer := browser.EvalString(t, `document.querySelector('[data-key="footer"]').textContent`)
	if !strings.Contains(footer, "No earlier period to compare yet") {
		t.Errorf("footer missing the once-only no-prior message: %q", footer)
	}
	if got := js(`return document.querySelectorAll('[data-view="efficiency"] [data-key="no-prior"]').length`); got != "1" {
		t.Errorf("no-prior message rendered %s times, want exactly 1", got)
	}
	if n := strings.Count(browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').innerText`), "no prior data"); n != 0 {
		t.Errorf("the per-row/per-tile 'no prior data' text still appears %d times; it must collapse to the footer line", n)
	}

	// Case 2: one metric carries prior data. Its own tile shows the delta; metrics without one show
	// an empty delta cell, not their own "no prior data" line; the once-only footer message goes away
	// and a single "under the tiles" note names the metric(s) still missing a prior instead.
	now := time.Now().UTC()
	measured := domain.BasisMeasured
	prior := domain.Reading[float64]{Value: ptrFloat(1.94), Basis: &measured, Freshness: &now}
	eff2 := setPriorFixture(liveShapedEfficiency(newGovMockState().efficiency), 1.73, &prior)
	srv2 := insightsServer(t, func(int) domain.EfficiencyView { return eff2 })
	browser.Navigate(t, srv2.URL+"/?c=mixed#/insights/efficiency")
	browser.WaitSelector(t, `[data-verdict="human_interventions_per_confirmed"] .metric-delta`)

	if got := js(`return document.querySelector('[data-verdict="human_interventions_per_confirmed"] .metric-delta').dataset.delta`); got != "good" {
		t.Errorf("the metric with prior data should show its delta, dataset.delta = %q", got)
	}
	if got := js(`return document.querySelectorAll('[data-verdict="cost_per_confirmed_dossier"] .metric-delta').length`); got != "0" {
		t.Errorf("a metric without prior data must show an empty delta cell, not its own line, got %s node(s)", got)
	}
	footer2 := browser.EvalString(t, `document.querySelector('[data-key="footer"]').textContent`)
	if strings.Contains(footer2, "No earlier period to compare yet") {
		t.Errorf("footer still prints the once-only message once some metric has prior data: %q", footer2)
	}
	if got := js(`return document.querySelectorAll('[data-view="efficiency"] [data-key="no-prior-note"]').length`); got != "1" {
		t.Errorf("under-the-tiles no-prior note rendered %s times, want exactly 1", got)
	}
	browser.AssertClean(t)
}

// TestInsightsEvidenceIsInlineIconButton (L3 rev2 fix #2, SPEC §4.3): a metric row's evidence is a
// small icon button with an accessible name, inline at the end of the row — never a separate
// underlined "evidence (n)" line under the metric name.
func TestInsightsEvidenceIsInlineIconButton(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		eff := liveShapedEfficiency(newGovMockState().efficiency)
		for i := range eff.Weight {
			if eff.Weight[i].Name == "meta_overhead_share" {
				eff.Weight[i].Evidence = domain.Evidence{EventIDs: eventIDs(196), ArtifactHashes: []domain.Hash{}}
			}
		}
		return eff
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	const sel = `[data-metric="meta_overhead_share"] .evidence-link`

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, sel)

	if got := js(`return document.querySelector('` + sel + `').tagName`); got != "BUTTON" {
		t.Errorf("evidence control = %s, want a BUTTON", got)
	}
	visible := browser.EvalString(t, `document.querySelector('`+sel+`').textContent`)
	if len([]rune(visible)) > 2 {
		t.Errorf("evidence control text = %q, want a short icon glyph, not the spelled-out label", visible)
	}
	label := browser.EvalString(t, `document.querySelector('`+sel+`').getAttribute('aria-label')`)
	if !strings.Contains(label, "evidence (196 events)") {
		t.Errorf("evidence control accessible name = %q, want it to contain evidence (196 events)", label)
	}
	if got := js(`return document.querySelector('` + sel + `').closest('td').classList.contains('metric-n')`); got != "true" {
		t.Errorf("evidence control is not inline at the end of the row (inside the n cell)")
	}
	if got := js(`return getComputedStyle(document.querySelector('` + sel + `')).textDecorationLine`); got == "underline" {
		t.Errorf("evidence control is still an underlined text line")
	}
	// No standalone "evidence (196 events)" text line remains visible; only the icon's accessible name carries it.
	pageText := browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').innerText`)
	if strings.Contains(pageText, "evidence (196 events)") {
		t.Errorf("a spelled-out \"evidence (196 events)\" line is still visible in the page text")
	}
	browser.Eval(t, `document.querySelector('`+sel+`').click()`)
	browser.Wait(t, `!document.querySelector('#evidence-drawer').classList.contains('hidden') && document.querySelector('#drawer-sub').textContent.includes('196')`)
	browser.AssertClean(t)
}

// TestInsightsUnavailableIsPlainMutedLine (L3 rev2 fix #3, SPEC §4.3): an unavailable reading in a
// verdict tile, a metric row, and the blind-sample row is one muted reason line with no border —
// never the shared dashed-box pill this page used to inherit.
func TestInsightsUnavailableIsPlainMutedLine(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	eff := liveShapedEfficiency(newGovMockState().efficiency)
	srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-verdict="post_confirmation_defect_rate"] .reading-unavail`)

	for _, sel := range []string{
		`[data-verdict="post_confirmation_defect_rate"] .reading-unavail`,
		`[data-metric="post_confirmation_defect_rate"] .reading-unavail`,
		`[data-metric="blind_sample_miss_rate"] .reading-unavail`,
	} {
		if got := js(`return getComputedStyle(document.querySelector('` + sel + `')).borderTopWidth`); got != "0px" {
			t.Errorf("%s: border-top-width = %s, want 0px (one muted line, no dashed box)", sel, got)
		}
		if got := js(`return document.querySelector('` + sel + `').textContent.trim().length > 0`); got != "true" {
			t.Errorf("%s: unavailable line carries no reason text", sel)
		}
	}
	if got := browser.EvalString(t, `document.querySelector('[data-metric="post_confirmation_defect_rate"]').textContent`); !strings.Contains(got, "no mature confirmations") {
		t.Errorf("unavailable row dropped its reason: %s", got)
	}
	browser.AssertClean(t)
}

// TestInsightsNoPriorDataOnceWithMixedPriors (L3 rev3 fix #4, SPEC §4.3): when some metrics in the
// window carry prior data and most don't, the page never repeats "no prior data" on every row and
// tile without one — a metric lacking a prior shows an empty delta cell everywhere, and the page
// states once, under the tiles, which metrics still have no prior window.
func TestInsightsNoPriorDataOnceWithMixedPriors(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	now := time.Now().UTC()
	measured := domain.BasisMeasured

	eff := liveShapedEfficiency(newGovMockState().efficiency)
	// Exactly two metrics carry a prior; the rest (including the other available metric,
	// cost_per_confirmed_dossier) do not.
	for i := range eff.Diagnostic {
		if eff.Diagnostic[i].Name == "human_interventions_per_confirmed" {
			eff.Diagnostic[i].Prior = domain.Reading[float64]{Value: ptrFloat(2.1), Basis: &measured, Freshness: &now}
		}
	}
	for i := range eff.Weight {
		if eff.Weight[i].Name == "meta_overhead_share" {
			eff.Weight[i].Prior = domain.Reading[float64]{Value: ptrFloat(0.40), Basis: &measured, Freshness: &now}
		}
	}

	srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-key="footer"]`)

	pageText := browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').innerText`)
	if n := strings.Count(pageText, "no prior data"); n > 1 {
		t.Errorf(`"no prior data" appears %d times on the page, want at most once`, n)
	}

	// The metric without a prior shows an empty delta cell, not a repeated line.
	if got := browser.EvalString(t, `String(document.querySelectorAll('[data-verdict="cost_per_confirmed_dossier"] .metric-delta').length)`); got != "0" {
		t.Errorf("cost_per_confirmed_dossier (no prior) rendered %s .metric-delta node(s), want 0", got)
	}
	// The two metrics with a prior still show their real delta.
	if got := browser.EvalString(t, `document.querySelector('[data-verdict="human_interventions_per_confirmed"] .metric-delta')?.dataset.delta`); got == "" {
		t.Errorf("human_interventions_per_confirmed has a prior but shows no delta")
	}
	browser.AssertClean(t)
}

// TestInsightsUnavailableReasonSpacedAndBodySized (L3 rev3 fix #5, SPEC §4.3): an unavailable
// reading renders as "Unavailable <reason>" with visible space between the tag and the reason
// (never "Unavailableno mature confirmations…" run together), at body text size even inside a
// verdict tile — never the tile's large bold monospace.
func TestInsightsUnavailableReasonSpacedAndBodySized(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	eff := liveShapedEfficiency(newGovMockState().efficiency)
	srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-verdict="post_confirmation_defect_rate"] .reading-unavail`)

	tileText := browser.EvalString(t, `document.querySelector('[data-verdict="post_confirmation_defect_rate"] .reading-unavail').textContent`)
	if strings.Contains(tileText, "Unavailableno") {
		t.Errorf("unavailable tile text ran together with no space: %q", tileText)
	}
	if !strings.Contains(tileText, "no mature confirmations") {
		t.Errorf("unavailable tile text dropped its reason: %q", tileText)
	}

	rowText := browser.EvalString(t, `document.querySelector('[data-metric="post_confirmation_defect_rate"] .reading-unavail').textContent`)
	if strings.Contains(rowText, "Unavailableno") {
		t.Errorf("unavailable row text ran together with no space: %q", rowText)
	}

	tileSize := js(`return getComputedStyle(document.querySelector('[data-verdict="post_confirmation_defect_rate"] .reading-unavail')).fontSize`)
	tileWeight := js(`return getComputedStyle(document.querySelector('[data-verdict="post_confirmation_defect_rate"] .reading-unavail')).fontWeight`)
	kpiValueSize := js(`return getComputedStyle(document.querySelector('[data-verdict="cost_per_confirmed_dossier"] .kpi-value')).fontSize`)
	if tileSize == kpiValueSize {
		t.Errorf("unavailable tile text is at the tile's large value size (%s), want body size", tileSize)
	}
	if tileWeight == "700" || tileWeight == "bold" {
		t.Errorf("unavailable tile text is bold (%s), want a plain body weight", tileWeight)
	}
	browser.AssertClean(t)
}

// TestInsightsAttributableCostNamesWindow (L3 rev3 fix #6, SPEC §4.3): the Attributable Cost
// subtitle names the actual window ("in the last 28 days"), never the placeholder "window W".
func TestInsightsAttributableCostNamesWindow(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	eff := liveShapedEfficiency(newGovMockState().efficiency)
	srv := insightsServer(t, func(int) domain.EfficiencyView { return eff })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-section="dossier-costs"]`)

	text := browser.EvalString(t, `document.querySelector('[data-section="dossier-costs"]').innerText`)
	if strings.Contains(text, "window W") {
		t.Errorf("attributable cost subtitle still prints the placeholder %q: %s", "window W", text)
	}
	if !strings.Contains(text, "28 days") {
		t.Errorf("attributable cost subtitle does not name the actual window: %s", text)
	}
	browser.AssertClean(t)
}
