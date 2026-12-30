package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestInsightsRefreshesEfficiencyAtMostPerMinute covers live-budget requirement 6: a live SSE
// tick re-reads Insights' shown section (app.js's scheduleRefresh -> mod.update), and on a busy
// ledger that fires roughly every 8s; Efficiency must not refetch on every one of those, only at
// most once per 60s. The page's own Date.now is overridden so the 60s boundary is crossed
// deterministically, never by an actual 60-second wait.
// insightsEfficiencyServer serves the Insights page over a mock API that counts efficiency
// requests and streams one SSE event per value sent on the returned channel.
func insightsEfficiencyServer(t *testing.T) (*httptest.Server, chan struct{}, *atomic.Int64) {
	t.Helper()
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)

	var efficiencyRequests atomic.Int64
	events := make(chan struct{}, 16)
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
	mux.HandleFunc("/api/v1/views/goals", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"as_of": eff.AsOf})
	})
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		efficiencyRequests.Add(1)
		writeTestJSON(w, http.StatusOK, eff)
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		cursor := 0
		for {
			select {
			case <-r.Context().Done():
				return
			case <-events:
				cursor++
				fmt.Fprintf(w, "id: %d\ndata: {\"cursor\":%d}\n\n", cursor, cursor)
				flusher.Flush()
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, events, &efficiencyRequests
}

func loadInsightsEfficiency(t *testing.T) (*cdp.Page, chan struct{}, *atomic.Int64) {
	t.Helper()
	chromeBin := cdp.RequireChromium(t)
	srv, events, efficiencyRequests := insightsEfficiencyServer(t)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	browser := cdp.Start(t, ctx, chromeBin)

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	if got := efficiencyRequests.Load(); got != 1 {
		t.Fatalf("cold load issued %d efficiency requests, want 1", got)
	}

	return browser, events, efficiencyRequests
}

func holdInsightsClock(t *testing.T, browser *cdp.Page) func(int) {
	t.Helper()
	// Freeze the page's own clock (not real time) so both app.js's 2s refresh debounce and
	// the 60s live-refresh boundary move only when this test moves them, deterministically.
	browser.Eval(t, holdClock)
	browser.Eval(t, `(() => {
		window.__insightsNow = Date.now();
		Date.now = () => window.__insightsNow;
		window.__healthReads = 0;
		window.__inFlight = 0;
		const origFetch = window.fetch;
		window.fetch = (url, opts) => {
			const s = String(url);
			if (s === "/api/v1/health") window.__healthReads++;
			if (s.startsWith("/api/v1/events/stream")) return origFetch(url, opts);
			window.__inFlight++;
			const p = origFetch(url, opts);
			p.finally(() => { window.__inFlight--; });
			return p;
		};
	})()`)
	return func(healthBefore int) {
		t.Helper()
		browser.Wait(t, fmt.Sprintf(`window.__healthReads > %d && window.__inFlight === 0`, healthBefore))
		browser.Eval(t, `new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))`)
		browser.Wait(t, `window.__inFlight === 0`)
	}
}

func TestInsightsRefreshesEfficiencyAtMostPerMinute(t *testing.T) {
	t.Parallel()
	browser, events, efficiencyRequests := loadInsightsEfficiency(t)
	waitSettled := holdInsightsClock(t, browser)

	// A burst of live SSE ticks within the same 60s window can start at most one extra refetch
	// even though several ticks landed.
	healthBefore := browser.EvalInt(t, `window.__healthReads`)
	for i := 0; i < 5; i++ {
		events <- struct{}{}
		if i == 0 {
			browser.Wait(t, `window.__clock.timers.size > 0`)
		}
		browser.Eval(t, `window.__clock.advance(300)`)
	}
	browser.Eval(t, `window.__clock.advance(2000)`)
	waitSettled(healthBefore)
	afterBurst := efficiencyRequests.Load()
	if afterBurst > 2 {
		t.Fatalf("a burst of live ticks inside 60s issued %d efficiency requests, want at most 2 (cold load + one coalesced live refresh)", afterBurst)
	}

	// Still inside 60s of the last live refresh: another tick must not issue a new request.
	healthBefore = browser.EvalInt(t, `window.__healthReads`)
	events <- struct{}{}
	browser.Wait(t, `window.__clock.timers.size > 0`)
	browser.Eval(t, `window.__clock.advance(2000)`)
	waitSettled(healthBefore)
	if got := efficiencyRequests.Load(); got != afterBurst {
		t.Fatalf("a live tick inside the 60s window issued a new efficiency request: %d -> %d", afterBurst, got)
	}

	// Cross the 60s boundary on the page's own clock, then the next live tick refetches.
	browser.Eval(t, `window.__insightsNow += 61000;`)
	events <- struct{}{}
	browser.Wait(t, `window.__clock.timers.size > 0`)
	browser.Eval(t, `window.__clock.advance(2000)`)
	waitUntil(t, "efficiency refetch after 60s window", func() bool { return efficiencyRequests.Load() > afterBurst })
	browser.AssertClean(t)
}

func TestInsightsEfficiencyRetryRefetchesImmediately(t *testing.T) {
	srv, _, requests := insightsEfficiencyServer(t)
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Call(t, "Page.enable", nil, nil)
	browser.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `(() => {
		const now = Date.now();
		Date.now = () => now;
		const fetch = window.fetch.bind(window);
		window.efficiencyAttempts = 0;
		window.fetch = (url, ...args) => {
			if (String(url).startsWith("/api/v1/views/efficiency?") && ++window.efficiencyAttempts === 1) {
				return Promise.resolve(new Response("temporarily unavailable", { status: 503 }));
			}
			return fetch(url, ...args);
		};
	})()`}, nil)
	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	const retry = `[data-action="retry"]`
	browser.WaitSelector(t, retry)
	browser.Click(t, retry)
	browser.Eval(t, `new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))))`)
	if got := browser.EvalInt(t, `window.efficiencyAttempts`); got != 2 {
		t.Fatalf("Efficiency attempts after clicking Retry = %d, want 2", got)
	}
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	if got := requests.Load(); got != 1 {
		t.Fatalf("Efficiency requests that reached the recovered server = %d, want 1", got)
	}
}
