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
	build.Store("aaaa")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	browser := cdp.Start(t, ctx, chromeBin)
	browser.Navigate(t, srv.URL+"/#/now")
	browser.WaitSelector(t, `#btn-sign-out`)

	// Same build on refresh: no reload.
	browser.Eval(t, `document.getElementById("btn-refresh").click()`)
	time.Sleep(500 * time.Millisecond)
	if n := documents.Load(); n != 1 {
		t.Fatalf("unchanged build reloaded the page: %d document loads", n)
	}

	// New build on the next health response: exactly one reload.
	build.Store("bbbb")
	browser.Eval(t, `document.getElementById("btn-refresh").click()`)
	deadline := time.Now().Add(5 * time.Second)
	for documents.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := documents.Load(); n != 2 {
		t.Fatalf("new build should reload once: %d document loads", n)
	}
	browser.WaitSelector(t, `#btn-sign-out`)
	browser.Eval(t, `document.getElementById("btn-refresh").click()`)
	time.Sleep(500 * time.Millisecond)
	if n := documents.Load(); n != 2 {
		t.Fatalf("reloaded page looped: %d document loads", n)
	}
}
