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

func TestWorkResumesPendingActionWhileAttentionIsBlocked(t *testing.T) {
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
				<-r.Context().Done()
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
	if attention.Load() != 1 || lookups.Load() != 1 || writes.Load() != 0 {
		t.Fatalf("got %d attention reads, %d lookups and %d writes, want 1, 1, 0", attention.Load(), lookups.Load(), writes.Load())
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
