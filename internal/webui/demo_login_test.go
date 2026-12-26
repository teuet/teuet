package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// demoLoginFixture fakes a `teuet serve --demo` server for the real web SPA: unauthenticated
// until POST /api/v1/auth/demo is called, then every read behaves as a viewer session.
type demoLoginFixture struct {
	siteKey     string
	entered     atomic.Bool
	early       atomic.Int32
	health      atomic.Bool
	healthReady <-chan struct{}
	mu          sync.Mutex
	demoHit     int
}

func (f *demoLoginFixture) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if f.healthReady != nil {
			select {
			case <-f.healthReady:
			case <-r.Context().Done():
				return
			}
		}
		f.health.Store(true)
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "demo", "is_leader": true, "contract_version": 3, "as_of": fleetFixture(true).AsOf, "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/demo/config", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"demo": true, "site_key": f.siteKey})
	})
	mux.HandleFunc("/api/v1/auth/demo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.demoHit++
		f.mu.Unlock()
		f.entered.Store(true)
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "demo-viewer", "kind": "viewer"}, "owner": "demo-viewer", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		if !f.entered.Load() {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized", "code": "unauthorized"})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "demo-viewer", "kind": "viewer"}, "owner": "demo-viewer", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, boardFixture([][]krSpec{{{id: "kr1", title: "KR1", counts: [5]int{1, 0, 0, 0, 0}}}}))
	})
	mux.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, fleetFixture(true))
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}, "owner": []any{}, "l3": []any{}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	var ui http.Handler = webui.Handler()
	if f.siteKey != "" {
		ui = webui.WithTurnstileCSP(ui)
	}
	mux.Handle("/", ui)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !f.entered.Load() && (path == "/api/v1/health" || strings.HasPrefix(path, "/api/v1/views/") || path == "/api/v1/events/stream") {
			f.early.Add(1)
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid or missing credentials; send Authorization: Bearer <token>"})
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestDemoLoginShowsDemoEntry pins requirement 3 (SPEC §14.4): in demo mode the login modal
// offers a "View the live demo" button instead of a Bearer token field, and clicking it signs
// the browser in as the viewer and lands it on Work. A configured site key renders the Turnstile
// widget container (and withholds entry until a token arrives) without depending on network
// access to Cloudflare's own script.
func TestDemoLoginShowsDemoEntry(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	t.Run("unconfigured: demo entry signs in and lands on Work", func(t *testing.T) {
		f := &demoLoginFixture{}
		srv := f.start(t)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		b := cdp.Start(t, ctx, chromeBin)
		b.Navigate(t, srv.URL+"/#/work")

		b.WaitSelector(t, "#btn-demo-enter")
		if n := b.EvalInt(t, `document.querySelectorAll('#login-token-input').length`); n != 0 {
			t.Fatal("demo mode still rendered the Bearer token field")
		}
		if n := b.EvalInt(t, `document.querySelectorAll('#cf-turnstile').length`); n != 0 {
			t.Fatal("unconfigured demo mode rendered a Turnstile widget container")
		}

		b.Click(t, "#btn-demo-enter")
		b.Wait(t, `document.getElementById('modal-backdrop').classList.contains('hidden')`)
		b.WaitSelector(t, "#viewer-notice")

		if got := b.EvalString(t, `window.location.hash`); got != "#/work" {
			t.Errorf("after demo entry, hash = %q, want #/work", got)
		}
		if n := f.demoHit; n != 1 {
			t.Errorf("POST /api/v1/auth/demo called %d times, want 1", n)
		}
	})

	t.Run("configured: renders the Turnstile widget and withholds entry", func(t *testing.T) {
		f := &demoLoginFixture{siteKey: "test-site-key-123"}
		srv := f.start(t)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		b := cdp.Start(t, ctx, chromeBin)
		b.Navigate(t, srv.URL+"/#/work")

		b.WaitSelector(t, "#cf-turnstile")
		if got := b.EvalString(t, `document.getElementById('cf-turnstile').dataset.sitekey`); got != "test-site-key-123" {
			t.Errorf("turnstile site key = %q, want test-site-key-123", got)
		}
		if disabled := b.EvalString(t, `String(document.getElementById('btn-demo-enter').disabled)`); disabled != "true" {
			t.Error("demo entry button must stay disabled until Turnstile verifies")
		}
	})
}

// TestDemoLandingShowsLogo pins requirement 3: the demo-entry dialog shows the teuet
// wordmark, as an image with alt "teuet", above the dialog title.
func TestDemoLandingShowsLogo(t *testing.T) {
	t.Parallel()
	f := &demoLoginFixture{}
	srv := f.start(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, ctx, cdp.RequireChromium(t))
	b.Navigate(t, srv.URL+"/#/work")
	b.WaitSelector(t, "#btn-demo-enter")

	if n := b.EvalInt(t, `document.querySelectorAll('#modal-root .modal-logo').length`); n != 1 {
		t.Fatalf("demo landing dialog has %d .modal-logo images, want 1", n)
	}
	if got := b.EvalString(t, `document.querySelector('#modal-root .modal-logo').alt`); got != "teuet" {
		t.Errorf("modal logo alt = %q, want teuet", got)
	}
	if got := b.EvalString(t, `getComputedStyle(document.querySelector('#modal-root .modal-logo')).width`); got != "140px" {
		t.Errorf("modal logo width = %q, want 140px", got)
	}
	if got := b.EvalInt(t, `document.querySelector('#modal-root .modal-logo').compareDocumentPosition(document.getElementById('modal-title')) & Node.DOCUMENT_POSITION_FOLLOWING`); got == 0 {
		t.Error("modal logo must come before the dialog title")
	}
}

func TestDemoLandingShowsNoAuthErrors(t *testing.T) {
	t.Parallel()
	f := &demoLoginFixture{}
	srv := f.start(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, ctx, cdp.RequireChromium(t))
	b.Navigate(t, srv.URL+"/#/work")
	b.WaitSelector(t, "#btn-demo-enter")
	if got := b.EvalString(t, `document.body.textContent.match(/could not be read|Bearer|unreachable/i)?.[0] || ""`); got != "" {
		t.Errorf("landing error: %q", got)
	}
	b.Click(t, "#btn-demo-enter")
	b.WaitSelector(t, ".work-tree")
	if n := f.early.Load(); n != 0 {
		t.Errorf("%d protected reads before demo entry", n)
	}
	b.Wait(t, `document.querySelector("#viewer-notice") !== null && document.getElementById("health-banner")?.hidden === true`)
	if !f.health.Load() {
		t.Error("expected a successful health check after entry")
	}
}

func TestDemoShowsSnapshotTime(t *testing.T) {
	t.Parallel()
	healthReady := make(chan struct{})
	f := &demoLoginFixture{healthReady: healthReady}
	f.entered.Store(true)
	srv := f.start(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, ctx, cdp.RequireChromium(t))
	b.Call(t, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": "UTC"}, nil)
	b.Navigate(t, srv.URL+"/#/fleet")
	// Health and the Fleet view load independently. Let Fleet render first.
	b.WaitSelector(t, ".fleet-band-heartbeat time")
	close(healthReady)
	b.Wait(t, `document.getElementById("viewer-notice")?.innerText.includes("Snapshot as of 09:00")`)
	got := b.EvalString(t, `document.getElementById("viewer-notice").innerText`)
	if !strings.Contains(got, "Read-only view") || !strings.Contains(got, "Snapshot as of 09:00") || !strings.Contains(got, "(refreshed every few minutes)") {
		t.Fatalf("viewer notice = %q", got)
	}
	b.Wait(t, `document.querySelector(".fleet-band-heartbeat time").textContent === "26s ago"`)
	clock := b.EvalString(t, `(() => {
		const wallTime = Date.now;
		Date.now = () => wallTime() + 10000;
		try {
			return document.querySelector(".fleet-band-heartbeat time").closest(".page.fleet")._now().toISOString();
		} finally {
			Date.now = wallTime;
		}
	})()`)
	if want := fleetFixture(true).AsOf.Format("2006-01-02T15:04:05.000Z07:00"); clock != want {
		t.Fatalf("fleet clock advanced to %q from snapshot %q", clock, want)
	}
}

func TestDemoTurnstileLoadFailureShowsRetry(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &demoLoginFixture{siteKey: "test-site-key-123"}
	srv := f.start(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Network.setBlockedURLs", map[string]any{
		"urls": []string{"https://challenges.cloudflare.com/*"},
	}, nil)
	b.Navigate(t, srv.URL+"/#/work")

	b.WaitSelector(t, "#btn-demo-retry")
	if hidden := b.EvalString(t, `String(document.getElementById('modal-root').classList.contains('hidden'))`); hidden != "false" {
		t.Fatal("demo landing modal is hidden after Turnstile load failure")
	}
	errText := b.EvalString(t, `document.getElementById('demo-error').innerText`)
	if !strings.Contains(errText, "The bot check could not load.") || !strings.Contains(errText, "Retry") {
		t.Fatalf("demo error banner = %q, want message with Retry", errText)
	}
	if disabled := b.EvalString(t, `String(document.getElementById('btn-demo-enter').disabled)`); disabled != "true" {
		t.Error("demo entry button must stay disabled when Turnstile fails to load")
	}

	// Clicking Retry clears the cached failed load and re-attempts loading the widget script.
	b.Eval(t, `(() => {
		window.__turnstileAttempts = 0;
		new MutationObserver((records) => {
			for (const r of records) {
				for (const n of r.addedNodes) {
					if (n.tagName === 'SCRIPT' && n.src.includes('challenges.cloudflare.com/turnstile/v0/api.js')) {
						window.__turnstileAttempts++;
					}
				}
			}
		}).observe(document.head, { childList: true });
	})()`)
	b.Click(t, "#btn-demo-retry")
	b.Wait(t, `window.__turnstileAttempts >= 1`)
	b.WaitSelector(t, "#btn-demo-retry")
}

func TestDemoTurnstileScriptNotBlockedByCSP(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &demoLoginFixture{siteKey: "test-site-key-123"}
	srv := f.start(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Page.enable", nil, nil)
	b.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": `window.__cspViolations = [];
window.addEventListener("securitypolicyviolation", (e) => {
	window.__cspViolations.push({
		blockedURI: e.blockedURI,
		violatedDirective: e.violatedDirective,
		effectiveDirective: e.effectiveDirective,
	});
});`,
	}, nil)
	b.Navigate(t, srv.URL+"/#/work")

	b.WaitSelector(t, "#cf-turnstile")
	// Wait until the Turnstile script tag has been inserted (or already settled into load/failure),
	// then flush queued tasks so any securitypolicyviolation event is delivered.
	b.Wait(t, `Boolean(document.querySelector('script[src*="challenges.cloudflare.com"]') || document.querySelector('#btn-demo-retry') || window.turnstile)`)
	b.Eval(t, `new Promise((r) => setTimeout(r, 150))`)
	violations := b.EvalString(t, `JSON.stringify((window.__cspViolations || []).filter((v) =>
		String(v.blockedURI || "").includes("challenges.cloudflare.com")
	))`)
	if violations != "[]" {
		t.Fatalf("Turnstile script triggered CSP violation(s): %s", violations)
	}
}

func TestDemoTurnstileScriptIsExplicitRender(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &demoLoginFixture{siteKey: "test-site-key-123"}
	srv := f.start(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Call(t, "Page.enable", nil, nil)
	b.Call(t, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": `window.__turnstileSrcs = [];
new MutationObserver((records) => {
	for (const r of records) {
		for (const n of r.addedNodes) {
			if (n.tagName === "SCRIPT" && String(n.src || "").includes("challenges.cloudflare.com/turnstile")) {
				window.__turnstileSrcs.push(n.src);
			}
		}
	}
}).observe(document, { childList: true, subtree: true });`,
	}, nil)
	b.Call(t, "Network.setBlockedURLs", map[string]any{
		"urls": []string{"https://challenges.cloudflare.com/*"},
	}, nil)
	b.Navigate(t, srv.URL+"/#/work")

	b.Wait(t, `window.__turnstileSrcs && window.__turnstileSrcs.length > 0`)
	got := b.EvalString(t, `window.__turnstileSrcs[0]`)
	const want = "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit"
	if got != want {
		t.Fatalf("Turnstile script src = %q, want %q", got, want)
	}
}
