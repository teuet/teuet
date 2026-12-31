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

func richItemBoardAndView() (domain.BoardView, map[string]any) {
	view := portalFixture()
	cell := &view.Lanes[0].KeyResults[0].Rows[0]
	cell.Title = "Item W1 with delivery summary and long goal"
	cell.State = "delivered"
	model := "gpt-5.4-codex"
	cell.Pipeline = []domain.PipelineStep{
		{Stage: "work", Status: "passed", WorkingSeconds: ptrFloat64(145), WaitingSeconds: ptrFloat64(72), Worker: &domain.BoardWorker{Role: "worker", Model: &model, Effort: "medium", NodeID: "node-abcd1234"}},
		{Stage: "verify", Status: "passed", WorkingSeconds: ptrFloat64(38), WaitingSeconds: ptrFloat64(12)},
		{Stage: "review", Status: "passed", WorkingSeconds: ptrFloat64(54), WaitingSeconds: ptrFloat64(18), ReviewDecision: "approve"},
		{Stage: "audit", Status: "passed", WorkingSeconds: ptrFloat64(19), WaitingSeconds: ptrFloat64(4)},
		{Stage: "merge", Status: "passed", WorkingSeconds: ptrFloat64(8), WaitingSeconds: ptrFloat64(3)},
		{Stage: "confirm", Status: "waiting_human"},
	}
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	sha := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	dossier := map[string]any{
		"contract_version": domain.ReadContractVersion,
		"as_of":            now.Format(time.RFC3339),
		"deliveries":       2,
		"goal_revisions":   1,
		"present": map[string]any{
			"delivery_current": true,
			"run_ids":          []string{"r2"},
			"verdict_ids":      []string{"v1"},
			"finding_ids":      []string{},
			"effect_op_ids":    []string{"op1"},
		},
		"dossier": map[string]any{
			"id": cell.DossierID, "handle": cell.Handle, "title": cell.Title, "state": "delivered",
			"intent": map[string]any{
				"goal": "First paragraph explaining a multi-part goal that spans several lines in the item panel so clamping and expansion are exercised.\n\nSecond paragraph with additional requirements and acceptance criteria for the delivery.",
				"acceptance": []any{
					map[string]any{"id": "c1", "kind": "probe", "spec": "go test ./internal/webui -run TestItemPanel"},
					map[string]any{"id": "c2", "kind": "probe", "spec": "go vet ./..."},
				},
			},
			"delivery": map[string]any{"artifact_sha256": sha, "intent_rev": 2},
		},
		"change": map[string]any{
			"closeout": map[string]any{
				"changed":  "Kept the item panel steady while loading and widened stage lines on narrow viewports so summaries no longer wrap into a tiny column.",
				"decision": "Hide the pipeline under the detail skeleton until the dossier arrives rather than guessing heights from the board cell.",
			},
			"areas": []any{
				map[string]any{"component": "internal/webui/static/lib/item-detail.js", "added": 28, "deleted": 14},
				map[string]any{"component": "internal/webui/static/css/detail.css", "added": 12, "deleted": 2},
			},
			"docs_changed": []string{"CHANGELOG.md"},
			"patch_ref":    sha,
		},
		"runs": []any{
			map[string]any{"id": "r1", "role": "worker", "model": "gpt-5.4-codex", "effort": "medium", "node_id": "node-abcd1234", "outcome": "failed", "ended_at": now.Add(-20 * time.Minute).Format(time.RFC3339)},
			map[string]any{"id": "r2", "role": "worker", "model": "gpt-5.4-codex", "effort": "medium", "node_id": "node-abcd1234", "outcome": "succeeded", "ended_at": now.Add(-5 * time.Minute).Format(time.RFC3339)},
		},
		"probe_results": []any{
			map[string]any{"id": "p1", "check_id": "c1", "result": "pass", "evidence_sha256": sha},
			map[string]any{"id": "p2", "check_id": "c2", "result": "pass"},
		},
		"current_probes": []any{
			map[string]any{"id": "p1", "check_id": "c1", "result": "pass", "evidence_sha256": sha},
			map[string]any{"id": "p2", "check_id": "c2", "result": "pass"},
		},
		"verdicts": []any{
			map[string]any{"id": "v1", "decision": "approve", "provenance": "agent", "reason": "Looks solid and matches the goal.", "created_at": now.Add(-4 * time.Minute).Format(time.RFC3339)},
		},
		"side_effects": []any{
			map[string]any{"op_id": "op1", "action": "merge", "target": "refs/heads/main", "state": "committed", "result_ref": "1234567890abcdef", "updated_at": now.Add(-2 * time.Minute).Format(time.RFC3339)},
		},
		"attempts": []any{
			map[string]any{"run_ids": []string{"r1"}, "intent_rev": 1, "failure_class": "verify_failed", "approach": "First attempt before fixing layout shift."},
			map[string]any{"run_ids": []string{"r2"}, "intent_rev": 2, "verification": map[string]any{"result": "pass"}, "approach": "Second attempt with clean layout."},
		},
		"artifacts": []any{
			map[string]any{"sha256": sha, "type": "patch", "size": 4096, "secret_scan": "clean"},
			map[string]any{"sha256": "1111111111111111111111111111111111111111111111111111111111111111", "type": "test_receipt", "size": 1024, "secret_scan": "clean"},
		},
		"stage_artifacts": []any{},
		"findings":        []any{},
		"asks":            []any{},
		"conflicts":       []any{},
		"decisions":       []any{},
		"intent_history":  []any{},
		"cost":            map[string]any{"value": 1.25},
		"evidence":        map[string]any{"event_ids": []string{}, "artifact_hashes": []string{}},
	}
	return view, dossier
}

func ptrFloat64(v float64) *float64 { return &v }

func TestItemPanelLoadsWithoutShiftAndUsesPhoneWidth(t *testing.T) {
	t.Parallel()

	const itemShiftRecorder = `
window.__itemCls = 0;
window.__itemShifts = [];
window.__itemRecording = false;
try {
  new PerformanceObserver((list) => {
    for (const e of list.getEntries()) {
      if (!window.__itemRecording) continue;
      const panelSources = (e.sources || []).filter((s) => s.node && s.node.closest && s.node.closest("[data-item-panel]"));
      if (panelSources.length === 0) continue;
      window.__itemCls += e.value;
      const srcs = panelSources.map((s) => {
        const n = s.node;
        const label = n ? (n.className || n.id || n.tagName) : "null";
        return label + " (" + Math.round(s.previousRect?.top || 0) + "->" + Math.round(s.currentRect?.top || 0) + ")";
      });
      window.__itemShifts.push({ v: Number(e.value.toFixed(4)), t: Math.round(e.startTime), input: e.hadRecentInput, srcs });
    }
  }).observe({ type: "layout-shift", buffered: true });
} catch {}
`

	cases := []struct {
		name   string
		mode   string // "click", "direct", "full"
		width  int
		height int
		mobile bool
	}{
		{"click_390px", "click", 390, 844, true},
		{"click_1280px", "click", 1280, 900, false},
		{"direct_390px", "direct", 390, 844, true},
		{"direct_1280px", "direct", 1280, 900, false},
		{"full_1280px", "full", 1280, 900, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			board, dossier := richItemBoardAndView()
			holdDossier := make(chan struct{})
			var released atomic.Bool
			releaseDossier := func() {
				if released.CompareAndSwap(false, true) {
					close(holdDossier)
				}
			}
			defer releaseDossier()

			var dossierRequested atomic.Bool
			h := newWorkShellWith(t, board, false, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/api/v1/views/dossiers/") {
						dossierRequested.Store(true)
						select {
						case <-holdDossier:
						case <-r.Context().Done():
							return
						}
						writeTestJSON(w, http.StatusOK, dossier)
						return
					}
					next.ServeHTTP(w, r)
				})
			})

			page, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, page, tc.width, tc.height, tc.mobile)
			page.Call(t, "Page.enable", nil, nil)
			page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": itemShiftRecorder}, nil)

			switch tc.mode {
			case "click":
				page.Navigate(t, h.srv.URL+"/#/work")
				page.WaitSelector(t, ".w-row a.w-title")
				page.Eval(t, `window.__itemRecording = true; document.querySelector(".w-row a.w-title").click(); true`)
			case "direct":
				page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.__itemRecording = true;`}, nil)
				page.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1")
			case "full":
				page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.__itemRecording = true;`}, nil)
				page.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1?full=1")
			}

			// Wait until item-detail.js has taken over (no longer pending) and the dossier request is in flight.
			page.Wait(t, `Boolean(document.querySelector("[data-item-panel]:not([data-pending-panel]) [data-item-title]")?.textContent.trim())`)
			// Ensure the dossier request has started and let initial frames + 80ms skeleton timer settle.
			for deadline := time.Now().Add(3 * time.Second); !dossierRequested.Load() && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			page.Eval(t, `new Promise((r) => setTimeout(() => requestAnimationFrame(() => requestAnimationFrame(() => r(true))), 120))`)

			// Head and title must already be visible before the dossier arrives.
			titleBefore := page.EvalString(t, `document.querySelector("[data-item-panel] [data-item-title]")?.textContent.trim() || ""`)
			if titleBefore == "" {
				t.Fatalf("%s: expected item title before dossier arrives", tc.name)
			}

			releaseDossier()
			page.Wait(t, `document.querySelector("[data-item-panel] .ip-change") !== null && document.querySelector("[data-item-panel] .ip-goal-text") !== null && !document.querySelector("[data-item-panel] [data-skeleton]")`)
			page.Eval(t, `(document.fonts?.ready || Promise.resolve()).then(() => new Promise((r) => setTimeout(() => requestAnimationFrame(() => requestAnimationFrame(() => r(true))), 200)))`)

			cls := page.EvalString(t, `window.__itemCls.toFixed(4)`)
			shifts := page.EvalString(t, `JSON.stringify(window.__itemShifts)`)
			t.Logf("%s: CLS=%s shifts=%s", tc.name, cls, shifts)
			if page.EvalString(t, `String(window.__itemCls < 0.05)`) != "true" {
				t.Errorf("%s: item panel CLS = %s (>= 0.05), shifts = %s", tc.name, cls, shifts)
			}

			// Verify stage meta line width at 390px and desktop layout at 1280px.
			if tc.mobile {
				stageGeom := page.EvalString(t, `(() => {
					const stageEl = document.querySelector('[data-item-panel] [data-stage="work"]');
					const head = stageEl.querySelector('.ip-stage-head');
					const word = head.querySelector(".ip-word").getBoundingClientRect();
					const dur = head.querySelector(".ip-dur").getBoundingClientRect();
					const meta = head.querySelector(".ip-meta").getBoundingClientRect();
					const stage = stageEl.getBoundingClientRect();
					const body = stageEl.querySelector('.ip-stage-body');
					const padL = parseFloat(getComputedStyle(body).paddingLeft) || 0;
					const contentWidth = stage.width - padL;
					return JSON.stringify({
						stageW: Math.round(stage.width),
						contentW: Math.round(contentWidth),
						metaW: Math.round(meta.width),
						metaH: Math.round(meta.height),
						metaLeft: Math.round(meta.left - stage.left),
						metaRightGap: Math.round(stage.right - meta.right),
						wordTop: Math.round(word.top),
						durTop: Math.round(dur.top),
						metaTop: Math.round(meta.top),
						overflow: head.scrollWidth > head.clientWidth + 1
					});
				})()`)
				t.Logf("%s stage geometry: %s", tc.name, stageGeom)
				ok := page.EvalString(t, `(() => {
					const stageEl = document.querySelector('[data-item-panel] [data-stage="work"]');
					const head = stageEl.querySelector('.ip-stage-head');
					const word = head.querySelector(".ip-word").getBoundingClientRect();
					const dur = head.querySelector(".ip-dur").getBoundingClientRect();
					const meta = head.querySelector(".ip-meta").getBoundingClientRect();
					const stage = stageEl.getBoundingClientRect();
					const body = stageEl.querySelector('.ip-stage-body');
					const contentW = stage.width - (parseFloat(getComputedStyle(body).paddingLeft) || 0);
					const sameRow = Math.abs(word.top - dur.top) <= 6;
					const fullW = meta.width >= contentW - 4 && Math.abs(stage.right - meta.right) <= 4;
					const belowName = meta.top >= word.bottom - 2;
					return String(sameRow && fullW && belowName && head.scrollWidth <= head.clientWidth + 1);
				})()`)
				if ok != "true" {
					t.Errorf("%s: 390px stage line does not span full stage width below name/times: %s", tc.name, stageGeom)
				}
			} else {
				desktopMode := page.EvalString(t, `(() => {
					const head = document.querySelector('[data-item-panel] [data-stage="work"] .ip-stage-head');
					const main = head.querySelector(".ip-head-main");
					return getComputedStyle(head).display + "|" + getComputedStyle(main).display + "|" + String(head.scrollWidth <= head.clientWidth + 1);
				})()`)
				if desktopMode != "flex|flex|true" {
					t.Errorf("%s: desktop stage head changed layout: %s, want flex|flex|true", tc.name, desktopMode)
				}
			}

			// Check both light and dark themes at this width (no overflow, readable panel and rail).
			for _, theme := range []string{"light", "dark"} {
				page.Eval(t, fmt.Sprintf(`document.documentElement.dataset.theme = %q; true`, theme))
				check := page.EvalString(t, `(() => {
					const panel = document.querySelector("[data-item-panel]");
					const body = panel.querySelector(".ip-body");
					const head = panel.querySelector('[data-stage="work"] .ip-stage-head');
					const railSegs = panel.querySelectorAll(".ip-rail-seg").length;
					const ps = getComputedStyle(panel);
					const hs = getComputedStyle(head);
					return JSON.stringify({
						bg: ps.backgroundColor,
						ink: hs.color,
						railSegs,
						overflowX: body.scrollWidth > body.clientWidth + 1,
						headOverflow: head.scrollWidth > head.clientWidth + 1,
					});
				})()`)
				t.Logf("%s theme=%s: %s", tc.name, theme, check)
				if page.EvalString(t, `(() => {
					const panel = document.querySelector("[data-item-panel]");
					const body = panel.querySelector(".ip-body");
					const head = panel.querySelector('[data-stage="work"] .ip-stage-head');
					return String(panel.querySelectorAll(".ip-rail-seg").length >= 5 && body.scrollWidth <= body.clientWidth + 1 && head.scrollWidth <= head.clientWidth + 1);
				})()`) != "true" {
					t.Errorf("%s theme=%s: layout check failed: %s", tc.name, theme, check)
				}
			}
			page.AssertClean(t)
		})
	}
}
