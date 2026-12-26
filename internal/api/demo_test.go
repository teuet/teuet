package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/webui"
)

func readBody(t *testing.T, res *http.Response, dest any) error {
	t.Helper()
	return json.NewDecoder(res.Body).Decode(dest)
}

// fakeTurnstile reports verified for every call when it is true, and records the token and
// remote IP it was asked to verify, so a test can assert on them without calling Cloudflare.
type fakeTurnstile struct {
	verified   bool
	calls      int
	lastToken  string
	lastRemote string
}

func (f *fakeTurnstile) verify(_ context.Context, token, remoteIP string) (bool, error) {
	f.calls++
	f.lastToken, f.lastRemote = token, remoteIP
	return f.verified, nil
}

func demoCookie(t *testing.T, res *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range res.Cookies() {
		if c.Name == sessionName {
			return c
		}
	}
	return nil
}

// TestDemoEntryRequiresTurnstileWhenConfigured pins requirement 2 (SPEC §14.4): POST
// /api/v1/auth/demo issues a viewer session when Turnstile is unconfigured, requires and honors a
// verified Turnstile token when one is configured (fake verifier: pass -> viewer cookie, fail ->
// 403), and GET /api/v1/auth/demo/config reports the configured site key.
func TestDemoEntryRequiresTurnstileWhenConfigured(t *testing.T) {
	t.Run("unconfigured issues a viewer cookie outright", func(t *testing.T) {
		srv := newTestServer(t, Config{Service: newTestKernel(), SigningSecret: []byte("demo-signing-secret-unconfigured"), Demo: true})
		s := httptest.NewServer(srv.Handler(TransportHTTP))
		t.Cleanup(s.Close)

		res, err := http.Post(s.URL+"/api/v1/auth/demo", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("unconfigured demo entry: got %d, want 200", res.StatusCode)
		}
		if demoCookie(t, res) == nil {
			t.Fatal("unconfigured demo entry set no session cookie")
		}

		cfgRes, err := http.Get(s.URL + "/api/v1/auth/demo/config")
		if err != nil {
			t.Fatal(err)
		}
		defer cfgRes.Body.Close()
		var cfg demoConfigResponse
		if err := readBody(t, cfgRes, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.SiteKey != "" {
			t.Fatalf("unconfigured demo config reported a site key %q", cfg.SiteKey)
		}
	})

	t.Run("configured: a verified token issues a viewer cookie", func(t *testing.T) {
		fake := &fakeTurnstile{verified: true}
		srv := newTestServer(t, Config{
			Service: newTestKernel(), SigningSecret: []byte("demo-signing-secret-configured-ok"),
			Demo: true, TurnstileSiteKey: "site-key-1", TurnstileVerify: fake.verify,
		})
		s := httptest.NewServer(srv.Handler(TransportHTTP))
		t.Cleanup(s.Close)

		cfgRes, err := http.Get(s.URL + "/api/v1/auth/demo/config")
		if err != nil {
			t.Fatal(err)
		}
		defer cfgRes.Body.Close()
		var cfg demoConfigResponse
		if err := readBody(t, cfgRes, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.SiteKey != "site-key-1" {
			t.Fatalf("demo config site key = %q, want site-key-1", cfg.SiteKey)
		}

		res, err := http.Post(s.URL+"/api/v1/auth/demo", "application/json", strings.NewReader(`{"turnstile_token":"good-token"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("verified demo entry: got %d, want 200", res.StatusCode)
		}
		if demoCookie(t, res) == nil {
			t.Fatal("verified demo entry set no session cookie")
		}
		if fake.calls != 1 || fake.lastToken != "good-token" {
			t.Fatalf("verifier called %d times with token %q, want 1 call with good-token", fake.calls, fake.lastToken)
		}
	})

	t.Run("configured: a failed verification is refused", func(t *testing.T) {
		fake := &fakeTurnstile{verified: false}
		srv := newTestServer(t, Config{
			Service: newTestKernel(), SigningSecret: []byte("demo-signing-secret-configured-bad"),
			Demo: true, TurnstileSiteKey: "site-key-1", TurnstileVerify: fake.verify,
		})
		s := httptest.NewServer(srv.Handler(TransportHTTP))
		t.Cleanup(s.Close)

		res, err := http.Post(s.URL+"/api/v1/auth/demo", "application/json", strings.NewReader(`{"turnstile_token":"bad-token"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("failed verification: got %d, want 403", res.StatusCode)
		}
		if demoCookie(t, res) != nil {
			t.Fatal("failed verification still set a session cookie")
		}
		if fake.calls != 1 {
			t.Fatalf("verifier called %d times, want 1", fake.calls)
		}
	})

	t.Run("demo entry is unavailable outside demo mode", func(t *testing.T) {
		srv := newTestServer(t, Config{Service: newTestKernel(), SigningSecret: []byte("demo-signing-secret-non-demo")})
		s := httptest.NewServer(srv.Handler(TransportHTTP))
		t.Cleanup(s.Close)

		res, err := http.Post(s.URL+"/api/v1/auth/demo", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("demo entry outside demo mode: got %d, want 404", res.StatusCode)
		}
	})
}

func TestDemoTurnstileCSPAllowsChallengeOrigin(t *testing.T) {
	const baseCSP = "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data: blob:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"
	const cfOrigin = "https://challenges.cloudflare.com"

	assertCSP := func(t *testing.T, cfg Config, policy string) {
		t.Helper()
		cfg.Service = newTestKernel()
		cfg.WebUI = webui.Handler()
		srv := newTestServer(t, cfg)
		rec := httptest.NewRecorder()
		srv.Handler(TransportHTTP).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /: status=%d, want 200", rec.Code)
		}
		_, script, found := strings.Cut(rec.Body.String(), `<script data-startup="`)
		_, script, opened := strings.Cut(script, `">`)
		script, _, closed := strings.Cut(script, "</script>")
		if !found || !opened || !closed || script == "" {
			t.Fatal("portal startup script missing")
		}
		hash := sha256.Sum256([]byte(script))
		want := strings.Replace(policy, "script-src 'self'", "script-src 'self' 'sha256-"+base64.StdEncoding.EncodeToString(hash[:])+"'", 1)
		if got := rec.Header().Get("Content-Security-Policy"); got != want {
			t.Errorf("CSP = %q, want %q", got, want)
		}
	}

	t.Run("demo with site key allows Cloudflare Turnstile script and frame", func(t *testing.T) {
		policy := strings.Replace(baseCSP, "script-src 'self';", "script-src 'self' "+cfOrigin+"; frame-src "+cfOrigin+";", 1)
		assertCSP(t, Config{Demo: true, TurnstileSiteKey: "site-key-1"}, policy)
	})

	t.Run("demo without site key requires strict CSP", func(t *testing.T) {
		assertCSP(t, Config{Demo: true}, baseCSP)
	})

	t.Run("normal mode requires strict CSP", func(t *testing.T) {
		assertCSP(t, Config{}, baseCSP)
		assertCSP(t, Config{TurnstileSiteKey: "site-key-1"}, baseCSP)
	})
}

// TestDemoConfigAnswersOnNonDemoServer: a real non-demo server answers GET
// /api/v1/auth/demo/config with 200 and demo=false, so a signed-out page load never logs a 404.
func TestDemoConfigAnswersOnNonDemoServer(t *testing.T) {
	srv := newTestServer(t, Config{Service: newTestKernel(), SigningSecret: []byte("non-demo-signing-secret-000000")})
	s := httptest.NewServer(srv.Handler(TransportHTTP))
	t.Cleanup(s.Close)
	res, err := http.Get(s.URL + "/api/v1/auth/demo/config")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("non-demo demo/config: got %d, want 200", res.StatusCode)
	}
	var cfg demoConfigResponse
	if err := readBody(t, res, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Demo || cfg.SiteKey != "" {
		t.Fatalf("non-demo demo/config = %+v, want demo=false and no site key", cfg)
	}
	post, err := http.Post(s.URL+"/api/v1/auth/demo", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	post.Body.Close()
	if post.StatusCode != http.StatusNotFound {
		t.Fatalf("non-demo POST /auth/demo: got %d, want 404", post.StatusCode)
	}
}
