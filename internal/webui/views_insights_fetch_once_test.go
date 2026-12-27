package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestInsightsFetchesEfficiencyOnce: a cold load (no prior data in this tab's cache) whose ledger
// history is shorter than the default 28d window must settle on the effective window and issue
// exactly one /views/efficiency request -- never 28d first and then a second, history-bounded
// request (the regression network log showed 28d, then 7d, then a 7d re-fetch every ~5s; audit
// finding 2FXWYOUF: even an empty cache must not double-fetch).
func TestInsightsFetchesEfficiencyOnce(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	mock := newGovMockState()
	eff := liveShapedEfficiency(mock.efficiency)
	// The ledger's oldest dossier is 5 days old: every window the UI offers (7/14/28/90) reads
	// back no further than that, shorter than the 28d default this page would otherwise request.
	since := eff.AsOf.Add(-5 * 24 * time.Hour)
	eff.HistorySince = &since

	var efficiencyRequests atomic.Int64
	var requestedDays atomic.Int64
	mux := http.NewServeMux()
	started := make(chan struct{})
	ui := webui.Handler()
	mux.Handle("/", ui)
	mux.HandleFunc("/startup.js", func(w http.ResponseWriter, r *http.Request) {
		// The data read must begin even with the portal module still in flight.
		select {
		case <-started:
			ui.ServeHTTP(w, r)
		case <-r.Context().Done():
		}
	})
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
		writeTestJSON(w, http.StatusOK, map[string]any{"as_of": eff.AsOf, "history_since": since})
	})
	mux.HandleFunc("/api/v1/views/efficiency", func(w http.ResponseWriter, r *http.Request) {
		if efficiencyRequests.Add(1) == 1 {
			close(started)
		}
		from, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("from"))
		to, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("to"))
		requestedDays.Store(int64(to.Sub(from).Hours() / 24))
		writeTestJSON(w, http.StatusOK, eff)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }

	browser.Navigate(t, srv.URL+"/#/insights/efficiency")
	browser.WaitSelector(t, `[data-view="efficiency"] [data-metric]`)
	// Only the 7d window stays enabled; the page settled on it without a second request for it.
	browser.Wait(t, `document.querySelector('[data-days="7"]').getAttribute('aria-pressed') === 'true'`)
	if got := js(`return document.querySelector('[data-days="28"]').disabled`); got != "true" {
		t.Errorf("28d window disabled = %s, want true (history is only 5 days)", got)
	}

	// Give any wrongly-scheduled second request time to land before asserting the count
	// (nothing should happen after the page settled on 7d).
	time.Sleep(300 * time.Millisecond)
	if got := efficiencyRequests.Load(); got != 1 {
		t.Errorf("efficiency requests = %d, want exactly 1", got)
	}
	if got := requestedDays.Load(); got != 7 {
		t.Errorf("requested window = %d days, want 7", got)
	}
	browser.AssertClean(t)
}
