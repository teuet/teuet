package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// signedOutFixture fakes a normal (non-demo) `teuet serve` deployment: unauthenticated until
// POST /api/v1/auth/session succeeds, then every read behaves as the signed-in human. It never
// registers /api/v1/auth/demo/config, so GET returns 404 and the client runs the ordinary
// token-login path rather than the demo-landing path.
type signedOutFixture struct {
	early      atomic.Int32  // protected reads served while unauthenticated
	holdHealth chan struct{} // the signed-in health read answers once this is closed
}

const (
	signedOutToken   = "tok-human-alice-secret-1234"
	signedOutSession = "sess-alice-ok"
	signedOutErr     = "invalid or missing credentials: send Authorization: Bearer <token>"
)

func (f *signedOutFixture) isAuthed(r *http.Request) bool {
	if c, err := r.Cookie("teuet_session"); err == nil && c.Value == signedOutSession {
		return true
	}
	return r.Header.Get("Authorization") == "Bearer "+signedOutToken
}

func (f *signedOutFixture) protect(w http.ResponseWriter, r *http.Request) bool {
	if f.isAuthed(r) {
		return true
	}
	f.early.Add(1)
	writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": signedOutErr, "code": "unauthorized"})
	return false
}

func (f *signedOutFixture) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if !f.protect(w, r) {
			return
		}
		select {
		case <-f.holdHealth:
		case <-r.Context().Done():
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": 3, "as_of": fleetFixture(true).AsOf, "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		if !f.isAuthed(r) {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized", "code": "unauthorized"})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/auth/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.SetCookie(w, &http.Cookie{Name: "teuet_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
			writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		var req struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" {
			tok = req.Token
		}
		if tok != signedOutToken {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid token", "code": "unauthorized"})
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "teuet_session", Value: signedOutSession, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		if !f.protect(w, r) {
			return
		}
		writeTestJSON(w, http.StatusOK, boardFixture([][]krSpec{{{id: "kr1", title: "KR1", counts: [5]int{1, 0, 0, 0, 0}}}}))
	})
	mux.HandleFunc("/api/v1/views/now", func(w http.ResponseWriter, r *http.Request) {
		if !f.protect(w, r) {
			return
		}
		writeTestJSON(w, http.StatusOK, fleetFixture(true))
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		if !f.protect(w, r) {
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"items": []any{}, "owner": []any{}, "l3": []any{}})
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		if !f.isAuthed(r) {
			f.early.Add(1)
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": signedOutErr, "code": "unauthorized"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	// /api/v1/auth/demo/config is deliberately not registered: a 404 there means demo mode is off.
	mux.Handle("/", webui.Handler())

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestSignedOutShowsNoErrorsBehindLogin pins the signed-out first screen (non-demo mode): while
// there is no session, the shell shows the sign-in dialog over a calm background, never fetching
// health or views (so neither a red "health endpoint unreachable" banner nor an auth-error view
// can flash behind the dialog), matching the no-fetch-before-entry rule demo mode already applies
// before its own landing screen. Signing in then loads normally.
func TestSignedOutShowsNoErrorsBehindLogin(t *testing.T) {
	t.Parallel()
	chromeBin := cdp.RequireChromium(t)
	f := &signedOutFixture{holdHealth: make(chan struct{})}
	srv := f.start(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	b := cdp.Start(t, ctx, chromeBin)
	b.Navigate(t, srv.URL+"/#/work")

	b.WaitSelector(t, "#login-token-input")

	if n := b.EvalInt(t, `document.querySelectorAll('.banner-danger').length -
		[...document.querySelectorAll('.banner-danger')].filter(el => el.hidden || el.classList.contains('hidden')).length`); n != 0 {
		t.Errorf("%d visible .banner-danger element(s) behind the sign-in dialog", n)
	}

	outsideText := b.EvalString(t, `(() => {
		const clone = document.body.cloneNode(true);
		clone.querySelector('#modal-root')?.remove();
		clone.querySelector('#modal-backdrop')?.remove();
		return clone.textContent.match(/could not be read|unreachable|Bearer/i)?.[0] || "";
	})()`)
	if outsideText != "" {
		t.Errorf("found alarming text behind the dialog: %q", outsideText)
	}

	if n := f.early.Load(); n != 0 {
		t.Errorf("%d protected read(s) served before sign-in; non-demo mode must not fetch views/health with no session", n)
	}

	// Signing in then loads the fleet normally: health is fetched, and the board renders.
	b.Eval(t, fmt.Sprintf(`(() => {
		const inp = document.getElementById('login-token-input');
		inp.value = %q;
		window.__submit = inp.form.querySelector('[type="submit"]');
		inp.form.requestSubmit();
	})()`, signedOutToken))
	b.Wait(t, `document.querySelector('[data-principal-id="alice"]') !== null`)
	b.WaitSelector(t, ".work-tree")
	bannerHidden := func(when string) {
		t.Helper()
		if got := b.EvalString(t, `String(document.getElementById("health-banner").hidden)`); got != "true" {
			t.Errorf("health banner hidden %s = %q, want true", when, got)
		}
	}
	// The live stream reports before health has answered: an unanswered read is not an unreachable endpoint.
	b.WaitSelector(t, "#sse-dot.pulse-live")
	bannerHidden("while the health read is open")
	// The form enables its button again only once the first health read and render are both done.
	close(f.holdHealth)
	b.Wait(t, `!window.__submit.disabled`)
	bannerHidden("after sign-in")
}
