package webui_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
)

func ptrTime(t time.Time) *time.Time { return &t }

func coverageShapedEfficiency(base domain.EfficiencyView) domain.EfficiencyView {
	now := base.AsOf
	measured := domain.BasisMeasured
	base.Primary = []domain.MetricReading{
		{
			Name: "cost_per_confirmed_dossier", Category: "primary",
			Reading:    domain.Reading[float64]{Value: ptrFloat(6.07), Basis: &measured, Freshness: &now, Note: "missing shared run cost: no price declared (1)"},
			Ratio:      &domain.MetricRatio{Numerator: 1, Denominator: 2},
			SampleSize: 2, Evidence: domain.EmptyEvidence(),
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

func TestInsightsFractionsMatchValues(t *testing.T) {
	t.Parallel()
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

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/efficiency")
	browser.WaitSelector(t, `[data-metric="cost_per_confirmed_dossier"]`)
	browser.AssertClean(t)

	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	verdict := js(`return document.querySelector('[data-verdict="cost_per_confirmed_dossier"]').innerText`)
	if !strings.Contains(verdict, "partial") || !strings.Contains(verdict, "1 of 2 items priced") || !strings.Contains(verdict, "missing shared run cost") {
		t.Errorf("cost verdict missing coverage: %s", verdict)
	}
	cost := js(`return document.querySelector('tr[data-metric="cost_per_confirmed_dossier"]').innerText`)
	if !strings.Contains(cost, "$6.07") {
		t.Errorf("cost row missing its value: %s", cost)
	}
	if !strings.Contains(cost, "partial") || !strings.Contains(cost, "1 of 2 items priced") {
		t.Errorf("cost row's coverage is not marked partial with its counts: %s", cost)
	}

	share := js(`return document.querySelector('tr[data-metric="meta_overhead_share"]').innerText`)
	if !strings.Contains(share, "28.9%") {
		t.Errorf("meta-overhead row missing its value: %s", share)
	}
	if !strings.Contains(share, "partial") || !strings.Contains(share, "2425 of 3122 runs priced") {
		t.Errorf("meta-overhead row's coverage is not marked partial with its counts: %s", share)
	}
	browser.AssertClean(t)
}

// TestInsightsRangeShowsDataSince: when the ledger's oldest dossier is younger than a window, that
// window and every longer one read back no further than history_since and so show the same
// numbers as a shorter one — the page must say "Data since <date>" and disable the windows that
// reach past it, instead of leaving them looking stuck on identical values (SPEC §5.2 item 7).
func TestInsightsRangeShowsDataSince(t *testing.T) {
	t.Parallel()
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

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/efficiency")
	browser.WaitSelector(t, `[data-key="footer"]`)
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

func TestInsightsRendersModelUse(t *testing.T) {
	t.Parallel()
	chrome := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		at := view.AsOf
		view.ModelUse = []domain.ModelUseRow{
			{
				Runtime:            "claude",
				Model:              "alice-pro",
				Effort:             "high",
				Role:               domain.RunWorker,
				Runs:               12,
				Tokens:             domain.Measured(420_000.0, at),
				RuntimeTokenShare:  domain.Measured(0.75, at),
				FirstPassRate:      domain.Measured(0.85, at),
				TokensPerConfirmed: domain.Measured(140_000.0, at),
				CostPerConfirmed:   domain.Measured(2.40, at),
			},
			{
				Runtime:            "codex",
				Model:              "bob-lite",
				Effort:             "medium",
				Role:               domain.RunReviewer,
				Runs:               4,
				Tokens:             domain.Partial(30_000.0, domain.Coverage{Counted: 3, Of: 4}, "", at),
				RuntimeTokenShare:  domain.Partial(0.25, domain.Coverage{Counted: 3, Of: 4}, "", at),
				FirstPassRate:      domain.Unavailable[float64]("worker runs only", at),
				TokensPerConfirmed: domain.Unavailable[float64]("no confirmed items", at),
				CostPerConfirmed:   domain.Unavailable[float64]("no confirmed items", at),
			},
		}
		return view
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chrome)

	shotDir := os.Getenv("TEUET_SCREENSHOT_DIR")
	for _, tc := range []struct {
		width  int
		mobile bool
		name   string
	}{
		{1280, false, "efficiency-model-use-1280.png"},
		{390, true, "efficiency-model-use-390.png"},
	} {
		setViewport(t, browser, tc.width, 900, tc.mobile)
		browser.Navigate(t, srv.URL+"/#/insights/efficiency")
		browser.WaitSelector(t, `[data-table="model-use"]`)

		if got := browser.EvalInt(t, `document.querySelectorAll('[data-section="model-use"] tbody tr').length`); got != 2 {
			t.Fatalf("at %d px, model-use rows = %d, want 2", tc.width, got)
		}
		text := browser.EvalString(t, `document.querySelector('[data-section="model-use"]').textContent + [...document.querySelectorAll('.note')].map((n) => n.ariaLabel).join(' ')`)
		for _, want := range []string{"Model use", "claude", "alice-pro@high", "worker", "420,000", "75", "85", "140,000", "$2.40", "codex", "bob-lite@medium", "reviewer", "30,000", "3 of 4 runs", "does not apply"} {
			if !strings.Contains(text, want) {
				t.Errorf("at %d px, model-use missing %q in %q", tc.width, want, text)
			}
		}
		if pageWidth := browser.EvalInt(t, `document.documentElement.scrollWidth`); pageWidth > tc.width {
			t.Errorf("at %d px, page overflows: scrollWidth=%d", tc.width, pageWidth)
		}
		if tc.mobile {
			if got := browser.Eval(t, `(() => {
				const wrap = document.querySelector('[data-key="model-use"]');
				const tokens = wrap.querySelector('td[data-label="Tokens"]');
				return wrap.scrollWidth <= wrap.clientWidth && tokens?.innerText.includes('420,000')
					&& getComputedStyle(tokens, '::before').content.includes('Tokens');
			})()`); got != true {
				t.Errorf("at 390 px, expected labelled model tokens without horizontal scrolling")
			}
		}
		browser.EvalString(t, `(() => { document.querySelector('[data-section="model-use"]').scrollIntoView({block: 'start'}); return 'ok'; })()`)
		var resp struct{ Data string }
		browser.Call(t, "Page.captureScreenshot", map[string]any{"format": "png"}, &resp)
		raw, err := base64.StdEncoding.DecodeString(resp.Data)
		if err != nil {
			t.Fatalf("decode screenshot %s: %v", tc.name, err)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(raw))
		if err != nil || cfg.Width != tc.width || cfg.Height != 900 {
			t.Fatalf("screenshot %s invalid: %dx%d err=%v", tc.name, cfg.Width, cfg.Height, err)
		}
		if shotDir != "" {
			if err := os.WriteFile(filepath.Join(shotDir, tc.name), raw, 0o644); err != nil {
				t.Fatalf("write screenshot %s: %v", tc.name, err)
			}
		}
		browser.AssertClean(t)
	}
}

func TestEfficiencyTokenReportBilingual(t *testing.T) {
	t.Parallel()
	browser := cdp.Start(t, t.Context(), cdp.RequireChromium(t))
	tally := domain.TokenTally{
		Tokens:     new(int64(2468)),
		TokenParts: domain.TokenParts{Input: new(int64(1000)), CacheWrite: new(int64(1268)), Output: new(int64(200)), Turns: new(int64(2))},
	}
	partial, estimated := tally, tally
	partial.Coverage = &domain.Coverage{Counted: 3, Estimated: 1, Of: 5}
	estimated.Coverage = &domain.Coverage{Counted: 1, Estimated: 1, Of: 1}
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		view.DossierCosts = []domain.DossierCostRow{{DossierID: "item-bob", CostUSD: domain.Reading[float64]{
			Value: new(1.5), Basis: new(domain.BasisEstimated), Note: domain.NoteCacheWritesAsInput}}}
		view.TokenReport = &domain.TokenReport{
			Stages: []domain.TokenGroup{
				{Name: "rework", Runs: 5, TokenTally: partial, CacheWriteCoverage: &domain.Coverage{Counted: 1, Of: 3}, Share: new(1.0)},
				{Name: "audit", Runs: 1, TokenTally: domain.TokenTally{Tokens: new(int64(100)), TokenParts: domain.TokenParts{Input: new(int64(80)), CacheRead: new(int64(10)), Output: new(int64(10))}}, CacheWriteCoverage: &domain.Coverage{Counted: 0, Of: 1}},
				{Name: "supervisor", Runs: 1, TokenTally: domain.TokenTally{Unavailable: "transcript_unavailable"}},
			},
			FurtherRounds: []domain.TokenGroup{
				{Name: "conflict", Runs: 1, TokenTally: domain.TokenTally{Tokens: new(int64(400))}, Share: new(0.25)},
			},
			Confirmed: domain.ConfirmedTokenCost{
				Count: 3, Mean: new(500.0), Median: new(400.0), TopTenthMean: new(900.0),
				ByTaskType: []domain.ConfirmedTaskTypeTokens{
					{TaskType: "bugfix", Count: 2, Mean: new(300.0), Median: new(300.0)},
					{TaskType: domain.NoTaskType, Count: 1, Mean: new(900.0), Median: new(900.0)},
				},
			},
			Expensive: []domain.ExpensiveRun{
				{ID: "run-alice", Item: "item-bob", Stage: "rework", Model: "example-model",
					TokenTally: tally, BeforeFirstWrite: new(int64(1000)), AfterFirstWrite: new(int64(1468)),
					WorkingSeconds: new(12.0), WaitingSeconds: new(3.0), InputPerTurn: new(500.0)},
				{ID: "run-bob", Item: "item-bob", Stage: "rework", Model: "example-model", TokenTally: estimated},
			},
		}
		return view
	})
	for _, locale := range []struct {
		lang string
		note string
		want []string
	}{
		{"en", "est.: cache writes are priced as input", []string{"Breakdown from", "3 of 5 runs, 1 estimated", "1 of 3 runs", "0 of 1 runs", "breakdown estimated", "Cache write", "1,268", "Tokens by stage", "Rework", "Further rounds by cause", "Conflict", "Task type", "bugfix", "No task type", "Before first write", "After first write", "Not available", "1,468", "transcript unavailable", "Waiting", "Working", "2 turns", "2,468"}},
		{"zh", "估算: 缓存写入按输入价格计算", []string{"分项来自", "5 次运行中的 3 次，其中 1 次为估算", "3 次运行中的 1 次", "1 次运行中的 0 次", "分项为估算", "缓存写入", "1,268", "各阶段 Token 用量", "返工", "后续轮次（按原因）", "合并冲突", "任务类型", "bugfix", "无任务类型", "首次写入前", "首次写入后", "暂无", "1,468", "会话记录不可用", "等待", "工作", "2 轮", "2,468"}},
	} {
		browser.Navigate(t, srv.URL+"/?locale="+locale.lang+"#/insights/efficiency")
		browser.Eval(t, fmt.Sprintf(`localStorage.setItem("teuet.lang", %q)`, locale.lang))
		for _, width := range []int{1280, 390} {
			setViewport(t, browser, width, 900, width == 390)
			browser.Navigate(t, fmt.Sprintf("%s/?locale=%s&width=%d#/insights/efficiency", srv.URL, locale.lang, width))
			browser.WaitSelector(t, `[data-section="token-report"] table`)
			got := browser.EvalString(t, `document.querySelector('[data-section="token-report"]').textContent`)
			for _, want := range locale.want {
				if !strings.Contains(got, want) {
					t.Errorf("%s %d px missing %q in %q", locale.lang, width, want, got)
				}
			}
			if got := browser.EvalString(t, `document.querySelector('[data-section="dossier-costs"] [data-dossier-id="item-bob"] td.num .note').ariaLabel`); got != locale.note {
				t.Errorf("%s estimate title = %q, want %q", locale.lang, got, locale.note)
			}
			if got := browser.EvalInt(t, `document.documentElement.scrollWidth`); got > width {
				t.Errorf("%s %d px overflows to %d", locale.lang, width, got)
			}
			if width == 390 && browser.Eval(t, `[...document.querySelectorAll('[data-section="token-report"] .table-wrap')]
				.every(w => w.scrollWidth <= w.clientWidth)`) != true {
				t.Errorf("%s token tables overflow at 390 px", locale.lang)
			}
			browser.AssertClean(t)
		}
	}
}
