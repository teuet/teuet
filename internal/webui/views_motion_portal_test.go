package webui_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/webui"
)

// portalServer serves the real shell over all four destinations. hold parks every view request until released; push sends one live event;
// hits counts requests per view path.
type portalServer struct {
	*httptest.Server
	hold   atomic.Pointer[chan struct{}]
	events chan struct{}
	hits   map[string]*atomic.Int32
	health atomic.Int32
}

func newPortalServer(t *testing.T) *portalServer {
	t.Helper()
	p := &portalServer{events: make(chan struct{}, 8), hits: map[string]*atomic.Int32{}}
	for _, v := range []string{"board", "team", "now", "efficiency", "evolution"} {
		p.hits[v] = new(atomic.Int32)
	}
	feed := feedView(feedLine("d1", "approve", time.Hour, "O1.KR1.W1", "O1.KR1.W2"), feedLine("d2", "landed", 2*time.Hour, "O1.KR1.W3"))
	now := fleetFixture(true)
	board := portalFixture()
	mock := newGovMockState().handler(t)

	api := http.NewServeMux()
	api.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		p.health.Add(1)
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	api.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	api.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	api.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, board) })
	api.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, feed) })
	api.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, http.StatusOK, now) })
	api.HandleFunc("/api/v1/audit", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	api.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		for n := 1; ; n++ {
			select {
			case <-p.events:
				fmt.Fprintf(w, "id: %d\nevent: dossier.steered\ndata: {\"cursor\":%d,\"event\":{\"event_id\":\"ev-%d\"}}\n\n", n, n, n)
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	api.Handle("/api/", mock) // efficiency and evolution come from the shared governance mock

	mux := http.NewServeMux()
	mux.Handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, ok := strings.CutPrefix(r.URL.Path, "/api/v1/views/"); ok {
			if c := p.hits[name]; c != nil {
				c.Add(1)
			}
			if hold := p.hold.Load(); hold != nil {
				select {
				case <-*hold:
				case <-r.Context().Done():
					return
				}
			}
		}
		api.ServeHTTP(w, r)
	}))
	mux.Handle("/", webui.Handler())
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

func (p *portalServer) holdViews() func() {
	c := make(chan struct{})
	p.hold.Store(&c)
	return func() { p.hold.Store(nil); close(c) }
}

var (
	rafUse         = regexp.MustCompile(`requestAnimationFrame\(|\.animate\(`)
	hardTransition = regexp.MustCompile(`transition:[^;}]*\b\d+(?:\.\d+)?m?s\b`)
	motionOwners   = map[string]bool{"lib/motion.js": true, "lib/gesture.js": true, "lib/live.js": true, "app.js": true}
)

// TestPortalNeverShowsLoadingTextAndHonoursReducedMotion: no loading sentence exists anywhere, a navigation with held requests shows a
// selected tab within 100ms, motion primitives live in their owners with durations from tokens, and with reduced motion at 1440px and
// 390px no transform animation is running on any destination after a live update.
func TestPortalNeverShowsLoadingTextAndHonoursReducedMotion(t *testing.T) {
	t.Parallel()
	for name, src := range staticFiles(t) {
		for _, banned := range []string{"Loading view", "Loading white-box"} {
			if strings.Contains(src, banned) {
				t.Errorf("%s contains %q", name, banned)
			}
		}
		if strings.HasPrefix(name, "css/") || !(strings.HasSuffix(name, ".js") || strings.HasSuffix(name, ".css") || strings.HasSuffix(name, ".html")) {
			continue
		}
		if !motionOwners[name] && rafUse.MatchString(src) {
			t.Errorf("%s calls requestAnimationFrame or .animate directly; use lib/motion.js", name)
		}
		if hardTransition.MatchString(src) {
			t.Errorf("%s has a transition with a hard-coded duration: %s", name, hardTransition.FindString(src))
		}
	}
	if !strings.Contains(staticSource(t, "index.html"), `href="/portal.css"`) {
		t.Error("index.html does not link the portal stylesheet")
	}

	p := newPortalServer(t)
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Navigate(t, p.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length > 0`)

	// Held requests: the tab marks immediately and the page shows a skeleton if the answer is slow.
	release := p.holdViews()
	browser.Eval(t, `(() => {
		window.__marked = null;
		const tab = document.querySelector('.nav-tab[data-view="fleet"]');
		new MutationObserver(() => { if (window.__marked === null && tab.matches(".active")) window.__marked = performance.now(); }).observe(tab, { attributes: true });
		window.__nav = performance.now();
		location.hash = "#/fleet";
	})()`)
	browser.Wait(t, `window.__marked !== null`)
	if os.Getenv("TEUET_PERF") == "1" {
		if lag := browser.EvalInt(t, `Math.round(window.__marked - window.__nav)`); lag > 100 {
			t.Errorf("tab marked %dms after navigation, want within 100ms", lag)
		}
	}
	browser.WaitSelector(t, "#view-root [data-skeleton]")
	if text := browser.EvalString(t, `document.getElementById("view-root").innerText`); strings.Contains(strings.ToLower(text), "loading") {
		t.Errorf("held page shows loading text: %q", text)
	}
	release()
	browser.Wait(t, `document.querySelector('#view-root [data-view="fleet"]') && !document.querySelector("#view-root [data-skeleton]")`)

	// Reduced motion, both viewports, every destination: a live update leaves no transform animation running.
	browser.Call(t, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
	pages := []struct{ route, ready, view string }{
		{"work", `document.querySelectorAll(".w-row").length > 0`, "board"},
		{"activity", `document.querySelector('[data-view="activity"] [data-key^="decision:"]')`, "team"},
		{"fleet", `document.querySelector('[data-view="fleet"] [data-key]')`, "now"},
		{"insights/efficiency", `document.querySelector('[data-view="insights"] [data-metric]')`, "efficiency"},
	}
	for _, width := range []int{1440, 390} {
		setViewport(t, browser, width, 900, width < 800)
		for _, pg := range pages {
			browser.Navigate(t, fmt.Sprintf("%s/#/%s", p.URL, pg.route))
			browser.Wait(t, pg.ready)
			browser.Eval(t, holdClock)
			browser.Eval(t, `(() => {
				window.__transformAnims = 0;
				window.__inFlight = 0;
				const origFetch = window.fetch;
				window.fetch = (url, opts) => {
					if (String(url).startsWith("/api/v1/events/stream")) return origFetch(url, opts);
					window.__inFlight++;
					const p = origFetch(url, opts);
					p.finally(() => { window.__inFlight--; });
					return p;
				};
				const orig = Element.prototype.animate;
				Element.prototype.animate = function(frames, opts) {
					const list = Array.isArray(frames) ? frames : [frames];
					if (list.some((k) => k && k.transform && k.transform !== "none")) window.__transformAnims++;
					return orig.apply(this, arguments);
				};
			})()`)
			before := p.hits[pg.view].Load()
			healthBefore := p.health.Load()
			p.events <- struct{}{}
			browser.Wait(t, `window.__clock.timers.size > 0`)
			browser.Eval(t, `window.__clock.advance(2000)`)
			waitUntil(t, fmt.Sprintf("%dpx %s health refresh", width, pg.route), func() bool { return p.health.Load() > healthBefore })
			if pg.view == "efficiency" {
				// Efficiency refreshes at most once a minute. Wait for all in-flight fetches started by the
				// live refresh (including any chained goals -> efficiency fetch) to settle before checking.
				browser.Wait(t, `window.__inFlight === 0`)
				browser.Eval(t, `new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))`)
				browser.Wait(t, `window.__inFlight === 0`)
				if got := p.hits[pg.view].Load(); got != before {
					t.Fatalf("%dpx %s: live event refetched efficiency inside the minute (%d -> %d)", width, pg.route, before, got)
				}
			} else {
				waitUntil(t, fmt.Sprintf("%dpx %s live refetch of %s", width, pg.route, pg.view), func() bool { return p.hits[pg.view].Load() > before })
			}
			browser.Wait(t, `!document.querySelector('#view-root [data-updating]')`)
			browser.Eval(t, `new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))`)
			if n := browser.EvalInt(t, `window.__transformAnims + document.getAnimations().filter((a) => a.playState === "running" && a.effect?.getKeyframes?.().some((k) => k.transform && k.transform !== "none")).length`); n != 0 {
				t.Errorf("%dpx %s: %d transform animations under reduced motion after a live update", width, pg.route, n)
			}
		}
	}
}
