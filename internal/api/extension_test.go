package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
