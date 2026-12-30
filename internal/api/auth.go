package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

const (
	sessionName   = "teuet_session"
	sessionTTL    = 30 * 24 * time.Hour
	maxTokenBytes = 4096
)

type access uint8

const (
	human access = 1 << iota
	l3
	run
	node
	invite
	// demo is the read-only viewer principal's sole bit (SPEC §9.2, §14.4): it is
	// never included in planners/authenticated, so it must be added
	// explicitly to a route's permitted set to let a viewer reach it. That is the
	// allowlist: every route that doesn't mention viewerReads denies a viewer by
	// construction, including one added later without remembering this rule.
	demo

	authenticated = human | l3 | run | node
	planners      = human | l3
	// viewerReads is planners' bit set plus demo: the handful of read routes a demo
	// viewer may call (SPEC §14.4). Routes that must stay closed to a viewer (writes,
	// CAS/artifact content, audit export, node/run/admin routes) keep using
	// planners/authenticated unchanged.
	viewerReads = planners | demo
)

// routeRecord pins one mux registration for the security baseline test, which walks every
// registered pattern and fails if a new route is wired up without going through handle/open.
type routeRecord struct {
	pattern   string
	gated     bool // true when handle()'s token/session check guards this pattern
	permitted access
}

type router struct {
	*Server
	mux        *http.ServeMux
	transport  TransportKind
	registered *[]routeRecord
}

// open registers a route that enforces its own credential scheme (a signed CAS URL, a
// same-origin-only cookie clear) instead of handle()'s Bearer-token/session gate.
func (rt router) open(pattern string, handler http.HandlerFunc) {
	*rt.registered = append(*rt.registered, routeRecord{pattern: pattern})
	rt.mux.HandleFunc(pattern, handler)
}

func (rt router) handle(pattern string, permitted access, handler func(http.ResponseWriter, *http.Request, domain.AuthenticatedPrincipal)) {
	*rt.registered = append(*rt.registered, routeRecord{pattern: pattern, gated: true, permitted: permitted})
	rt.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		auth, err := rt.authenticate(r)
		if err != nil {
			if pattern == "POST /api/v1/join" && (errors.Is(err, kernel.ErrInvitationUsed) || errors.Is(err, kernel.ErrInvitationExpired) || errors.Is(err, kernel.ErrInvitationRevoked)) {
				failCall(w, r, err)
				return
			}
			if errors.Is(err, kernel.ErrForbidden) || errors.Is(err, store.ErrNotFound) {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeError(w, r, errUnauthorized)
				return
			}
			failCall(w, r, err)
			return
		}
		actorRole := role(auth)
		if permitted&actorRole == 0 {
			writeError(w, r, errForbidden)
			return
		}
		if values := r.Header.Values(L3SessionHeader); len(values) > 0 {
			epoch, hash, err := parseL3Session(values[0])
			if len(values) != 1 || err != nil {
				writeError(w, r, errBadRequest)
				return
			}
			r = r.WithContext(kernel.WithL3Session(r.Context(), epoch, hash))
		} else if rt.transport == TransportHTTP && actorRole == human && len(r.Header.Values("Authorization")) == 0 {
			// On HTTP, a human authenticated without Authorization used a browser session.
			r = r.WithContext(kernel.WithBrowserHuman(r.Context()))
		}
		rt.slideSession(w, r)
		if auth.Principal.Kind == domain.PrincipalViewer {
			w = redactingWriter{w, rt.filter}
		}
		handler(w, r, auth)
	})
}

func role(auth domain.AuthenticatedPrincipal) access {
	if auth.Principal.ID == "" {
		return 0
	}
	if auth.Scope.InviteOnly {
		if auth.Principal.Kind == domain.PrincipalHuman {
			return invite
		}
		return 0
	}
	switch auth.Principal.Kind {
	case domain.PrincipalHuman:
		return human
	case domain.PrincipalL3:
		return l3
	case domain.PrincipalRun:
		s := auth.Scope
		if s.RunID != nil && *s.RunID == auth.Principal.ID && s.DossierID != nil && *s.DossierID != "" &&
			s.LeaseEpoch != nil && *s.LeaseEpoch > 0 {
			return run
		}
	case domain.PrincipalNode:
		return node
	case domain.PrincipalViewer:
		return demo
	}
	return 0
}

func bearer(r *http.Request) (domain.Hash, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(strings.TrimSpace(values[0]), " ")
	token = strings.TrimSpace(token)
	if !ok || !strings.EqualFold(scheme, "Bearer") || !validToken(token) {
		return "", false
	}
	return TokenHash(token), true
}

func validToken(token string) bool {
	if token == "" || len(token) > maxTokenBytes {
		return false
	}
	for i := range len(token) {
		if token[i] <= ' ' || token[i] >= 127 || token[i] == ',' {
			return false
		}
	}
	return true
}

func (rt router) authenticate(r *http.Request) (domain.AuthenticatedPrincipal, error) {
	if rt.cfg.Demo {
		// Demo mode never trusts a Bearer token or an ordinary session cookie, even a genuinely
		// valid one: the ledger underneath is a read-only copy with no owner to vouch for one,
		// and every request must authenticate as the anonymous viewer or not at all (SPEC §14.4).
		return rt.authenticateDemo(r)
	}
	var auth domain.AuthenticatedPrincipal
	if len(r.Header.Values("Authorization")) != 0 {
		hash, ok := bearer(r)
		if !ok {
			return auth, errUnauthorized
		}
		return rt.cfg.Service.AuthenticateToken(r.Context(), hash)
	}
	cookie, err := r.Cookie(sessionName)
	if err == nil {
		hash, ok := rt.sessionDigest(cookie.Value)
		if !ok {
			return auth, errUnauthorized
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
			return auth, errForbidden
		}
		return rt.cfg.Service.AuthenticateToken(r.Context(), hash)
	}
	if rt.transport == TransportUnix && rt.cfg.LocalOwner != nil {
		return domain.AuthenticatedPrincipal{Principal: *rt.cfg.LocalOwner, Owner: rt.cfg.LocalOwner.ID}, nil
	}
	return auth, errUnauthorized
}

func (s *Server) sessionDigest(value string) (domain.Hash, bool) {
	payload, signature, ok := strings.Cut(value, ".")
	if !ok || !hmac.Equal([]byte(signature), []byte(s.signSession(payload))) {
		return "", false
	}
	digest, rawExpiry, ok := strings.Cut(payload, ":")
	expires, err := strconv.ParseInt(rawExpiry, 10, 64)
	hash := domain.Hash(digest)
	return hash, ok && domain.ValidDigest(hash) && err == nil && s.now().Before(time.Unix(expires, 0))
}

func (s *Server) signSession(payload string) string {
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte("teuet-session-v1\x00" + payload))
	return hex.EncodeToString(mac.Sum(nil))
}

// demoViewer is the single anonymous read-only principal every demo-mode session authenticates as
// (SPEC §14.4). It owns itself, like a human's own token, and is never recorded in the ledger: a demo
// session cookie carries its own signed expiry instead of a stored token hash, so issuing or verifying
// one never reads or writes the read-only ledger underneath.
var demoViewer = domain.Principal{ID: "demo-viewer", Kind: domain.PrincipalViewer}

const demoSessionTTL = 12 * time.Hour

// signDemoSession uses a distinct HMAC domain from signSession so a demo cookie can never be
// mistaken for, or forged from, an ordinary token-hash session cookie.
func (s *Server) signDemoSession(payload string) string {
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte("teuet-demo-session-v1\x00" + payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) demoSessionValue(expires time.Time) string {
	payload := "viewer:" + strconv.FormatInt(expires.Unix(), 10)
	return payload + "." + s.signDemoSession(payload)
}

func (s *Server) verifyDemoSession(value string) bool {
	payload, signature, ok := strings.Cut(value, ".")
	if !ok || !hmac.Equal([]byte(signature), []byte(s.signDemoSession(payload))) {
		return false
	}
	kind, rawExpiry, ok := strings.Cut(payload, ":")
	if !ok || kind != "viewer" {
		return false
	}
	expires, err := strconv.ParseInt(rawExpiry, 10, 64)
	return err == nil && s.now().Before(time.Unix(expires, 0))
}

// setDemoSession issues the short-lived viewer cookie POST /api/v1/auth/demo grants (SPEC §14.4).
func (s *Server) setDemoSession(w http.ResponseWriter, r *http.Request) {
	cookie := browserCookie(r)
	cookie.Expires = s.now().Add(demoSessionTTL).Truncate(time.Second)
	cookie.MaxAge = int(demoSessionTTL / time.Second)
	cookie.Value = s.demoSessionValue(cookie.Expires)
	http.SetCookie(w, &cookie)
}

// authenticateDemo accepts only a cookie this server itself signed via setDemoSession; a Bearer
// token of any kind, or no cookie at all, is refused (SPEC §14.4).
func (rt router) authenticateDemo(r *http.Request) (domain.AuthenticatedPrincipal, error) {
	cookie, err := r.Cookie(sessionName)
	if err != nil {
		return domain.AuthenticatedPrincipal{}, errUnauthorized
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
		return domain.AuthenticatedPrincipal{}, errForbidden
	}
	if !rt.verifyDemoSession(cookie.Value) {
		return domain.AuthenticatedPrincipal{}, errUnauthorized
	}
	return domain.AuthenticatedPrincipal{Principal: demoViewer, Owner: demoViewer.ID}, nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
	hash, ok := bearer(r)
	if !ok {
		writeError(w, r, errUnauthorized)
		return
	}
	if !sameOrigin(r) {
		writeError(w, r, errForbidden)
		return
	}
	s.setSession(w, r, hash)
	writeJSON(w, r, http.StatusOK, AuthMeResponse{Auth: auth})
}

// setSession issues a browser session cookie for the token digest, valid for sessionTTL from now.
func (s *Server) setSession(w http.ResponseWriter, r *http.Request, hash domain.Hash) {
	cookie := browserCookie(r)
	cookie.Expires = s.now().Add(sessionTTL).Truncate(time.Second)
	cookie.MaxAge = int(sessionTTL / time.Second)
	payload := string(hash) + ":" + strconv.FormatInt(cookie.Expires.Unix(), 10)
	cookie.Value = payload + "." + s.signSession(payload)
	http.SetCookie(w, &cookie)
}

// slideSession renews the cookie of a cookie-authenticated request so activity keeps the session alive.
func (s *Server) slideSession(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values("Authorization")) != 0 {
		return
	}
	if cookie, err := r.Cookie(sessionName); err == nil {
		if hash, ok := s.sessionDigest(cookie.Value); ok {
			s.setSession(w, r, hash)
		}
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeError(w, r, errForbidden)
		return
	}
	cookie := browserCookie(r)
	cookie.MaxAge = -1
	cookie.Expires = time.Unix(1, 0).UTC()
	http.SetCookie(w, &cookie)
	w.WriteHeader(http.StatusNoContent)
}

func browserCookie(r *http.Request) http.Cookie {
	origin, _ := url.Parse(r.Header.Get("Origin"))
	secure := r.TLS != nil || (origin != nil && origin.Scheme == "https" && strings.EqualFold(origin.Host, r.Host))
	return http.Cookie{Name: sessionName, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secure}
}

func sameOrigin(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	raw := r.Header.Get("Origin")
	if raw == "" {
		return true
	}
	origin, err := url.Parse(raw)
	return err == nil && strings.EqualFold(origin.Host, r.Host) &&
		(origin.Scheme == "https" || (origin.Scheme == "http" && r.TLS == nil))
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
	members, err := s.cfg.Service.Members(r.Context())
	if err != nil {
		writeError(w, r, err)
		return
	}
	cursor, err := s.cfg.Service.LatestCursor(r.Context())
	if err != nil {
		writeError(w, r, err)
		return
	}
	result := AuthMeResponse{Auth: auth, PublicURL: s.cfg.PublicURL, Cursor: cursor}
	for _, member := range members {
		if member.ID == auth.Owner {
			result.Member = &member
			break
		}
	}
	writeJSON(w, r, http.StatusOK, result)
}
