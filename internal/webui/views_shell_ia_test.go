package webui_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestShellFourDestinationsRedirectsAndBadge pins the shell: four destinations, legacy hashes that land
// on their new route without a reload, the Needs-you badge on every page, and the phone tab bar.
func TestShellFourDestinationsRedirectsAndBadge(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	var waiting atomic.Int32
	waiting.Store(2)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "as_of": "2026-12-11T09:00:00Z"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	owner := func() []map[string]any {
		// Only items an L0 autonomy-policy hold raised (and so only the owner can settle) count toward the badge;
		// a plain delivery awaiting confirmation would be L3's job, not the owner's.
		owner := make([]map[string]any, waiting.Load())
		for i := range owner {
			owner[i] = map[string]any{"group": "needs_you", "why": "ask", "next": "answer", "ref": fmt.Sprintf("ask-%d", i),
				"title": fmt.Sprintf("item %d", i), "question": "Proceed?", "ask": map[string]any{"kind": "irreversible_risk", "options": []string{}}}
		}
		return owner
	}
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"owner": owner(), "l3": []any{}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"as_of": "2026-12-11T09:00:00Z", "lanes": []any{}, "status": owner()})
	})
	// The real item panel steps back in the history when it closes, which would race with the next address below.
	mux.HandleFunc("/lib/item-detail.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		fmt.Fprint(w, workDetailStub)
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.Handle("/", webui.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)

	// The nav has exactly four links and "#/" lands on Work. The Activity tab carries the same attention count
	// as the needs-you badge (2 owner items waiting, amber) once the board lands.
	browser.Navigate(t, srv.URL+"/#/")
	browser.Wait(t, `location.hash === "#/work"`)
	browser.Wait(t, `document.querySelector('.nav-tab[data-view="activity"]').textContent.trim() === "Activity 2"`)
	if got := browser.EvalString(t, `Array.from(document.querySelectorAll(".nav-tab")).map((a) => a.textContent.trim() + "=" + a.getAttribute("href")).join(" ")`); got != "Work=#/work Activity 2=#/activity Fleet=#/fleet Insights=#/insights" {
		t.Errorf("nav = %q", got)
	}
	if got := browser.EvalString(t, `getComputedStyle(document.querySelector('.nav-tab[data-view="activity"] .nav-tab-count')).color`); got != browser.EvalString(t, `(() => { const p = document.createElement("span"); p.style.color = "var(--hold-text)"; document.body.appendChild(p); const c = getComputedStyle(p).color; p.remove(); return c; })()`) {
		t.Errorf("Activity tab count is not amber (--hold-text) while something needs the owner")
	}

	// Every legacy hash ends on its new route without a reload.
	browser.Eval(t, `window.__same = true`)
	for _, c := range [][2]string{
		{"#/now", "#/work"}, {"#/goals", "#/work"}, {"#/board", "#/work"},
		{"#/board/O1.KR1.W8", "#/work/O1.KR1.W8"}, {"#/dossier/dos-1", "#/work/dos-1"}, {"#/dossier", "#/work"},
		{"#/team", "#/activity"}, {"#/efficiency", "#/insights/efficiency"}, {"#/evolution", "#/insights/evolution"},
		{"#/insights", "#/insights/efficiency"}, {"#/nowhere", "#/work"},
	} {
		browser.Eval(t, fmt.Sprintf(`location.hash = %q`, c[0]))
		browser.Wait(t, fmt.Sprintf(`location.hash === %q`, c[1]))
	}
	if browser.EvalString(t, `String(window.__same === true)`) != "true" {
		t.Error("a legacy hash reloaded the page")
	}

	// The badge reads 2 on all four pages, and the title carries it.
	for _, route := range []string{"work", "activity", "fleet", "insights"} {
		browser.Eval(t, fmt.Sprintf(`location.hash = "#/%s"`, route))
		browser.Wait(t, `document.getElementById("needs-badge")?.textContent === "2" && document.title.startsWith("(2) ")`)
	}

	// Phone: nothing scrolls sideways, the four destinations live in the header (not a fixed bottom bar),
	// targets are 44px, and the whole pinned header is at most 96px tall.
	browser.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 800, "deviceScaleFactor": 2, "mobile": true}, nil)
	browser.Wait(t, `window.innerWidth <= 400`)
	if got := browser.EvalString(t, `(() => {
		const header = document.querySelector(".topbar");
		const navInsideHeader = header.contains(document.querySelector(".nav-tabs"));
		const small = Array.from(document.querySelectorAll(".nav-tab, .needs-badge, .account-menu > summary")).filter((n) => { const r = n.getBoundingClientRect(); return r.width < 44 || r.height < 44; }).length;
		return [document.documentElement.scrollWidth <= 390, navInsideHeader, getComputedStyle(document.querySelector(".nav-tabs")).position !== "fixed", small, header.getBoundingClientRect().bottom <= 96].join(" ");
	})()`); got != "true true true 0 true" {
		t.Errorf("phone shell = %q, want %q", got, "true true true 0 true")
	}

	// Chrome that is gone for good stays gone.
	text := browser.EvalString(t, `document.documentElement.innerText + document.title`)
	for _, banned := range []string{"contract v", "(K4)", "(K7)"} {
		if strings.Contains(text, banned) {
			t.Errorf("document still contains %q", banned)
		}
	}
	if got := browser.EvalString(t, `["--t-o", "--t-kr", "--t-w", "--gutter"].map((n) => getComputedStyle(document.documentElement).getPropertyValue(n).trim()).join(" ")`); got != "18px 13.5px 13px 36px" {
		t.Errorf("phone tokens = %q, want %q", got, "18px 13.5px 13px 36px")
	}

	// With nothing waiting there is no badge element, no title prefix, and the Activity tab carries no count
	// (L3 is empty too in this fixture).
	waiting.Store(0)
	browser.Eval(t, `document.getElementById("btn-refresh").click()`)
	browser.Wait(t, `!document.getElementById("needs-badge") && !document.title.startsWith("(") && document.querySelector('.nav-tab[data-view="activity"]').textContent.trim() === "Activity"`)
}
