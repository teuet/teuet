package webui

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestStaticAssetsImmutableAndCompressed is W70 requirement 1-2's acceptance bar: a static asset
// requested with the current build's ?v= query is cacheable forever (no revalidation round trip
// on a later cold load), while the same path without that query still revalidates on every use,
// and either way the server gzips a text response when the client says it accepts that encoding.
func TestStaticAssetsImmutableAndCompressed(t *testing.T) {
	h := Handler()
	get := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	versioned := get("/startup.js?v="+AssetsVersion(), map[string]string{"Accept-Encoding": "gzip"})
	if got := versioned.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("GET /startup.js?v=<current> Cache-Control = %q, want public, max-age=31536000, immutable", got)
	}
	if got := versioned.Header().Get("Content-Encoding"); got != "gzip" {
		t.Errorf("GET /startup.js?v=<current> Content-Encoding = %q, want gzip", got)
	}
	gz, err := gzip.NewReader(versioned.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	plain, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("reading gzip body: %v", err)
	}
	if len(plain) == 0 {
		t.Errorf("decompressed /startup.js body is empty")
	}

	// A stale or missing ?v= must keep revalidating: it must never be promised as immutable, since
	// the same path can (and does, across a deploy) start answering with different bytes.
	stale := get("/startup.js?v=stale-deploy", nil)
	if got := stale.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("GET /startup.js?v=stale-deploy Cache-Control = %q, want no-cache", got)
	}
	bare := get("/startup.js", nil)
	if got := bare.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("GET /startup.js Cache-Control = %q, want no-cache", got)
	}
	for _, url := range []string{"/views/fleet.js?bundle", "/views/fleet.js?v=stale-deploy&bundle"} {
		rec := get(url, nil)
		if cache := rec.Header().Get("Cache-Control"); rec.Code != http.StatusConflict || cache != "no-store" {
			t.Errorf("GET %s: status %d, cache %q; want 409, no-store", url, rec.Code, cache)
		}
	}

	// The shell document is never cached at all, versioned or not: it is what decides which build's
	// ?v= every other request names.
	index := get("/", nil)
	if got := index.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("GET / Cache-Control = %q, want no-store", got)
	}

	// A client that does not say it accepts gzip gets the plain body back uncompressed.
	plainReq := get("/startup.js?v="+AssetsVersion(), nil)
	if got := plainReq.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("GET /startup.js without Accept-Encoding: gzip Content-Encoding = %q, want empty", got)
	}
}
