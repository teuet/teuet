package webui

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEntryPageForbidsTransformation(t *testing.T) {
	h := Handler()
	get := func(p string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		return rec
	}
	for _, p := range []string{"/", "/index.html", "/dossiers/some-deep-route"} {
		if got := get(p).Header().Get("Cache-Control"); got != "no-store, no-transform" {
			t.Errorf("GET %s Cache-Control = %q, want no-store, no-transform", p, got)
		}
	}
	if got := get("/app.js?v=" + AssetsVersion()).Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("GET /app.js?v=<current> Cache-Control = %q, want public, max-age=31536000, immutable", got)
	}
	rec := get("/app.js")
	if rec.Header().Get("ETag") == "" || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("GET /app.js ETag=%q Cache-Control=%q, want ETag and no-cache",
			rec.Header().Get("ETag"), rec.Header().Get("Cache-Control"))
	}
}
