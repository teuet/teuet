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
				Tokens:             domain.Unavailable[float64]("usage reported for 3 of 4 runs (below 80%)", at),
				RuntimeTokenShare:  domain.Unavailable[float64]("usage reported for 3 of 4 runs (below 80%)", at),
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
		browser.WaitSelector(t, `[data-section="model-use"] .model-use-table`)

		if got := browser.EvalInt(t, `document.querySelectorAll('.model-use-table tbody tr').length`); got != 2 {
			t.Fatalf("at %d px, model-use rows = %d, want 2", tc.width, got)
		}
		text := browser.EvalString(t, `document.querySelector('[data-section="model-use"]').textContent`)
		for _, want := range []string{"Model use", "claude", "alice-pro@high", "worker", "420,000", "75", "85", "140,000", "$2.40", "codex", "bob-lite@medium", "reviewer", "3 of 4"} {
			if !strings.Contains(text, want) {
				t.Errorf("at %d px, model-use missing %q in %q", tc.width, want, text)
			}
		}
		if pageWidth := browser.EvalInt(t, `document.documentElement.scrollWidth`); pageWidth > tc.width {
			t.Errorf("at %d px, page overflows: scrollWidth=%d", tc.width, pageWidth)
		}
		if tc.mobile {
			if got := browser.EvalString(t, `getComputedStyle(document.querySelector('.model-use-wrap')).overflowX`); got != "auto" && got != "scroll" {
				t.Errorf("at 390 px, .model-use-wrap overflow-x = %q, want auto or scroll", got)
			}
			if scrolls := browser.EvalInt(t, `(() => { const w = document.querySelector('.model-use-wrap'); return w.scrollWidth > w.clientWidth ? 1 : 0; })()`); scrolls != 1 {
				t.Errorf("at 390 px, expected .model-use-wrap to scroll horizontally inside its own container")
			}
			if got := browser.EvalString(t, `getComputedStyle(document.querySelector('.model-use-table thead')).display`); got == "none" {
				t.Errorf("at 390 px, expected .model-use-table to remain a single table with visible thead")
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
		Tokens:      new(int64(2468)),
		TokenParts:  domain.TokenParts{Input: new(int64(1000)), CacheWrite: new(int64(1268)), Output: new(int64(200)), Turns: new(int64(2))},
		Unavailable: "token_parts_not_reported",
	}
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		view := liveShapedEfficiency(newGovMockState().efficiency)
		view.DossierCosts = []domain.DossierCostRow{{DossierID: "item-bob", CostUSD: domain.Reading[float64]{
			Value: new(1.5), Basis: new(domain.BasisEstimated), Note: domain.NoteCacheWritesAsInput}}}
		view.TokenReport = &domain.TokenReport{
			Stages: []domain.TokenGroup{
				{Name: "rework", Runs: 1, TokenTally: tally, Share: new(1.0)},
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
				{ID: "run-bob", Item: "item-bob", Stage: "rework", Model: "example-model", TokenTally: tally},
			},
		}
		return view
	})
	for _, locale := range []struct {
		lang string
		note string
		want []string
	}{
		{"en", "Estimated value: cache writes are priced as input", []string{"Cache write", "1,268", "Tokens by stage", "Rework", "Further rounds by cause", "Conflict", "Task type", "bugfix", "No task type", "Before first write", "After first write", "no data", "1,468", "Unavailable (not reported)", "Unavailable (transcript unavailable)", "Waiting", "Working", "2 turns", "2,468"}},
		{"zh", "估算值: 缓存写入按输入价格计算", []string{"缓存写入", "1,268", "各阶段 Token 用量", "返工", "后续轮次（按原因）", "合并冲突", "任务类型", "bugfix", "无任务类型", "首次写入前", "首次写入后", "无数据", "1,468", "不可用（未报告）", "不可用（会话记录不可用）", "等待", "工作", "2 轮", "2,468"}},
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
			if got := browser.EvalString(t, `document.querySelector('[data-section="dossier-costs"] [data-dossier-id="item-bob"] .pill-estimated').title`); got != locale.note {
				t.Errorf("%s estimate title = %q, want %q", locale.lang, got, locale.note)
			}
			if got := browser.EvalInt(t, `document.documentElement.scrollWidth`); got > width {
				t.Errorf("%s %d px overflows to %d", locale.lang, width, got)
			}
			browser.AssertClean(t)
		}
	}
}
