package webui_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

func TestWebShellStaticFS(t *testing.T) {
	staticFS := webui.StaticFS()
	required := []string{
		"index.html",
		"styles.css",
		"app.js",
		"lib/api.js",
		"lib/format.js",
		"lib/components.js",
	}
	for _, name := range required {
		data, err := fs.ReadFile(staticFS, name)
		if err != nil {
			t.Fatalf("StaticFS missing %s: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("StaticFS file %s is empty", name)
		}
	}

	assertExports := func(file string, exports []string) {
		t.Helper()
		raw, err := fs.ReadFile(staticFS, file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		src := string(raw)
		for _, sym := range exports {
			if !strings.Contains(src, "export function "+sym) &&
				!strings.Contains(src, "export async function "+sym) &&
				!strings.Contains(src, "export const "+sym) {
				t.Errorf("%s missing frozen export %q", file, sym)
			}
		}
	}

	assertExports("app.js", []string{"start"})
	assertExports("lib/api.js", []string{
		"getHealth", "getMe", "loginSession", "logoutSession",
		"getNow", "getGoals", "getDossier", "getTeam", "getEfficiency", "getEvolution",
		"getAudit", "getArtifact", "exportSnapshot",
		"connectEventStream",
	})
	// The portal is read-only: the API client must not export any decision/mutation endpoint.
	apiSrc, err := fs.ReadFile(staticFS, "lib/api.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, sym := range []string{"recordVerdict", "denyVerdict", "answerAsk", "applySteer", "claimUnclaimed",
		"setObjectivePriority", "approveProposal", "rejectProposal", "rollbackGenome", "decideFinding"} {
		if strings.Contains(string(apiSrc), sym) {
			t.Errorf("lib/api.js still exposes write endpoint %q", sym)
		}
	}
	assertExports("lib/format.js", []string{
		"shortID", "shortHash", "fmtTime", "fmtRelative", "fmtUSD",
		"fmtPct", "fmtNum", "fmtDurationSec", "isHuman",
	})
	assertExports("lib/components.js", []string{
		"el", "renderReading", "renderBasisPill", "renderUnavailable",
		"renderStatusPill", "renderEvidenceButton", "renderSectionHeader",
		"renderBarRow", "renderEmptyState",
	})
}

func TestWebShellHandlerHeadersAndFallback(t *testing.T) {
	h := webui.Handler()

	cases := []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantType   string
		wantBody   string
	}{
		{"root index", http.MethodGet, "/", http.StatusOK, "text/html", `<script id="app-entry" type="module" src="/startup.js?v=` + webui.AssetsVersion() + `"></script>`},
		{"explicit index", http.MethodGet, "/index.html", http.StatusOK, "text/html", `id="evidence-drawer"`},
		{"head index", http.MethodHead, "/", http.StatusOK, "text/html", ""},
		{"styles css", http.MethodGet, "/styles.css", http.StatusOK, "text/css", "--bg: #f7f8fa;"},
		{"app js", http.MethodGet, "/app.js", http.StatusOK, "text/javascript", "export async function start()"},
		{"lib api", http.MethodGet, "/lib/api.js", http.StatusOK, "text/javascript", "connectEventStream"},
		{"lib format", http.MethodGet, "/lib/format.js", http.StatusOK, "text/javascript", "export function shortID"},
		{"lib components", http.MethodGet, "/lib/components.js", http.StatusOK, "text/javascript", "export function renderReading"},
		{"spa fallback goals", http.MethodGet, "/goals", http.StatusOK, "text/html", `<div id="app"`},
		{"spa fallback dossier", http.MethodGet, "/dossier/dos-123", http.StatusOK, "text/html", `<div id="app"`},
		{"missing js 404", http.MethodGet, "/lib/missing.js", http.StatusNotFound, "", ""},
		{"missing css 404", http.MethodGet, "/missing.css", http.StatusNotFound, "", ""},
		{"missing api path 404", http.MethodGet, "/api/v1/health", http.StatusNotFound, "", ""},
		{"missing views prefix 404", http.MethodGet, "/views/unknown", http.StatusNotFound, "", ""},
		{"path traversal blocked", http.MethodGet, "/../../go.mod", http.StatusNotFound, "", ""},
		{"post rejected", http.MethodPost, "/", http.StatusMethodNotAllowed, "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s: status=%d want=%d", tc.method, tc.path, rec.Code, tc.wantStatus)
			}
			csp := rec.Header().Get("Content-Security-Policy")
			for _, directive := range []string{"default-src 'self'", "style-src 'self'", "script-src 'self'"} {
				if !strings.Contains(csp, directive) {
					t.Errorf("CSP header %q missing %q", csp, directive)
				}
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options=%q want nosniff", got)
			}
			if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
				t.Errorf("Referrer-Policy=%q want no-referrer", got)
			}
			if tc.wantType != "" {
				if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, tc.wantType) {
					t.Errorf("Content-Type=%q want substring %q", ct, tc.wantType)
				}
			}
			if tc.wantBody != "" && !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body missing expected snippet %q", tc.wantBody)
			}
			if tc.method == http.MethodPost && rec.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("Allow=%q want GET, HEAD", rec.Header().Get("Allow"))
			}
		})
	}
}

// TestIndexReferencesFavicon pins requirement 2: the SPA shell links a 32x32 favicon
// and an apple-touch-icon, both served by the existing embedded static handler as PNG.
func TestIndexReferencesFavicon(t *testing.T) {
	h := webui.Handler()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, `<link rel="icon" type="image/png" href="/favicon-32.png`) {
		t.Errorf("index.html missing favicon <link>; body=%q", body)
	}
	if !strings.Contains(body, `<link rel="apple-touch-icon" href="/apple-touch-icon.png`) {
		t.Errorf("index.html missing apple-touch-icon <link>; body=%q", body)
	}

	for _, path := range []string{"/favicon-32.png", "/apple-touch-icon.png"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d want=200", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "image/png") {
			t.Errorf("GET %s: Content-Type=%q want image/png", path, ct)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("GET %s: empty body", path)
		}
	}
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestStaticAssetsRevalidateByETag(t *testing.T) {
	h := webui.Handler()
	get := func(inm string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/views/fleet.js", nil)
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	first := get("")
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || etag == "" {
		t.Fatalf("status %d etag %q; want 200 with an ETag", first.Code, etag)
	}
	if cc := first.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("Cache-Control = %q; want no-cache", cc)
	}
	if rec := get(etag); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Fatalf("matching If-None-Match: status %d body %d bytes; want empty 304", rec.Code, rec.Body.Len())
	}
	if rec := get(`"stale"`); rec.Code != http.StatusOK || rec.Body.Len() == 0 || rec.Header().Get("ETag") != etag {
		t.Fatalf("mismatched If-None-Match: status %d; want 200 with body and current ETag", rec.Code)
	}
}

func TestAssetsVersionDerivesFromEmbeddedContent(t *testing.T) {
	v := webui.AssetsVersion()
	if len(v) != 12 || v == "dev" || strings.Trim(v, "0123456789abcdef") != "" || v != webui.AssetsVersion() {
		t.Fatalf("AssetsVersion = %q, want stable 12-char hex", v)
	}
	generator, err := os.ReadFile("bundle.go")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	h.Write(generator)
	_ = fs.WalkDir(webui.StaticFS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, _ := fs.ReadFile(webui.StaticFS(), name)
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(data))
		h.Write(data)
		return nil
	})
	if want := hex.EncodeToString(h.Sum(nil))[:12]; v != want {
		t.Fatalf("AssetsVersion = %q, want recomputed %q", v, want)
	}
}

func TestRelativeTimeNeverFutureForRecentEvents(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(webui.Handler())
	defer srv.Close()
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Navigate(t, srv.URL+"/lib/format.js")
	got := browser.EvalString(t, `import("/lib/format.js").then(f => {
		const ref = Date.parse("2026-12-17T03:19:00Z");
		f.setSnapshotTime(ref);
		return [-5000, 0, 500, 5000, 59999, 60000, 120000].map(ms => f.fmtRelative(ref + ms)).join(", ");
	})`)
	if want := "5s ago, just now, just now, just now, just now, just now, in 2m"; got != want {
		t.Errorf("relative times = %q, want %q", got, want)
	}
}
