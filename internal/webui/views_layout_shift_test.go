package webui_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/webui"
)

const layoutShiftRecorder = `
window.__cls = 0;
window.__shifts = [];
window.__mapHeights = [];
try {
  new PerformanceObserver((list) => {
    for (const e of list.getEntries()) {
      if (e.hadRecentInput) continue;
      window.__cls += e.value;
      const srcs = (e.sources || []).map((s) => {
        const n = s.node;
        const label = n ? (n.className || n.id || n.tagName) : "null";
        return label + " (" + Math.round(s.previousRect?.top || 0) + "->" + Math.round(s.currentRect?.top || 0) + ")";
      });
      window.__shifts.push({ v: Number(e.value.toFixed(4)), t: Math.round(e.startTime), srcs });
    }
  }).observe({ type: "layout-shift", buffered: true });
} catch {}
`

func TestPagesTakeShapeWithoutLayoutShift(t *testing.T) {
	t.Parallel()
	board := realSizeLiveBoard()
	feed := feedView(
		feedLine("d1", "approve", time.Hour, "O1.KR1.W1", "O1.KR1.W2"),
		feedLine("d2", "landed", 2*time.Hour, "O1.KR1.W3"),
		feedLine("d3", "reject", 3*time.Hour, "O2.KR1.W1"),
	)
	mock := newGovMockState()
	// Give the ledger 7 days of history so Efficiency's window note appears when data arrives.
	asOf := mock.efficiency.AsOf
	if asOf.IsZero() {
		asOf = time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	}
	shortHistory := asOf.Add(-7 * 24 * time.Hour).UTC()
	eff := liveShapedEfficiency(mock.efficiency)
	eff.AsOf = asOf.UTC()
	eff.HistorySince = &shortHistory
	goals := domain.GoalsView{
		AsOf:         eff.AsOf,
		HistorySince: &shortHistory,
		Objectives:   []domain.ObjectiveProgress{{Objective: domain.Objective{ID: "obj-1", Title: "Finish work"}}},
		DAG:          []domain.DAGNode{{DossierID: eff.DossierCosts[0].DossierID, ObjectiveID: "obj-1"}},
	}

	var hold atomic.Pointer[chan struct{}]
	holdViews := func() func() {
		ch := make(chan struct{})
		hold.Store(&ch)
		return func() { hold.Store(nil); close(ch) }
	}

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": eff.AsOf, "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/auth/demo/config", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"demo": false})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/api/v1/views/", func(w http.ResponseWriter, r *http.Request) {
		if ch := hold.Load(); ch != nil {
			select {
			case <-*ch:
			case <-r.Context().Done():
				return
			}
		}
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/views/") {
		case "board":
			writeTestJSON(w, http.StatusOK, board)
		case "team":
			writeTestJSON(w, http.StatusOK, feed)
		case "efficiency":
			writeTestJSON(w, http.StatusOK, eff)
		case "goals":
			writeTestJSON(w, http.StatusOK, goals)
		case "attention":
			writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cases := []struct {
		name      string
		hash      string
		waitSkel  string // wait for the view's own skeleton (not app.js's page skeleton)
		before    string // must hold while the first answer is still delayed
		ready     string // data has settled
		checkWork bool
	}{
		{
			name:     "work",
			hash:     "#/work",
			waitSkel: `document.querySelector('[data-skeleton="map"]') !== null`,
			before: `(() => {
				const rail = document.querySelector(".work-rail");
				const map = document.querySelector(".goal-map");
				const legend = document.querySelector(".map-legend");
				const viewBar = document.querySelector(".work-view-bar");
				const shortcuts = document.querySelector(".rail-shortcuts");
				const narrow = window.innerWidth <= 900;
				return Boolean(rail && map && map.getBoundingClientRect().height >= 500 &&
					(!narrow || rail.getBoundingClientRect().height >= 68) &&
					!legend?.checkVisibility?.() && !viewBar?.checkVisibility?.() && !shortcuts?.checkVisibility?.());
			})()`,
			ready:     `document.querySelectorAll(".map-block").length === 100 && !document.querySelector("[data-skeleton]") && document.documentElement.hasAttribute("data-portal-ready")`,
			checkWork: true,
		},
		{
			name:     "efficiency",
			hash:     "#/insights/efficiency",
			waitSkel: `document.querySelector('.insights-skeleton[data-skeleton]') !== null`,
			before:   `document.querySelector(".page-title")?.textContent.trim() !== "" && document.querySelector(".insights-switch") !== null && document.querySelector(".insights-window-switch") !== null`,
			ready:    `document.querySelector('[data-view="efficiency"] [data-metric]') !== null && document.querySelector('[data-key="window-note"]')?.textContent.trim() !== "" && !document.querySelector("[data-skeleton]") && document.documentElement.hasAttribute("data-portal-ready")`,
		},
		{
			name:     "feed",
			hash:     "#/activity",
			waitSkel: `document.querySelector('[data-skeleton="feed"]') !== null`,
			before:   `document.querySelector(".page-title")?.textContent.trim() !== "" && document.querySelector(".activity-switch") !== null && document.querySelector(".feed-filters") !== null`,
			ready:    `document.querySelector('.feed-entry') !== null && !document.querySelector("[data-skeleton]")`,
		},
	}

	for _, width := range []int{390, 1280} {
		height := 900
		mobile := width < 800
		if mobile {
			height = 844
		}
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s_%dpx", tc.name, width), func(t *testing.T) {
				page, cancel := workBrowser(t)
				defer cancel()
				setViewport(t, page, width, height, mobile)
				page.Call(t, "Page.enable", nil, nil)
				page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": layoutShiftRecorder}, nil)

				release := holdViews()
				released := false
				defer func() {
					if !released {
						release()
					}
				}()

				page.Navigate(t, srv.URL+"/"+tc.hash)
				// Wait for the view's own delayed-answer skeleton to appear so we verify chrome before data arrives.
				page.Wait(t, tc.waitSkel)
				// Give two frames for layout/paint of the loading state to settle.
				page.Eval(t, `new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)

				if got := page.EvalString(t, `String(Boolean(`+tc.before+`))`); got != "true" {
					t.Errorf("%s at %dpx: expected chrome before answer (%s), got view-root=%q",
						tc.name, width, tc.before, page.EvalString(t, `document.getElementById("view-root").innerHTML.slice(0, 300)`))
				}

				if tc.name == "efficiency" {
					// Efficiency opened without ?days= must mark no window while loading and keep the switch size.
					got := page.EvalString(t, `(() => {
						const sw = document.querySelector(".insights-window-switch");
						const r = sw?.getBoundingClientRect();
						window.__effSwSize = r ? { w: r.width, h: r.height } : null;
						const checked = sw ? sw.querySelectorAll('[aria-checked="true"]').length : -1;
						const mark = sw?.querySelector(".switch-mark");
						return JSON.stringify({ checked, markVis: Boolean(mark?.checkVisibility?.()), hasSize: Boolean(r && r.width > 0 && r.height > 0) });
					})()`)
					if got != `{"checked":0,"markVis":false,"hasSize":true}` {
						t.Errorf("efficiency at %dpx before answer: window switch state = %s, want unmarked with fixed size", width, got)
					}
				}
				if tc.checkWork {
					page.Eval(t, `(() => {
						const map = document.querySelector(".goal-map");
						if (!map) return;
						window.__mapObs = new ResizeObserver(() => {
							if (map.querySelectorAll(".map-well").length > 0) {
								window.__mapHeights.push(Math.round(map.getBoundingClientRect().height));
							}
						});
						window.__mapObs.observe(map);
					})()`)
				}

				release()
				released = true
				page.Wait(t, tc.ready)
				// Wait for fonts and a couple of frames so any late font/reflow shift is captured.
				page.Eval(t, `(document.fonts?.ready || Promise.resolve()).then(() => new Promise((r) => setTimeout(() => requestAnimationFrame(() => requestAnimationFrame(() => r(true))), 350)))`)

				cls := page.EvalString(t, `window.__cls.toFixed(4)`)
				shifts := page.EvalString(t, `JSON.stringify(window.__shifts)`)
				t.Logf("%s %dpx: CLS=%s shifts=%s", tc.name, width, cls, shifts)
				if page.EvalString(t, `String(window.__cls < 0.05)`) != "true" {
					t.Errorf("%s at %dpx: CLS = %s (>= 0.05), shifts = %s", tc.name, width, cls, shifts)
				}
				if tc.checkWork && mobile {
					heights := page.EvalString(t, `JSON.stringify(window.__mapHeights)`)
					t.Logf("work 390px map heights after wells rendered: %s", heights)
					if page.EvalString(t, `String(window.__mapHeights.length === 0 || Math.max(...window.__mapHeights) - Math.min(...window.__mapHeights) <= 2)`) != "true" {
						t.Errorf("work 390px goal-map height changed after first paint: %s", heights)
					}
				}
				if tc.name == "efficiency" {
					got := page.EvalString(t, `(() => {
						const sw = document.querySelector(".insights-window-switch");
						const r = sw?.getBoundingClientRect();
						const prev = window.__effSwSize;
						const sameSize = Boolean(r && prev && Math.abs(r.width - prev.w) <= 0.5 && Math.abs(r.height - prev.h) <= 0.5);
						const checked = [...(sw?.querySelectorAll('[aria-checked="true"]') || [])].map((n) => n.dataset.days);
						return JSON.stringify({ sameSize, checked });
					})()`)
					if got != `{"sameSize":true,"checked":["7"]}` {
						t.Errorf("efficiency at %dpx after answer: window switch = %s, want sameSize=true and checked=[\"7\"]", width, got)
					}
				}
				if mobile {
					if ov := page.EvalString(t, `String(document.documentElement.scrollWidth <= window.innerWidth)`); ov != "true" {
						t.Errorf("%s at %dpx: horizontal overflow (scrollWidth=%s, innerWidth=%s)",
							tc.name, width, page.EvalString(t, `String(document.documentElement.scrollWidth)`), page.EvalString(t, `String(window.innerWidth)`))
					}
				} else {
					// Desktop: html keeps classic scrollbar room from the start without body hijacking overflow.
					got := page.EvalString(t, `(() => {
						const hs = getComputedStyle(document.documentElement);
						const bs = getComputedStyle(document.body);
						return JSON.stringify({ gutter: hs.scrollbarGutter, htmlY: hs.overflowY, bodyX: bs.overflowX });
					})()`)
					if got != `{"gutter":"stable","htmlY":"auto","bodyX":"clip"}` {
						t.Errorf("%s at %dpx: root overflow/gutter = %s", tc.name, width, got)
					}
				}
				page.AssertClean(t)
			})
		}
	}
}
