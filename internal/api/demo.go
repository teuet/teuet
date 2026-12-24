package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// demoEntryRequest carries the Turnstile response token, when Turnstile is configured, for
// POST /api/v1/auth/demo (SPEC §14.4).
type demoEntryRequest struct {
	TurnstileToken string `json:"turnstile_token"`
}

// demoConfigResponse tells the web UI whether the server is running in demo mode at all, and if
// so whether to render the Turnstile widget before it calls POST /api/v1/auth/demo, and with
// which site key.
type demoConfigResponse struct {
	Demo    bool   `json:"demo"`
	SiteKey string `json:"site_key,omitempty"`
}

const (
	demoRateLimit  = 20 // entry attempts allowed per client IP within demoRateWindow
	demoRateWindow = time.Hour
)

// demoLimiter is a simple fixed-window-per-IP counter: it exists only to blunt anonymous abuse of
// POST /api/v1/auth/demo, never to gate the read-only views themselves.
type demoLimiter struct {
	mu      sync.Mutex
	windows map[string]demoWindow
}

type demoWindow struct {
	start time.Time
	count int
}

func (l *demoLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windows == nil {
		l.windows = make(map[string]demoWindow)
	}
	w, ok := l.windows[ip]
	if !ok || now.Sub(w.start) >= demoRateWindow {
		w = demoWindow{start: now}
	}
	w.count++
	l.windows[ip] = w
	return w.count <= demoRateLimit
}

// clientIP prefers Cloudflare's CF-Connecting-IP (the edge-verified client address behind a
// Cloudflare tunnel or proxy) and falls back to the direct TCP peer address.
func clientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// demoConfig serves GET /api/v1/auth/demo/config unauthenticated: the web UI reads it on every
// boot, before it knows whether the server runs in demo mode, to decide whether to render the
// "View the live demo" button and its Turnstile widget. It always answers 200 so a signed-out
// load against a non-demo server never logs a 404; demoConfigResponse.Demo carries the answer.
func (s *Server) demoConfig(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.Demo {
		writeJSON(w, r, http.StatusOK, demoConfigResponse{})
		return
	}
	writeJSON(w, r, http.StatusOK, demoConfigResponse{Demo: true, SiteKey: s.cfg.TurnstileSiteKey})
}

// demoEntry serves POST /api/v1/auth/demo: anonymous entry into the read-only demo (SPEC §14.4).
// It never touches the ledger; it rate-limits per client IP, verifies a Turnstile token when one is
// configured, and on success sets the short-lived viewer session cookie.
func (s *Server) demoEntry(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.Demo {
		http.NotFound(w, r)
		return
	}
	ip := clientIP(r)
	if !s.demoLimiter.allow(ip, s.now()) {
		writeError(w, r, errDemoRateLimit)
		return
	}
	if s.cfg.TurnstileSiteKey != "" {
		req, err := readJSON[demoEntryRequest](w, r)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if s.cfg.TurnstileVerify == nil {
			writeError(w, r, errors.New("demo entry has no Turnstile verifier"))
			return
		}
		ok, err := s.cfg.TurnstileVerify(r.Context(), req.TurnstileToken, ip)
		if err != nil || !ok {
			writeError(w, r, errForbidden)
			return
		}
	}
	s.setDemoSession(w, r)
	writeJSON(w, r, http.StatusOK, AuthMeResponse{Auth: domain.AuthenticatedPrincipal{Principal: demoViewer, Owner: demoViewer.ID}})
}

const turnstileVerifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

// NewTurnstileVerifier builds the real Cloudflare Turnstile verifier: it POSTs the response token
// and the configured secret to Cloudflare's siteverify endpoint over the given client (defaulting
// to http.DefaultClient), and reports exactly the "success" field (SPEC §14.4).
func NewTurnstileVerifier(secret string, client *http.Client) TurnstileVerifier {
	if client == nil {
		client = http.DefaultClient
	}
	return func(ctx context.Context, token, remoteIP string) (bool, error) {
		if strings.TrimSpace(token) == "" {
			return false, nil
		}
		form := url.Values{"secret": {secret}, "response": {token}}
		if remoteIP != "" {
			form.Set("remoteip", remoteIP)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, turnstileVerifyURL, strings.NewReader(form.Encode()))
		if err != nil {
			return false, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res, err := client.Do(req)
		if err != nil {
			return false, err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(io.LimitReader(res.Body, maxRequest))
		if err != nil {
			return false, err
		}
		var reply struct {
			Success bool `json:"success"`
		}
		if err := json.Unmarshal(body, &reply); err != nil {
			return false, fmt.Errorf("decode turnstile siteverify response: %w", err)
		}
		return reply.Success, nil
	}
}
