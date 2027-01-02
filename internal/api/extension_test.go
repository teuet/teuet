package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

func TestExtensionProxy(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" ||
			len(r.Header.Values("X-Teuet-Member")) != 1 || r.Header.Get("X-Teuet-Member") != string(ownerID) {
			t.Error("upstream got credentials or a forged member")
		}
		w.Header().Set("Set-Cookie", "test=ignored")
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/team/large":
			fmt.Fprint(w, strings.Repeat("a", extensionLimit+1))
		case "/team/redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			fmt.Fprint(w, r.URL.RequestURI())
		}
	}))
	defer backend.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	cfg := Config{Service: newTestKernel(), WebUI: webui.Handler(),
		PortalExtensions: []string{"reports=" + backend.URL + "/team/", "offline=" + dead.URL}}
	handler := newTestServer(t, cfg).Handler(TransportHTTP)
	for _, check := range []struct {
		path, token string
		status      int
	}{
		{"/x/", "", 401}, {"/x/reports/", "", 401}, {"/x/reports/", "viewer-secret", 403},
		{"/x/reports/", "l3-secret", 403}, {"/x/unknown/", "human-secret", 404},
		{"/x/offline/", "human-secret", 502}, {"/x/reports/large", "human-secret", 502},
		{"/x/reports/redirect", "human-secret", 502},
	} {
		got := hit(handler, "GET", check.path, check.token, "")
		if got.Code != check.status {
			t.Errorf("%s got %d, want %d", check.path, got.Code, check.status)
		}
	}
	if got := hit(handler, "GET", "/x/", "human-secret", "").Body.String(); strings.TrimSpace(got) != `["reports","offline"]` {
		t.Fatalf("extension names: %s", got)
	}
	login := hit(handler, "POST", "/api/v1/auth/session", "human-secret", "")
	cookie := demoCookie(t, login.Result())
	if cookie == nil {
		t.Fatal("no session")
	}
	for _, bearer := range []bool{false, true} {
		req := httptest.NewRequest("GET", "/x/reports/a/b?filter=one", nil)
		req.AddCookie(cookie)
		req.Header.Set("X-Teuet-Member", "forged")
		if bearer {
			req.Header.Set("Authorization", "Bearer human-secret")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 200 || w.Body.String() != "/team/a/b?filter=one" || w.Header().Get("Set-Cookie") != "" ||
			!strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'self'") {
			t.Errorf("proxy returned %d, %q, %v", w.Code, w.Body.String(), w.Header())
		}
	}
	if got := hit(handler, "GET", "/", "", "").Header().Get("Content-Security-Policy"); !strings.Contains(got, "frame-ancestors 'none'") {
		t.Errorf("portal CSP: %s", got)
	}
	cfg.Demo = true
	demo := newTestServer(t, cfg).Handler(TransportHTTP)
	viewer := demoCookie(t, hit(demo, "POST", "/api/v1/auth/demo", "", "{}").Result())
	if viewer == nil {
		t.Fatal("no demo session")
	}
	for _, path := range []string{"/x/", "/x/reports/"} {
		req := httptest.NewRequest("GET", path, nil)
		req.AddCookie(viewer)
		w := httptest.NewRecorder()
		demo.ServeHTTP(w, req)
		if w.Code != 404 {
			t.Errorf("demo %s got %d", path, w.Code)
		}
	}
	for _, invalid := range []string{"../bad=http://example.invalid", "page=file:///index.html", "page=http://user@example.invalid", "reports=" + backend.URL} {
		if _, err := parsePortalExtensions([]string{cfg.PortalExtensions[0], invalid}); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func TestExtensionForwardsWrites(t *testing.T) {
	var redirectFollowed, dropCalls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			redirectFollowed.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Custom") != "" ||
			len(r.Header.Values("X-Teuet-Member")) != 1 || r.Header.Get("X-Teuet-Member") != string(ownerID) {
			t.Errorf("upstream got forbidden headers or forged member: %v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		w.Header().Set("Set-Cookie", "upstream=ignored")
		w.Header().Set("X-Backend-Only", "strip")
		switch r.URL.Path {
		case "/team/created":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, "%s|%s|%s|%s|%s", r.Method, r.URL.RequestURI(), r.Header.Get("Accept"), r.Header.Get("Content-Type"), body)
		case "/team/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/team/conflict":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintf(w, "conflict:%s", body)
		case "/team/redirect":
			w.Header().Set("Location", "/elsewhere")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusFound)
			fmt.Fprint(w, "no-follow")
		case "/team/large":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, strings.Repeat("b", extensionLimit+1))
		case "/team/drop":
			dropCalls.Add(1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("expected hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, "%s|%s|%s", r.Method, r.URL.RequestURI(), body)
		}
	}))
	defer backend.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	cfg := Config{Service: newTestKernel(), WebUI: webui.Handler(),
		PortalExtensions: []string{"reports=" + backend.URL + "/team/", "offline=" + dead.URL}}
	srv := newTestServer(t, cfg)
	handler := srv.Handler(TransportHTTP)

	login := hit(handler, "POST", "/api/v1/auth/session", "human-secret", "")
	cookie := demoCookie(t, login.Result())
	if cookie == nil || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("want SameSite=Strict session cookie, got %v", cookie)
	}

	// All four write methods forward member, headers, query and body via both session cookie and bearer token.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, useBearer := range []bool{false, true} {
			payload := fmt.Sprintf(`{"method":%q,"bearer":%v}`, method, useBearer)
			req := httptest.NewRequest(method, "http://example.invalid/x/reports/created?k=1", strings.NewReader(payload))
			req.Header.Set("Accept", "application/json")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Teuet-Member", "forged")
			req.Header.Set("X-Custom", "secret")
			req.AddCookie(cookie)
			if useBearer {
				req.Header.Set("Authorization", "Bearer human-secret")
			} else {
				req.Header.Set("Origin", "http://example.invalid")
				req.Header.Set("Sec-Fetch-Site", "same-origin")
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			wantBody := fmt.Sprintf("%s|/team/created?k=1|application/json|application/json|%s", method, payload)
			if w.Code != http.StatusCreated || w.Body.String() != wantBody ||
				w.Header().Get("Content-Type") != "application/json" ||
				w.Header().Get("Content-Security-Policy") != webui.ExtensionCSP() ||
				w.Header().Get("Set-Cookie") != "" || w.Header().Get("X-Backend-Only") != "" {
				t.Errorf("%s (bearer=%v): got %d %q headers=%v", method, useBearer, w.Code, w.Body.String(), w.Header())
			}
		}
	}

	// Upstream 204 and 4xx statuses and bodies pass through with extension CSP and no Set-Cookie.
	for _, tc := range []struct {
		method, path, body string
		status             int
		wantBody           string
	}{
		{http.MethodDelete, "/x/reports/empty", "", http.StatusNoContent, ""},
		{http.MethodPut, "/x/reports/conflict", "v1", http.StatusConflict, "conflict:v1"},
		{http.MethodPost, "/x/reports/redirect", "go", http.StatusFound, "no-follow"},
	} {
		w := hit(handler, tc.method, tc.path, "human-secret", tc.body)
		if w.Code != tc.status || w.Body.String() != tc.wantBody ||
			w.Header().Get("Content-Security-Policy") != webui.ExtensionCSP() ||
			w.Header().Get("Set-Cookie") != "" || w.Header().Get("Location") != "" {
			t.Errorf("%s %s: got %d %q headers=%v", tc.method, tc.path, w.Code, w.Body.String(), w.Header())
		}
	}
	if redirectFollowed.Load() != 0 {
		t.Fatalf("proxy followed upstream redirect %d times", redirectFollowed.Load())
	}

	// Unreachable, dropped or oversized upstream response is 502 with no retry.
	for _, path := range []string{"/x/offline/save", "/x/reports/large", "/x/reports/drop"} {
		req := httptest.NewRequest(http.MethodPost, "/x/offline/save", strings.NewReader("{}"))
		req.URL.Path = path
		req.Header.Set("Authorization", "Bearer human-secret")
		req.Header.Set("Sec-Fetch-Dest", "iframe")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusBadGateway {
			t.Errorf("POST %s got %d, want 502", path, w.Code)
		}
	}
	if got := dropCalls.Load(); got != 1 {
		t.Fatalf("dropped write called backend %d times, want 1 (no retry)", got)
	}

	// Same access rules as GET: human HTTP only; no unauthenticated, viewer, L3, node, demo or unix access.
	for _, check := range []struct {
		method, path, token string
		status              int
	}{
		{http.MethodPost, "/x/reports/item", "", http.StatusUnauthorized},
		{http.MethodPost, "/x/reports/item", "viewer-secret", http.StatusForbidden},
		{http.MethodPut, "/x/reports/item", "l3-secret", http.StatusForbidden},
		{http.MethodPatch, "/x/reports/item", "node-secret", http.StatusForbidden},
		{http.MethodDelete, "/x/reports/item", "node-secret", http.StatusForbidden},
		{http.MethodPost, "/x/", "human-secret", http.StatusNotFound},
		{http.MethodPost, "/x/unknown/item", "human-secret", http.StatusNotFound},
	} {
		if got := hit(handler, check.method, check.path, check.token, "{}"); got.Code != check.status {
			t.Errorf("%s %s (%q) got %d, want %d", check.method, check.path, check.token, got.Code, check.status)
		}
	}
	if got := hit(srv.Handler(TransportUnix), http.MethodPost, "/x/reports/item", "human-secret", "{}"); got.Code != http.StatusNotFound {
		t.Errorf("unix POST /x/reports/item got %d, want 404", got.Code)
	}
	demoCfg := cfg
	demoCfg.Demo = true
	demo := newTestServer(t, demoCfg).Handler(TransportHTTP)
	viewer := demoCookie(t, hit(demo, "POST", "/api/v1/auth/demo", "", "{}").Result())
	if viewer == nil {
		t.Fatal("no demo session")
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req := httptest.NewRequest(method, "http://example.invalid/x/reports/item", strings.NewReader("{}"))
		req.Header.Set("Origin", "http://example.invalid")
		req.AddCookie(viewer)
		w := httptest.NewRecorder()
		demo.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("demo %s /x/reports/item got %d, want 404", method, w.Code)
		}
	}
}

func TestExtensionWriteRefusesForeignOrigin(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	handler := newTestServer(t, Config{
		Service:          newTestKernel(),
		PortalExtensions: []string{"reports=" + backend.URL},
	}).Handler(TransportHTTP)

	cookie := demoCookie(t, hit(handler, "POST", "/api/v1/auth/session", "human-secret", "").Result())
	if cookie == nil || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("want SameSite=Strict session cookie, got %v", cookie)
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, tc := range []struct {
			name, origin, fetchSite string
		}{
			{"foreign origin", "https://evil.invalid", ""},
			{"null origin", "null", ""},
			{"cross-site fetch metadata", "", "cross-site"},
			{"forged origin with cross-site", "http://example.invalid", "cross-site"},
		} {
			req := httptest.NewRequest(method, "http://example.invalid/x/reports/save", strings.NewReader(`{"a":1}`))
			req.AddCookie(cookie)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s (%s): got %d, want 403", method, tc.name, w.Code)
			}
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("backend saw %d requests from foreign origins, want 0", hits.Load())
	}

	// Sanity check: the same session cookie succeeds from the same origin.
	req := httptest.NewRequest(http.MethodPost, "http://example.invalid/x/reports/save", strings.NewReader(`{"a":1}`))
	req.AddCookie(cookie)
	req.Header.Set("Origin", "http://example.invalid")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("same-origin write got %d with %d backend hits, want 200 and 1", w.Code, hits.Load())
	}
}

func TestExtensionWriteBodyIsBounded(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		fmt.Fprintf(w, "%d", n)
	}))
	defer backend.Close()
	handler := newTestServer(t, Config{
		Service:          newTestKernel(),
		PortalExtensions: []string{"reports=" + backend.URL},
	}).Handler(TransportHTTP)

	// Exact 1 MiB body succeeds.
	exact := bytes.Repeat([]byte("a"), extensionRequestLimit)
	req := httptest.NewRequest(http.MethodPost, "/x/reports/upload", bytes.NewReader(exact))
	req.Header.Set("Authorization", "Bearer human-secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != fmt.Sprintf("%d", extensionRequestLimit) {
		t.Fatalf("exact 1 MiB write got %d %q, want 200 %d", w.Code, w.Body.String(), extensionRequestLimit)
	}

	// Above 1 MiB returns 413 for both declared Content-Length and chunked/unknown length, without touching backend.
	hits.Store(0)
	over := bytes.Repeat([]byte("a"), extensionRequestLimit+1)
	for _, unknownLength := range []bool{false, true} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
			var body io.Reader = bytes.NewReader(over)
			if unknownLength {
				body = io.NopCloser(bytes.NewReader(over))
			}
			req := httptest.NewRequest(method, "/x/reports/upload", body)
			if unknownLength {
				req.ContentLength = -1
			}
			req.Header.Set("Authorization", "Bearer human-secret")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("%s (unknownLength=%v): got %d, want 413", method, unknownLength, w.Code)
			}
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("backend saw %d oversized requests, want 0", hits.Load())
	}
}
