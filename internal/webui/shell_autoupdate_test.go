package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// TestWebShellReloadsOnNewBuild asserts the shell reloads itself when a later health response
// reports a different build, and stays put while the build is unchanged.
func TestWebShellReloadsOnNewBuild(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)

	var build atomic.Value
	var documents atomic.Int32
	var healthHits atomic.Int32
	build.Store("aaaa")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		healthHits.Add(1)
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": 3, "as_of": "2026-12-11T09:00:00Z", "build": build.Load()})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	static := webui.Handler()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			documents.Add(1)
		}
		static.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	healthSettled := `performance.getEntriesByType("resource").some((e) => e.name.endsWith("/api/v1/health") && e.responseEnd > 0)`
	browser.Navigate(t, srv.URL+"/#/now")
	browser.WaitSelector(t, `#btn-sign-out`)
	browser.Wait(t, healthSettled)
	browser.Eval(t, `new Promise((r) => requestAnimationFrame(r))`)

	// Same build on refresh: no reload.
	beforeHealth := healthHits.Load()
	browser.Eval(t, `document.getElementById("btn-refresh").click()`)
	waitUntil(t, "health refresh with unchanged build", func() bool { return healthHits.Load() > beforeHealth })
	// Confirm the unchanged build triggers no reload after the health response lands.
	time.Sleep(150 * time.Millisecond)
	if n := documents.Load(); n != 1 {
		t.Fatalf("unchanged build reloaded the page: %d document loads", n)
	}

	// New build on the next health response: exactly one reload.
	browser.Eval(t, `window.__beforeReload = true`)
	build.Store("bbbb")
	browser.Eval(t, `document.getElementById("btn-refresh").click()`)
	waitUntil(t, "page reload on new build", func() bool { return documents.Load() >= 2 })
	if n := documents.Load(); n != 2 {
		t.Fatalf("new build should reload once: %d document loads", n)
	}
	browser.Wait(t, `!window.__beforeReload && Boolean(document.querySelector("#btn-sign-out")) && `+healthSettled)
	browser.Eval(t, `new Promise((r) => requestAnimationFrame(r))`)
	beforeHealth = healthHits.Load()
	browser.Eval(t, `document.getElementById("btn-refresh").click()`)
	waitUntil(t, "health refresh after reload", func() bool { return healthHits.Load() > beforeHealth })
	// Confirm the reloaded page does not loop into another reload.
	time.Sleep(150 * time.Millisecond)
	if n := documents.Load(); n != 2 {
		t.Fatalf("reloaded page looped: %d document loads", n)
	}
}
