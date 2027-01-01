package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// insightsServer serves the real shell (real styles, real motion layer) over the gov mock's API, with an efficiency view built by eff(days); a 7-day window answers slowly.
func insightsServer(t *testing.T, eff func(days int) domain.EfficiencyView) *httptest.Server {
	t.Helper()
	mock := newGovMockState()
	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	mux.Handle("/api/", mock.handler(t))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	mux.HandleFunc("/api/v1/audit", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		from, _ := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		to, _ := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
		days := int((to.Sub(from) + time.Hour) / (24 * time.Hour))
		writeTestJSON(w, http.StatusOK, eff(days))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func eventIDs(n int) []domain.ID {
	ids := make([]domain.ID, n)
	for i := range ids {
		ids[i] = domain.ID(fmt.Sprintf("id-EV%04d", i))
	}
	return ids
}

func setViewport(t *testing.T, b *cdp.Page, width, height int, mobile bool) {
	t.Helper()
	b.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": mobile}, nil)
}

// TestInsightsEvidenceNeverInlineAndPhoneReadable: a metric with 196 events prints no ids inline, "evidence (196)" opens the drawer,
// the page stays short at 1440px, and at 390px every metric is a readable stacked block.
func TestInsightsEvidenceNeverInlineAndPhoneReadable(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		eff := liveShapedEfficiency(newGovMockState().efficiency)
		eff.Evidence = domain.Evidence{EventIDs: eventIDs(196), ArtifactHashes: []domain.Hash{}}
		for _, list := range [][]domain.MetricReading{eff.Primary, eff.Diagnostic, eff.Weight} {
			for i := range list {
				list[i].Evidence = domain.Evidence{EventIDs: eventIDs(196), ArtifactHashes: []domain.Hash{}}
			}
		}
		return eff
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	setViewport(t, browser, 1440, 900, false)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	browser.AssertClean(t)

	// Never more than two event ids in any text, so no element can hold more.
	if got := js(`return (document.querySelector('[data-view="insights"]').textContent.match(/\bid-EV\d+/g) || []).length`); got != "0" {
		t.Errorf("event ids printed inline: %s", got)
	}
	// The evidence control is a small icon button (not a spelled-out line); the count lives in its accessible name.
	if got := js(`return document.querySelector('[data-metric="meta_overhead_share"] .evidence-link').getAttribute('aria-label')`); !strings.Contains(got, "evidence (196 events)") {
		t.Errorf("evidence control aria-label = %q, want it to contain evidence (196 events)", got)
	}
	if got := js(`return document.querySelectorAll('[data-view="insights"] details:not([open]):not(.reading-unavail)').length`); got != "0" {
		t.Errorf("collapsed details: %s", got)
	}
	if got := browser.EvalInt(t, `document.documentElement.scrollHeight`); got >= 4500 {
		t.Errorf("page height at 1440px = %d, want under 4500", got)
	}

	// The link opens the drawer with the ids.
	browser.Eval(t, `document.querySelector('[data-metric="meta_overhead_share"] .evidence-link').click()`)
	browser.Wait(t, `!document.querySelector('#evidence-drawer').classList.contains('hidden') && document.querySelector('#drawer-sub').textContent.includes('196')`)

	// Both sections render, the two-item switch marks the active one.
	if got := js(`return document.querySelector('.insights-switch [aria-current="page"]').dataset.sectionLink`); got != "efficiency" {
		t.Errorf("active switch item = %q", got)
	}
	browser.Navigate(t, srv.URL+"/?r=2#/insights/evolution")
	browser.WaitSelector(t, `[data-view="evolution"]`)
	if got := js(`return document.querySelector('.insights-switch [aria-current="page"]').dataset.sectionLink`); got != "evolution" {
		t.Errorf("active switch item = %q on evolution", got)
	}

	// Phone: stacked metric blocks, readable columns.
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, srv.URL+"/?r=3#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	bad := js(`const out = [];
		for (const n of document.querySelectorAll('.metric-label')) {
			const lines = n.getBoundingClientRect().height / parseFloat(getComputedStyle(n).lineHeight);
			if (lines > 2.05) out.push('name ' + n.textContent + ' on ' + lines.toFixed(1) + ' lines');
		}
		for (const n of document.querySelectorAll('[data-view="efficiency"] td, .kpi-block')) {
			if (n.textContent.trim() && n.getBoundingClientRect().width < 120 && !n.colSpan) out.push('narrow ' + n.textContent.slice(0, 30) + ' ' + n.getBoundingClientRect().width);
		}
		for (const tb of document.querySelectorAll('.metric-table')) if (getComputedStyle(tb.querySelector('thead')).display !== 'none') out.push('table head visible on the phone');
		if (document.documentElement.scrollWidth > 390) out.push('horizontal overflow ' + document.documentElement.scrollWidth);
		return out.join('; ')`)
	if bad != "" {
		t.Errorf("phone layout: %s", bad)
	}
	browser.AssertClean(t)
}

// TestInsightsWindowSwitchKeepsNumbersAndTicks: switching window or section keeps the chrome nodes, never shows "Loading",
// dims the old numbers until the new arrive, ticks to them, and the switch mark slides in 200ms.
func TestInsightsWindowSwitchKeepsNumbersAndTicks(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	hold7d := make(chan struct{})
	srv := insightsServer(t, func(days int) domain.EfficiencyView {
		eff := liveShapedEfficiency(newGovMockState().efficiency)
		if days == 7 {
			<-hold7d
			eff.Primary[1].Reading.Value = ptrFloat(9.5)
		}
		return eff
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	setViewport(t, browser, 1440, 900, false)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	const cost = `[data-verdict="cost_per_confirmed_dossier"] .kpi-value`
	browser.WaitSelector(t, cost)
	if got := js(`return document.querySelector('` + cost + `').textContent`); got != "$5.07" {
		t.Fatalf("28d cost = %s", got)
	}

	// Remember the chrome nodes, watch every text the cost shows and any "Loading" word.
	browser.Eval(t, `(() => {
		window.__chrome = [document.querySelector('.page-header'), document.querySelector('.insights-switch'), document.querySelector('.switch-mark')];
		window.__costNode = document.querySelector('`+cost+`');
		window.__seen = []; window.__loading = false;
		new MutationObserver(() => {
			const text = window.__costNode.textContent;
			if (window.__seen[window.__seen.length - 1] !== text) window.__seen.push(text);
		}).observe(window.__costNode, { subtree: true, childList: true, characterData: true });
		new MutationObserver(() => {
			if (document.querySelector('.insights-body')?.textContent.includes('Loading')) window.__loading = true;
		}).observe(document.querySelector('[data-view="insights"]'), { subtree: true, childList: true, characterData: true });
		[...document.querySelectorAll('.insights-window-switch button')].find((b) => b.textContent === '7d').click();
	})()`)

	// While the 7d answer is pending the old numbers stay, dimmed.
	browser.Wait(t, `document.querySelector('.insights-body').hasAttribute('data-stale')`)
	if got := js(`return document.querySelector('` + cost + `').textContent`); got != "$5.07" {
		t.Errorf("old number replaced before the new window arrived: %s", got)
	}
	browser.Wait(t, `getComputedStyle(document.querySelector('.insights-body')).opacity === '0.6'`)
	close(hold7d)

	browser.Wait(t, `document.querySelector('`+cost+`').textContent === '$9.50' && !document.querySelector('.insights-body').hasAttribute('data-stale')`)
	if got := js(`return window.__chrome.every((n) => n.isConnected) && window.__costNode.isConnected`); got != "true" {
		t.Errorf("chrome or number nodes were replaced on a window switch")
	}
	if got := js(`return window.__seen.join(' > ')`); got != "$9.50" {
		t.Errorf("number invented intermediate values instead of showing final value at once: %s", got)
	}
	if got := js(`return window.__loading`); got != "false" {
		t.Errorf("a Loading label appeared")
	}

	// Section switch: same chrome, mark slides over 200ms, body swaps without a reload.
	browser.Eval(t, `document.querySelector('[data-section-link="evolution"]').click()`)
	browser.WaitSelector(t, `[data-view="evolution"]`)
	if got := js(`return window.__chrome.every((n) => n.isConnected) && document.querySelector('.insights-switch').dataset.active`); got != "1" {
		t.Errorf("switch after section change: %s", got)
	}
	if got := js(`return getComputedStyle(document.querySelector('.switch-mark')).transitionDuration`); got != "0.2s" {
		t.Errorf("switch mark transition = %s, want 0.2s", got)
	}
	if got := js(`return window.__loading`); got != "false" {
		t.Errorf("a Loading label appeared on section switch")
	}
	if got := js(`return !!document.querySelector('.insights-windows').hidden`); got != "true" {
		t.Errorf("window buttons should hide on Evolution")
	}
	if !strings.HasSuffix(js(`return location.hash`), "/insights/evolution") {
		t.Errorf("hash = %s", js(`return location.hash`))
	}
	browser.AssertClean(t)
}

func TestInsightsShowsTokenWasteUnit(t *testing.T) {
	chromeBin := cdp.RequireChromium(t)
	srv := insightsServer(t, func(int) domain.EfficiencyView {
		eff := liveShapedEfficiency(newGovMockState().efficiency)
		eff.TokenWaste = []domain.TokenWasteShare{
			{Owner: "alice", Unit: domain.WasteUSD, Total: 1000, Waste: 700, Share: 25, TotalUSD: new(20.0), WasteUSD: new(5.0)},
			{Owner: "bob", Unit: domain.WasteTokens, Total: 200, Waste: 70, Share: 35, PricingReason: "Could not price one run."},
		}
		return eff
	})
	browser := cdp.Start(t, t.Context(), chromeBin)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-section="token-waste"]`)
	got := browser.EvalString(t, `document.querySelector('[data-section="token-waste"]').textContent`)
	for _, want := range []string{"25.0% of estimated cost", "$5", "$20", "700 of 1,000 tokens", "70 of 200 tokens", "Could not price one run."} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	browser.AssertClean(t)
}

func TestInsightsLeftPageDoesNotRewriteAddress(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	for _, target := range []struct {
		name      string
		clicks    []string
		wantHash  string
		wantView  string
		wantTitle string
	}{
		{
			name:      "work",
			clicks:    []string{`a.nav-tab[data-view="work"]`},
			wantHash:  "#/work",
			wantView:  "work",
			wantTitle: "Work - teuet",
		},
		{
			name:      "work_then_activity",
			clicks:    []string{`a.nav-tab[data-view="work"]`, `a.nav-tab[data-view="activity"]`},
			wantHash:  "#/activity",
			wantView:  "activity",
			wantTitle: "Activity - teuet",
		},
	} {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			mock := newGovMockState()
			eff := liveShapedEfficiency(mock.efficiency)
			since := eff.AsOf.Add(-5 * 24 * time.Hour)
			eff.HistorySince = &since

			started := make(chan struct{})
			release := make(chan struct{})
			var effCalls int
			mux := http.NewServeMux()
			mux.Handle("/", webui.Handler())
			mux.Handle("/api/", mock.handler(t))
			mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
			})
			mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			})
			mux.HandleFunc("/api/v1/audit", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"events": []any{}})
			})
			mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})
			mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"as_of": eff.AsOf})
			})
			mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, boardFixture([][]krSpec{{{id: "kr1", title: "KR1", counts: [5]int{1, 0, 0, 0, 0}}}}))
			})
			mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"as_of": eff.AsOf, "events": []any{}, "items": []any{}})
			})
			mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
				effCalls++
				if effCalls == 1 {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				writeTestJSON(w, http.StatusOK, eff)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			browser := cdp.Start(t, ctx, chromeBin)
			js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

			browser.Navigate(t, srv.URL+"/#/insights/efficiency")
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for efficiency request")
			}

			for _, sel := range target.clicks {
				browser.Eval(t, `document.querySelector('`+sel+`').click()`)
			}
			browser.WaitSelector(t, `#view-root > [data-view="`+target.wantView+`"]`)
			browser.Wait(t, `location.hash === '`+target.wantHash+`'`)

			close(release)
			browser.Wait(t, `performance.getEntriesByType('resource').some(e => new URL(e.name).pathname === '/api/v1/views/efficiency' && e.responseEnd > 0)`)
			browser.Eval(t, `new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))`)

			if got := js(`return location.hash`); got != target.wantHash {
				t.Errorf("location.hash = %q, want %q", got, target.wantHash)
			}
			if got := js(`return document.title`); got != target.wantTitle {
				t.Errorf("document.title = %q, want %q", got, target.wantTitle)
			}
			if got := js(`return document.querySelector('#view-root > [data-view]')?.dataset.view`); got != target.wantView {
				t.Errorf("shown view = %q, want %q", got, target.wantView)
			}

			// The way back to Efficiency works and settles on the effective 7d window.
			browser.Eval(t, `document.querySelector('a.nav-tab[data-view="insights"]').click()`)
			browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
			browser.Wait(t, `document.querySelector('[data-days="7"]').getAttribute('aria-checked') === 'true'`)
			if got := js(`return location.hash`); got != "#/insights/efficiency?days=7" {
				t.Errorf("back on efficiency location.hash = %q, want #/insights/efficiency?days=7", got)
			}
			browser.AssertClean(t)
		})
	}
}
