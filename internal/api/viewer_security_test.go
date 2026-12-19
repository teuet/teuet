package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// viewerAllowed are the routes a read-only viewer credential may call (SPEC §9.2,
// §14.4): GET /api/v1/auth/me, GET /api/v1/views/*, the SSE stream, both health routes,
// and the login/logout pair that establishes and clears its session cookie so it can
// use the SPA without ever sending its Bearer token again. Everything else (every
// write, CAS objects/artifact contents, audit/snapshot export, node/run/admin
// routes) is denied by the absence of the demo bit from its permitted set.
var viewerAllowed = map[string]bool{
	"GET /api/v1/auth/me":          true,
	"POST /api/v1/auth/session":    true,
	"DELETE /api/v1/auth/session":  true,
	"GET /api/v1/events/stream":    true,
	"GET /api/v1/health":           true,
	"GET /healthz":                 true,
	"GET /api/v1/auth/demo/config": true,
}

func viewerAllowedPattern(pattern string) bool {
	return viewerAllowed[pattern] || strings.HasPrefix(pattern, "GET /api/v1/views/")
}

// TestViewerDeniedEverythingButViewReads pins SPEC §9.2/§14.4's deny-by-default rule:
// it walks the real mux's registrations (as security_baseline_test.go does, so a
// future route wired up without an explicit allowlist entry fails here instead of
// shipping reachable by a viewer) and asserts a viewer credential gets 403 on every
// route and method outside the fixed allowlist.
func TestViewerDeniedEverythingButViewReads(t *testing.T) {
	srv := newTestServer(t, Config{Service: newTestKernel(), SigningSecret: []byte("viewer-signing-secret")})
	routes := srv.routes(TransportHTTP)
	if len(*routes.registered) == 0 {
		t.Fatal("no routes registered; test would vacuously pass")
	}
	denied := 0
	for _, rec := range *routes.registered {
		if viewerAllowedPattern(rec.pattern) {
			continue
		}
		method, path := concretePath(rec.pattern)
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer viewer-secret")
		w := httptest.NewRecorder()
		routes.mux.ServeHTTP(w, req)
		denied++
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: viewer credential got %d, want %d (not allowlisted for a viewer)", rec.pattern, w.Code, http.StatusForbidden)
		}
	}
	if denied == 0 {
		t.Fatal("no non-allowlisted routes exercised; test would vacuously pass")
	}
}
