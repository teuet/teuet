package webui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

const pendingLookup = "/api/v1/actions/portal:pending"

const seedPendingAction = `
	if (location.protocol === "http:" && !sessionStorage.getItem("seeded")) {
		sessionStorage.setItem("seeded", "yes");
		sessionStorage.setItem("teuet.actions", JSON.stringify({
			pending: {key: "pending", token: "portal:pending", label: "Pending action", state: "unknown"}
		}));
	}
`

func TestWorkResumesPendingActionWithoutAttention(t *testing.T) {
	t.Parallel()
	var attention, lookups, writes atomic.Int32
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				writes.Add(1)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			switch r.URL.Path {
			case "/api/v1/views/attention":
				attention.Add(1)
			case pendingLookup:
				lookups.Add(1)
				writeTestJSON(w, http.StatusOK, map[string]bool{"found": false})
			default:
				next.ServeHTTP(w, r)
			}
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	page.Call(t, "Page.enable", nil, nil)
	page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": seedPendingAction}, nil)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".w-row a.w-title")
	page.WaitSelector(t, `#action-tray:not([hidden]) [data-tray-key="pending"][data-phase="empty"]`)
	if attention.Load() != 0 || lookups.Load() != 1 || writes.Load() != 0 {
		t.Fatalf("got %d attention reads, %d lookups and %d writes, want 0, 1, 0", attention.Load(), lookups.Load(), writes.Load())
	}
	page.AssertClean(t)
}

func TestWorkStartupAcrossAssetVersions(t *testing.T) {
	t.Parallel()
	const old = "111111111111"
	current := webui.AssetsVersion()
	var deployed atomic.Bool
	var documents, streams, lookups, writes, staleDetails atomic.Int32
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				writes.Add(1)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			build := current
			if !deployed.Load() {
				build = old
			}
			switch r.URL.Path {
			case "/":
				documents.Add(1)
			case "/api/v1/health":
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "build": build})
				return
			case "/api/v1/events/stream":
				streams.Add(1)
			case pendingLookup:
				lookups.Add(1)
				writeTestJSON(w, http.StatusOK, map[string]bool{"found": true})
				return
			case "/lib/item-detail.js":
				if build == current && r.URL.Query().Get("v") == old {
					staleDetails.Add(1)
				}
			}
			if build == old && (r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".js") && r.URL.Query().Get("v") == old) {
				req := r.Clone(r.Context())
				req.URL.RawQuery = strings.ReplaceAll(req.URL.RawQuery, old, current)
				req.Header.Del("Accept-Encoding")
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, req)
				for _, name := range []string{"Content-Type", "Content-Security-Policy", "Cache-Control"} {
					w.Header().Set(name, rec.Header().Get(name))
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write([]byte(strings.ReplaceAll(rec.Body.String(), current, old)))
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	page.Call(t, "Page.enable", nil, nil)
	page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": seedPendingAction}, nil)
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".w-row a.w-title")
	page.Wait(t, `sessionStorage.getItem("teuet.actions") === "{}"`)
	if len(page.NetworkRequests(t, "/lib/item-detail.js")) != 0 {
		t.Fatal("detail module loaded before the first click")
	}

	deployed.Store(true)
	// Importing the new bundle as a dependency must leave the old page's application running alone.
	page.Eval(t, `import("/startup.js?v=`+current+`").then(() => true)`)
	page.Eval(t, `document.querySelector(".w-row a.w-title").click()`)
	page.Wait(t, `document.querySelector("#app-entry").src.endsWith("v=`+current+`") &&
		document.querySelector("[data-item-panel]") && !document.querySelector("[data-item-panel] [data-skeleton]")`)
	// A stale entry reporting the same transition after navigation must keep this document.
	page.Eval(t, `import(document.querySelector("#app-entry").src).then(({ loadModule }) => {
		loadModule("app.js").checkBuild({ build: "`+current+`" }, "`+old+`");
		return new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))));
	})`)
	if documents.Load() != 2 || streams.Load() != 2 || lookups.Load() != 1 || writes.Load() != 0 || staleDetails.Load() != 1 {
		t.Fatalf("got %d documents, %d streams, %d lookups, %d writes, %d stale detail requests; want 2, 2, 1, 0, 1",
			documents.Load(), streams.Load(), lookups.Load(), writes.Load(), staleDetails.Load())
	}
}

func TestWorkItemOpensAfterServerReturns(t *testing.T) {
	t.Parallel()
	var detailReqs, retryReqs atomic.Int32
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/lib/item-detail.js" {
				detailReqs.Add(1)
				if r.URL.Query().Get("try") == "1" {
					retryReqs.Add(1)
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".w-row a.w-title")
	if n := detailReqs.Load(); n != 0 {
		t.Fatalf("detail module loaded before click: %d requests", n)
	}

	// Server goes away: clicking an item reports the failure with Retry and opens no panel.
	page.Call(t, "Network.setBlockedURLs", map[string]any{"urls": []string{h.srv.URL + "/*"}}, nil)
	page.Eval(t, `document.querySelector(".w-row a.w-title").click()`)
	page.WaitSelector(t, `.work-failed[role="alert"] button`)
	if page.EvalString(t, `document.querySelector("[data-item-panel]") ? "open" : ""`) != "" {
		t.Fatal("item panel opened while server was away")
	}

	// Server returns: clicking an item asks the server again (with a fresh retry URL) and opens the panel.
	page.Call(t, "Network.setBlockedURLs", map[string]any{"urls": []string{}}, nil)
	page.Eval(t, `document.querySelector(".w-row a.w-title").click()`)
	page.Wait(t, `Boolean(document.querySelector("[data-item-panel]")) &&
		!document.querySelector("[data-item-panel] [data-skeleton]") &&
		!document.querySelector(".work-failed")`)
	if detailReqs.Load() != 1 || retryReqs.Load() != 1 {
		t.Fatalf("got %d served detail requests (%d with try=1), want 1 and 1", detailReqs.Load(), retryReqs.Load())
	}
}

func TestDeferredViewOpensAfterServerReturns(t *testing.T) {
	t.Parallel()
	var activityReqs, retryReqs atomic.Int32
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/views/activity.js" {
				activityReqs.Add(1)
				if r.URL.Query().Get("try") == "1" {
					retryReqs.Add(1)
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/work")
	page.WaitSelector(t, ".w-row a.w-title")

	// Server goes away: switching to Activity shows the error state with Retry.
	page.Call(t, "Network.setBlockedURLs", map[string]any{"urls": []string{h.srv.URL + "/*"}}, nil)
	page.Eval(t, `document.querySelector('.nav-tab[data-view="activity"]').click()`)
	page.WaitSelector(t, `.error-state button`)

	// Server returns: clicking Retry asks the server again (with a fresh retry URL) and renders Activity.
	page.Call(t, "Network.setBlockedURLs", map[string]any{"urls": []string{}}, nil)
	page.Eval(t, `document.querySelector(".error-state button").click()`)
	page.Wait(t, `!document.querySelector(".error-state") && Boolean(document.querySelector('#view-root [data-view="activity"]'))`)
	if activityReqs.Load() != 1 || retryReqs.Load() != 1 {
		t.Fatalf("got %d served activity requests (%d with try=1), want 1 and 1", activityReqs.Load(), retryReqs.Load())
	}
}

func TestColdWorkItemMountsPendingPanelWhileDetailLoads(t *testing.T) {
	t.Parallel()
	for _, entry := range []string{"link", "click"} {
		t.Run(entry, func(t *testing.T) {
			checkColdItemReplacement(t, entry == "click")
		})
	}
}

func checkColdItemReplacement(t *testing.T, click bool) {
	t.Helper()
	hold := make(chan struct{})
	var released atomic.Bool
	release := func() {
		if released.CompareAndSwap(false, true) {
			close(hold)
		}
	}
	defer release()
	var detailStarted atomic.Bool
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/lib/item-detail.js" {
				detailStarted.Store(true)
				<-hold
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, page, 390, 844, true)
	page.Call(t, "Page.enable", nil, nil)
	page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
		window.entrances = [];
		const animate = Element.prototype.animate;
		Element.prototype.animate = function(frames, options) {
			if (this.matches(".item-panel") && frames[0].transform === "translateY(100%)") {
				window.entrances.push(this.hasAttribute("data-pending-panel") ? "pending" : "full");
			}
			return animate.call(this, frames, options);
		};
	`}, nil)
	if click {
		page.Navigate(t, h.srv.URL+"/#/work")
		page.WaitSelector(t, ".w-row a.w-title")
		page.Eval(t, `document.querySelector(".w-row a.w-title").click()`)
	} else {
		page.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1")
	}
	page.WaitSelector(t, `[data-item-panel][data-pending-panel] [data-item-title]`)
	page.Wait(t, `document.querySelector("[data-pending-panel] [data-item-title]")?.textContent === "Item W1"`)
	if got := page.EvalString(t, `document.querySelector("[data-item-panel][data-pending-panel] [data-item-handle]").textContent`); got != "O1.KR1.W1" {
		t.Fatalf("pending panel handle = %q, want O1.KR1.W1", got)
	}
	const titleTop = `Math.round(document.querySelector(".ip-title").getBoundingClientRect().top)`
	page.Eval(t, `Promise.all(document.querySelector(".item-panel").getAnimations().map(a => a.finished)).then(() => true)`)
	before := page.EvalInt(t, titleTop)
	if !detailStarted.Load() {
		t.Fatal("expected item-detail.js to load while the pending sheet is visible")
	}
	release()
	page.Wait(t, `document.querySelector("[data-item-panel] .ip-goal-text") && !document.querySelector(".item-panel").getAnimations().length`)
	if after := page.EvalInt(t, titleTop); before != after {
		t.Errorf("title moved from %d to %d px during replacement", before, after)
	}
	if got := page.EvalString(t, `window.entrances.join()`); got != "pending" {
		t.Errorf("sheet entrances = %q, want one on the pending sheet", got)
	}
	page.AssertClean(t)
}

func TestColdDirectWorkItemSteadyHeadAndEscape(t *testing.T) {
	t.Parallel()
	for _, vp := range []struct {
		name   string
		w, h   int
		mobile bool
		from   string
	}{
		{"390px", 390, 844, true, "translateY(100%)"},
		{"1280px", 1280, 900, false, "translateX(100%)"},
	} {
		t.Run(vp.name, func(t *testing.T) {
			t.Parallel()
			holdBoard := make(chan struct{})
			holdDetail := make(chan struct{})
			var boardReleased, detailReleased atomic.Bool
			releaseBoard := func() {
				if boardReleased.CompareAndSwap(false, true) {
					close(holdBoard)
				}
			}
			releaseDetail := func() {
				if detailReleased.CompareAndSwap(false, true) {
					close(holdDetail)
				}
			}
			defer releaseBoard()
			defer releaseDetail()

			view := portalFixture()
			view.Lanes[0].Objective.StartsOn = "2026-10-01"
			view.Lanes[0].KeyResults[0].Progress.KeyResult.StartsOn = "2026-10-01"
			h := newWorkShellWith(t, view, false, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/views/board":
						<-holdBoard
					case "/lib/item-detail.js":
						<-holdDetail
					}
					next.ServeHTTP(w, r)
				})
			})
			page, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, page, vp.w, vp.h, vp.mobile)
			page.Call(t, "Network.setCacheDisabled", map[string]any{"cacheDisabled": true}, nil)
			page.Call(t, "Page.enable", nil, nil)
			page.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
				window.entrances = [];
				window.surfaces = [];
				const animate = Element.prototype.animate;
				Element.prototype.animate = function(frames, options) {
					const a = animate.call(this, frames, options);
					if (this.matches(".item-panel") && frames[0].transform === "` + vp.from + `") {
						window.entrances.push(this.hasAttribute("data-pending-panel") ? "pending" : "full");
						window.surfaces.push(a);
					} else if (this.matches(".ip-scrim, .nav-tabs")) {
						window.surfaces.push(a);
					}
					return a;
				};
			`}, nil)

			page.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1")
			page.WaitSelector(t, `[data-item-panel][data-pending-panel]`)
			if got := page.EvalString(t, `(() => {
				const [panel, scrim, tabs] = window.surfaces;
				if (!panel) return "missing panel entrance";
				const phone = panel.effect.target.dataset.mode === "sheet";
				if (phone && (!scrim || !tabs)) return "missing scrim or tabs entrance";
				const duration = panel.effect.getTiming().duration;
				if (window.surfaces.some(a => a.effect.getTiming().duration !== duration ||
					a.effect.getTiming().easing !== panel.effect.getTiming().easing)) return "different timing";
				return "";
			})()`); got != "" {
				t.Error(got)
			}
			page.Eval(t, `Promise.all(document.querySelector(".item-panel").getAnimations().map(a => a.finished)).then(() => true)`)

			// Before the board arrives, the pending panel shows skeletons in place of head and title and no text that will move later.
			headSkel := page.EvalInt(t, `document.querySelectorAll("[data-item-panel] .ip-head .skeleton").length`)
			bodySkel := page.EvalInt(t, `document.querySelectorAll("[data-item-panel] .ip-body .skeleton").length`)
			if headSkel == 0 || bodySkel == 0 {
				t.Errorf("before board: head skeletons = %d, body skeletons = %d; want > 0 for both", headSkel, bodySkel)
			}
			firstTop := -1
			if earlyText := page.EvalString(t, `document.querySelector("[data-item-panel]").textContent.trim()`); earlyText != "" {
				firstTop = page.EvalInt(t, `Math.round(document.querySelector("[data-item-panel] [data-item-title]").getBoundingClientRect().top)`)
				t.Errorf("before board: pending panel showed text %q at title top=%dpx", earlyText, firstTop)
			}

			releaseBoard()
			page.Wait(t, `document.querySelector("[data-pending-panel] [data-item-title]")?.textContent === "Item W1"`)
			afterBoardTop := page.EvalInt(t, `Math.round(document.querySelector("[data-item-panel] [data-item-title]").getBoundingClientRect().top)`)
			if firstTop < 0 {
				firstTop = afterBoardTop
			} else if firstTop != afterBoardTop {
				t.Errorf("title moved from %d to %d px when board arrived", firstTop, afterBoardTop)
			}

			releaseDetail()
			page.Wait(t, `document.querySelector("[data-item-panel]:not([data-pending-panel]) .ip-goal-text") && !document.querySelector(".item-panel").getAnimations().length`)
			afterDetailTop := page.EvalInt(t, `Math.round(document.querySelector("[data-item-panel] [data-item-title]").getBoundingClientRect().top)`)
			if afterDetailTop != firstTop {
				t.Errorf("title moved from %d to %d px when item-detail.js arrived", firstTop, afterDetailTop)
			}
			if got := page.EvalString(t, `window.entrances.join()`); got != "pending" {
				t.Errorf("panel entrances = %q, want one on the pending panel", got)
			}
			page.AssertClean(t)
		})
	}

	t.Run("escape-while-loading", func(t *testing.T) {
		t.Parallel()
		holdBoard := make(chan struct{})
		holdDetail := make(chan struct{})
		var boardReleased, detailReleased atomic.Bool
		releaseBoard := func() {
			if boardReleased.CompareAndSwap(false, true) {
				close(holdBoard)
			}
		}
		releaseDetail := func() {
			if detailReleased.CompareAndSwap(false, true) {
				close(holdDetail)
			}
		}
		defer releaseBoard()
		defer releaseDetail()

		h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/views/board":
					<-holdBoard
				case "/lib/item-detail.js":
					<-holdDetail
				}
				next.ServeHTTP(w, r)
			})
		})
		page, cancel := workBrowser(t)
		defer cancel()
		setViewport(t, page, 1280, 900, false)
		page.Navigate(t, h.srv.URL+"/#/work/O1.KR1.W1")
		page.WaitSelector(t, `[data-item-panel][data-pending-panel]`)
		pressKey(t, page, "Escape", 27)
		page.Wait(t, `!document.querySelector("[data-item-panel]")`)
		if got := page.EvalString(t, `location.hash`); got != "#/work" {
			t.Fatalf("hash after Escape = %q, want #/work", got)
		}
		releaseBoard()
		releaseDetail()
		page.WaitSelector(t, ".w-row a.w-title")
		if page.EvalString(t, `document.querySelector("[data-item-panel]") ? "open" : ""`) != "" {
			t.Fatal("item panel reopened after Escape while loading")
		}
		page.AssertClean(t)
	})
}

func TestIdleWarmRearmsAfterNavigation(t *testing.T) {
	t.Parallel()
	var diffReqs, detailReqs atomic.Int32
	h := newWorkShellWith(t, portalFixture(), false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/views/now", "/api/v1/views/team":
				writeTestJSON(w, http.StatusOK, map[string]any{})
				return
			case "/lib/diff.js":
				diffReqs.Add(1)
			case "/lib/item-detail.js":
				detailReqs.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})
	page, cancel := workBrowser(t)
	defer cancel()
	page.Navigate(t, h.srv.URL+"/#/fleet")
	page.Wait(t, `performance.getEntriesByType("resource").some((r) => r.name.includes("/lib/diff.js"))`)
	if detailReqs.Load() != 0 {
		t.Fatalf("item-detail.js warmed on Fleet: %d requests", detailReqs.Load())
	}
	page.Eval(t, `document.querySelector('.nav-tab[data-view="work"]').click()`)
	page.WaitSelector(t, ".w-row a.w-title")
	page.Wait(t, `performance.getEntriesByType("resource").some((r) => r.name.includes("/lib/item-detail.js"))`)
	if diffReqs.Load() < 1 || detailReqs.Load() < 1 {
		t.Fatalf("expected warm-up on Fleet and Work, got diff=%d detail=%d", diffReqs.Load(), detailReqs.Load())
	}
	page.AssertClean(t)
}
