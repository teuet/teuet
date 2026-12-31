package webui_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

// costTablesFixture fills the three cost tables with what makes rows tall: long reasons, a list of run IDs, estimates and long names.
func costTablesFixture() domain.EfficiencyView {
	view := liveShapedEfficiency(newGovMockState().efficiency)
	at := view.AsOf
	estimated := domain.BasisEstimated
	estimate := func(v float64) domain.Reading[float64] {
		return domain.Reading[float64]{Value: &v, Basis: &estimated, Freshness: &at, Note: domain.NoteCacheWritesAsInput}
	}
	coverage := domain.Unavailable[float64]("usage reported for 3 of 4 runs (below 80%)", at)
	runList := domain.Unavailable[float64]("run cost is unavailable for run-a1, run-b2, run-c3, run-d4, run-e5, run-f6", at)
	view.ModelUse = []domain.ModelUseRow{
		{Runtime: "claude", Model: "alice-pro-long-model-name", Effort: "high", Role: domain.RunWorker, Runs: 12,
			Tokens: domain.Measured(1_420_000.0, at), RuntimeTokenShare: domain.Measured(0.75, at), FirstPassRate: domain.Measured(0.85, at),
			TokensPerConfirmed: domain.Measured(140_000.0, at), CostPerConfirmed: estimate(2.4)},
		{Runtime: "codex", Model: "bob-lite", Effort: "medium", Role: domain.RunReviewer, Runs: 4,
			Tokens: coverage, RuntimeTokenShare: coverage, FirstPassRate: domain.Unavailable[float64]("worker runs only", at),
			TokensPerConfirmed: domain.Unavailable[float64]("no confirmed items", at), CostPerConfirmed: runList},
	}
	work := func(kind string, cost domain.Reading[float64]) domain.ProfileWorkType {
		return domain.ProfileWorkType{Worker: kind != "review", WorkType: kind, Complexity: "M", Runs: 25, SuccessRate: domain.Measured(.92, at),
			ReworkRate: domain.Measured(.08, at), MedianDispatchToConfirmed: domain.Measured(840.0, at), Cost: cost}
	}
	view.Profiles = []domain.ModelProfile{{
		Runtime: "claude", Model: "alice-pro-long-model-name", Effort: "high", DeclaredCostShare: domain.Measured(.25, at),
		ByWorkType: []domain.ProfileWorkType{work("all", domain.Measured(1.5, at)), work("build", estimate(12.25)), work("review", runList)},
	}}
	view.DossierCosts = []domain.DossierCostRow{
		{DossierID: "dos-1", Handle: "O2.KR3.W4", Title: "A title long enough that it cannot fit beside the other columns of the table at any width", State: domain.DossierConfirmed, RunCount: 31,
			CostUSD: domain.Measured(647.23, at), MetaUSD: estimate(47.23)},
		{DossierID: "dos-2", Handle: "O1.KR1.W5", Title: "Short", State: domain.DossierRunning, RunCount: 6, CostUSD: runList, MetaUSD: runList},
	}
	return view
}

func costTablesBrowser(t *testing.T, view domain.EfficiencyView) (*cdp.Page, func(string, string, int), func(string)) {
	t.Helper()
	srv := insightsServer(t, func(int) domain.EfficiencyView { return view })
	browser := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	open := func(lang, theme string, width int) {
		t.Helper()
		setViewport(t, browser, width, 844, width == 390)
		browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": theme}}}, nil)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, lang))
		browser.Navigate(t, fmt.Sprintf("%s/?%s-%s-%d#/insights/efficiency", srv.URL, lang, theme, width))
		browser.WaitSelector(t, `html[lang=`+lang+`] [data-section="dossier-costs"] tbody tr`)
		browser.Wait(t, `document.fonts.status === "loaded"`)
	}
	shot := func(name string) {
		t.Helper()
		if dir := os.Getenv("TEUET_SCREENSHOT_DIR"); dir != "" {
			if err := os.WriteFile(filepath.Join(dir, name+".png"), browser.Screenshot(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return browser, open, shot
}

// TestEfficiencyCostTablesCompact: at 1280 px every row of the three cost tables is one line of equal height with
// figures right-aligned under their headings, a reason is one word that opens on hover, focus and tap, and no run ID is in a cell.
// At 390 px a row is at most half as high as before; an item row without a reason was two lines (49 px) and stays two lines.
func TestEfficiencyCostTablesCompact(t *testing.T) {
	t.Parallel()
	browser, open, shot := costTablesBrowser(t, costTablesFixture())
	const tables = `[...document.querySelectorAll('.cost-table')]`
	heights := func() string {
		t.Helper()
		return browser.EvalString(t, tables+`.map((table) => [...table.tBodies[0].rows].map((tr) => Math.round(tr.getBoundingClientRect().height)).join(',')).join(' ')`)
	}

	for _, lang := range []string{"en", "zh"} {
		for _, theme := range []string{"light", "dark"} {
			open(lang, theme, 1280)
			if got := browser.EvalString(t, tables+`.map((table) => {
				const rows = [...table.tBodies[0].rows], h = rows.map((tr) => tr.getBoundingClientRect().height);
				const bad = [];
				if (Math.max(...h) > 32 || Math.max(...h) - Math.min(...h) > 0.5) bad.push('heights ' + h.join(','));
				[...table.tHead.rows[0].cells].forEach((th, i) => rows.forEach((tr) => {
					const td = tr.cells[i], num = td.classList.contains('num'), a = th.getBoundingClientRect(), b = td.getBoundingClientRect();
					if (Math.abs(num ? a.right - b.right : a.left - b.left) > 0.5) bad.push('heading ' + th.textContent);
					if (num && (getComputedStyle(td).textAlign !== 'right' || !getComputedStyle(td).fontFamily.includes('mono'))) bad.push('figure ' + th.textContent);
				}));
				return table.dataset.table + ':' + table.tHead.rows[0].cells.length + ':' + bad.join(';');
			}).join(' ')`); got != "model-use:9: profiles:7: top-items:6:" {
				t.Errorf("%s %s 1280 px: tables = %q, want every column, one equal line of 32 px or less per row, aligned headings", lang, theme, got)
			}
			browser.Eval(t, `document.querySelector('[data-section="model-use"]').scrollIntoView({block: 'start'})`)
			browser.Eval(t, `document.querySelector('[data-table="model-use"] tbody tr:nth-child(2) td:last-child .note').focus()`)
			browser.WaitSelector(t, `.note-pop`)
			shot(fmt.Sprintf("tables-%s-%s-1280", lang, theme))
		}
	}

	open("en", "light", 1280)
	before := heights()
	if got := browser.EvalString(t, `document.querySelector('[data-view="efficiency"]').innerText`); strings.Contains(got, "run-a1") || strings.Contains(got, "below 80%") {
		t.Errorf("a cell shows a run ID or a reason: %q", got)
	}
	// The reason opens on keyboard focus, on hover and on tap, closes when the pointer goes elsewhere, and moves no row.
	pop := `(document.querySelector('.note-pop')?.textContent || '')`
	cost := `[data-table="model-use"] tbody tr:nth-child(2) td:last-child .note`
	away := func() {
		t.Helper()
		browser.Eval(t, `document.activeElement.blur(); document.querySelector('[data-section="model-use"] h2').dispatchEvent(new PointerEvent('pointerover', {bubbles: true}))`)
		if got := browser.EvalString(t, pop); got != "" {
			t.Errorf("the note stays open after the pointer left: %q", got)
		}
	}
	browser.Eval(t, `document.querySelector('`+cost+`').focus()`)
	if got := browser.EvalString(t, pop); got != "Not available: run cost is unavailable for 6 runs" {
		t.Errorf("on focus the note reads %q", got)
	}
	away()
	center := func(axis string) int {
		return browser.EvalInt(t, `(() => { const r = document.querySelector('[data-table="model-use"] .note').getBoundingClientRect(); return Math.round(`+axis+`); })()`)
	}
	browser.Call(t, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": center("r.left + r.width / 2"), "y": center("r.top + r.height / 2")}, nil)
	browser.Wait(t, pop+` === "est.: cache writes are priced as input"`)
	away()
	browser.Click(t, `[data-table="top-items"] tbody tr:nth-child(2) .note`)
	if got := browser.EvalString(t, pop); got != "Not available: run cost is unavailable for 6 runs" {
		t.Errorf("on tap the note reads %q", got)
	}
	if got := heights(); got != before {
		t.Errorf("an open note changed the rows: %s, before %s", got, before)
	}

	// The first column stays in view while a table scrolls sideways.
	setViewport(t, browser, 700, 844, false)
	if got := browser.EvalString(t, `(() => {
		const wrap = document.querySelector('[data-key="model-use"]');
		wrap.scrollLeft = 120;
		const first = wrap.querySelector('tbody td').getBoundingClientRect().left - wrap.getBoundingClientRect().left;
		return wrap.scrollLeft + ' ' + Math.round(first);
	})()`); got != "120 0" {
		t.Errorf("scrolled sideways, scroll and first column offset = %q, want 120 0", got)
	}

	// Phone: names on one line, then label and value pairs. The numbers are the heights of the same rows before this change.
	for _, lang := range []string{"en", "zh"} {
		open(lang, "dark", 390)
		was := map[string]string{"en": "247,366 173,174,213 49,144", "zh": "259,338 181,182,202 49,82"}[lang]
		if got := browser.EvalString(t, `(() => {
			const was = "`+was+`".split(' ').map((s) => s.split(',').map(Number));
			return `+tables+`.flatMap((table, i) => [...table.tBodies[0].rows].map((tr, j) => {
				const h = tr.getBoundingClientRect().height, limit = was[i][j] === 49 ? 49 : was[i][j] / 2;
				const labels = [...tr.querySelectorAll('td.num')].every((td) => getComputedStyle(td, '::before').content.includes(td.dataset.label));
				const shown = [...tr.cells].every((td) => td.getBoundingClientRect().width > 0);
				return h <= limit && labels && shown ? '' : table.dataset.table + ' row ' + j + ': ' + h + ' px, limit ' + limit + ', labels ' + labels + ', shown ' + shown;
			})).filter(Boolean).join('; ');
		})()`); got != "" {
			t.Errorf("%s 390 px: %s", lang, got)
		}
		if got := browser.EvalInt(t, `document.documentElement.scrollWidth`); got > 390 {
			t.Errorf("%s 390 px: page overflows to %d", lang, got)
		}
		browser.Eval(t, `document.querySelector('[data-section="model-use"]').scrollIntoView({block: 'start'})`)
		browser.Click(t, `[data-table="model-use"] tbody tr:nth-child(2) .note`)
		shot("tables-" + lang + "-dark-390")
		browser.Eval(t, `document.querySelector('[data-section="dossier-costs"]').scrollIntoView({block: 'start'})`)
		shot("items-" + lang + "-dark-390")
	}
	browser.AssertClean(t)
}

func TestEfficiencyCostTableCoverage(t *testing.T) {
	t.Parallel()
	view := costTablesFixture()
	large := domain.Partial(1_234_567_890.0, domain.Coverage{Counted: 708, Estimated: 126, Of: 745}, "", view.AsOf)
	large.Basis = new(domain.BasisEstimated)
	large.Note = domain.NoteCacheWritesAsInput
	rate := large
	rate.Value = new(0.75)
	for i := range view.ModelUse {
		r := &view.ModelUse[i]
		r.Runs = 745
		r.Tokens, r.TokensPerConfirmed, r.CostPerConfirmed = large, large, large
		r.RuntimeTokenShare, r.FirstPassRate = rate, rate
	}
	for i := range view.Profiles[0].ByWorkType {
		view.Profiles[0].ByWorkType[i].Cost = large
	}
	for i := range view.DossierCosts {
		view.DossierCosts[i].CostUSD, view.DossierCosts[i].MetaUSD = large, large
	}
	browser, open, shot := costTablesBrowser(t, view)
	for _, lang := range []string{"en", "zh"} {
		want := map[string]string{
			"en": "partial: 708 of 745 runs, 126 estimated · cache writes are priced as input",
			"zh": "部分: 745 次运行中的 708 次，其中 126 次为估算 · 缓存写入按输入价格计算",
		}[lang]
		for _, width := range []int{1280, 390} {
			open(lang, "light", width)
			got := browser.EvalString(t, `[...document.querySelectorAll('.cost-table')].map(table => {
				const wrap = table.parentElement, bounds = wrap.getBoundingClientRect();
				const errors = [];
				if (wrap.scrollWidth > wrap.clientWidth) errors.push(wrap.scrollWidth + ' > ' + wrap.clientWidth);
				for (const td of table.querySelectorAll('td.num')) {
					const range = document.createRange();
					range.selectNodeContents(td);
					const figure = range.getBoundingClientRect();
					if (figure.left < bounds.left - 1 || figure.right > bounds.right + 1 || td.scrollWidth > td.clientWidth ||
						(window.innerWidth === 390 && !getComputedStyle(td, '::before').content.includes(td.dataset.label)))
						errors.push('cut ' + td.dataset.label);
					if (td.textContent.replaceAll(',', '').includes('1234567890')) {
						const mark = td.querySelector('button.note[data-partial]');
						if (!mark || td.querySelectorAll('button').length !== 1 || td.textContent.includes('708'))
							errors.push('mark ' + td.dataset.label);
					}
				}
				for (const row of table.tBodies[0].rows) {
					const count = row.textContent.replaceAll(',', '').split('1234567890').length - 1;
					if (count !== { 'model-use': 3, profiles: 1, 'top-items': 2 }[table.dataset.table]) errors.push('missing figure');
				}
				return table.dataset.table + ':' + [...new Set(errors)].join(', ');
			}).join(' ')`)
			if got != "model-use: profiles: top-items:" {
				t.Errorf("%s %d px: %s", lang, width, got)
			}
			browser.Eval(t, `document.querySelector('[data-section="model-use"]').scrollIntoView({block:'start'})`)
			shot(fmt.Sprintf("coverage-%s-%d", lang, width))
			const mark = `document.querySelector('[data-table="model-use"] tbody td:last-child .note')`
			const pop = `document.querySelector('.note-pop')?.textContent || ''`
			browser.Eval(t, mark+`.focus()`)
			if got := browser.EvalString(t, pop); got != want {
				t.Errorf("%s %d px on focus: %q", lang, width, got)
			}
			browser.Eval(t, mark+`.blur(); document.body.dispatchEvent(new PointerEvent('pointerover', {bubbles:true}))`)
			point := browser.Eval(t, `(() => {
				const r = `+mark+`.getBoundingClientRect();
				return {x: r.left + r.width / 2, y: r.top + r.height / 2};
			})()`).(map[string]any)
			if width == 1280 {
				point["type"] = "mouseMoved"
				browser.Call(t, "Input.dispatchMouseEvent", point, nil)
			} else {
				browser.Call(t, "Input.dispatchTouchEvent", map[string]any{"type": "touchStart", "touchPoints": []any{point}}, nil)
				browser.Call(t, "Input.dispatchTouchEvent", map[string]any{"type": "touchEnd", "touchPoints": []any{}}, nil)
			}
			browser.Wait(t, fmt.Sprintf("(%s) === %q", pop, want))
			shot(fmt.Sprintf("coverage-note-%s-%d", lang, width))
		}
	}
	browser.AssertClean(t)
}

func TestEfficiencyCostTablesLongBreakdownReason(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	view := costTablesFixture()
	at := view.AsOf
	parts := make([]string, 2000)
	for i := range parts {
		parts[i] = fmt.Sprintf("token breakdown is unavailable for claude/sonnet (run run-%03d)", i+1)
	}
	longBreakdown := domain.Unavailable[float64](strings.Join(parts, "; "), at)
	missingModel := domain.Unavailable[float64]("run run-m1 did not record a model; run run-m2 did not record a model", at)
	view.ModelUse[1].CostPerConfirmed = longBreakdown
	view.Profiles[0].ByWorkType[2].Cost = longBreakdown
	view.DossierCosts[1].CostUSD = missingModel

	srv := insightsServer(t, func(int) domain.EfficiencyView { return view })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chrome)

	for _, tc := range []struct {
		lang      string
		breakdown string
		noModel   string
	}{
		{"en", "Not available: token breakdown is unavailable for 2000 runs", "Not available: 2 runs did not record a model"},
		{"zh", "暂无: 2000 次运行的令牌用量明细不可用", "暂无: 2 次运行未记录模型"},
	} {
		setViewport(t, browser, 1280, 844, false)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, tc.lang))
		browser.Navigate(t, fmt.Sprintf("%s/?breakdown-%s#/insights/efficiency", srv.URL, tc.lang))
		browser.WaitSelector(t, `html[lang=`+tc.lang+`] [data-section="dossier-costs"] tbody tr`)

		for _, sel := range []string{
			`[data-table="model-use"] tbody tr:nth-child(2) td:last-child .note`,
			`[data-table="profiles"] tbody tr:nth-child(3) td:nth-child(6) .note`,
		} {
			browser.Eval(t, `document.querySelector('`+sel+`').focus()`)
			got := browser.EvalString(t, `document.querySelector('.note-pop')?.textContent || ''`)
			if got != tc.breakdown {
				t.Errorf("%s %s note = %q, want %q", tc.lang, sel, got, tc.breakdown)
			}
			if h := browser.EvalInt(t, `Math.round(document.querySelector('.note-pop')?.getBoundingClientRect().height || 0)`); h > 60 {
				t.Errorf("%s %s note-pop height = %d px, want <= 60", tc.lang, sel, h)
			}
		}

		browser.Eval(t, `document.querySelector('[data-table="top-items"] tbody tr:nth-child(2) td:nth-child(4) .note').focus()`)
		if got := browser.EvalString(t, `document.querySelector('.note-pop')?.textContent || ''`); got != tc.noModel {
			t.Errorf("%s missing-model note = %q, want %q", tc.lang, got, tc.noModel)
		}
	}
	browser.AssertClean(t)
}
