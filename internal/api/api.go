// Package api implements the single authenticated HTTP API and client shared by local Unix sockets
// and network TCP/HTTP team-mode servers across all SPEC §9.2 token types (SPEC §7, §9.2, §11.1–§11.3, §14).
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// TransportKind selects authentication rules for the same underlying handler stack (SPEC §9.2, §11.1).
type TransportKind string

const (
	// TransportUnix serves a private 0600 Unix socket inside a 0700 home directory; requests without
	// an Authorization header fall back to Config.LocalOwner.
	TransportUnix TransportKind = "unix"
	// TransportHTTP serves a network HTTP/HTTPS listener; every API/node/deadman endpoint requires
	// an authenticated Bearer token or HttpOnly session cookie (never an implicit owner fallback).
	TransportHTTP TransportKind = "http"
)

// HealthStatus is returned by GET /healthz and GET /api/v1/health (SPEC §11.1, §14.2).
// A node up to 0.4.0 takes acceptance targets only from a server that reports is_leader.
type HealthStatus struct {
	AcceptanceTarget bool      `json:"acceptance_target,omitempty"`
	OK               bool      `json:"ok"`
	Mode             string    `json:"mode"`
	IsLeader         bool      `json:"is_leader"`
	ContractVersion  int       `json:"contract_version"`
	AsOf             time.Time `json:"as_of"`
	Build            string    `json:"build"`
}

// AuthMeResponse is returned by GET /api/v1/auth/me for the Web SPA and remote CLI.
type AuthMeResponse struct {
	Auth      domain.AuthenticatedPrincipal `json:"auth"`
	Member    *domain.TeamMember            `json:"member,omitempty"`
	PublicURL string                        `json:"public_url,omitempty"`
	Cursor    int64                         `json:"cursor,omitempty"`
}

// PresignCASRequest asks L0 for a short-lived direct CAS upload URL (SPEC §4.1, §11.3).
type PresignCASRequest struct {
	SHA256 domain.Hash `json:"sha256"`
	Size   int64       `json:"size"`
}

// Config configures the unified HTTP API Server shared by Unix-socket and TCP listeners (SPEC §9.2, §11.1).
type Config struct {
	PortalExtensions []string // server-only NAME=URL registrations in display order
	Service          kernel.Service
	SSELimit         int                // maximum concurrent event streams per credential; zero uses the default
	CAS              cas.Store          // optional CAS backend (local or S3) for presign, verification, and artifact reads
	CASRoot          string             // optional local CAS root fallback for Phase 1–2 receipt verification
	LocalOwner       *domain.Principal  // fallback human principal used ONLY on TransportUnix when no Bearer header is sent
	Outbox           store.OutboxStream // optional live outbox stream driving GET /api/v1/events/stream SSE
	IsLeader         func() bool        // set for servers that share a Postgres ledger: whether this one leads
	PublicURL        string             // optional public/listen HTTP(S) base URL for invite join links
	LocalCommand     http.Handler       // optional legacy /command handler for local CLI socket compatibility
	WebUI            http.Handler       // optional embedded no-build SPA handler mounted at /
	SigningSecret    []byte             // HMAC secret for session cookies and local-CAS HTTP upload URLs
	Clock            domain.Clock
	// Demo serves every request as a read-only viewer over a strictly read-only ledger (SPEC §14.4): every
	// Bearer token and ordinary session cookie is refused (401); node/run routes are never registered; only
	// POST /api/v1/auth/demo issues a short-lived viewer session, optionally gated by Turnstile.
	Demo     bool
	DemoAsOf time.Time // Ledger time for demo health. Session expiry and rate limits still use Clock.
	// TurnstileSiteKey, when set, is published by GET /api/v1/auth/demo/config for the web UI to render the
	// Turnstile widget. POST /api/v1/auth/demo then requires a verified token (TurnstileVerify).
	TurnstileSiteKey string
	// TurnstileVerify verifies a Cloudflare Turnstile token server-side; required (and called) only when
	// TurnstileSiteKey is set. Injectable so tests never call the real siteverify endpoint.
	TurnstileVerify TurnstileVerifier
}

// TurnstileVerifier reports whether a Cloudflare Turnstile response token is genuine for remoteIP (SPEC §14.4).
type TurnstileVerifier func(ctx context.Context, token, remoteIP string) (bool, error)

// ClientConfig configures the unified HTTP client over either a remote URL or a local Unix socket (SPEC §9.2, §11.1).
type ClientConfig struct {
	L3Session  string       // Optional session file contents, sent only on writes.
	BaseURL    string       // e.g. "https://fleet.example.com" or "http://127.0.0.1:8080"
	UnixSocket string       // optional Unix socket path used when BaseURL is empty
	Token      string       // Bearer token sent strictly in Authorization header (SPEC §9.2, K5)
	HTTPClient *http.Client // optional custom HTTP client / TLS transport
}

// TokenHash computes the canonical lowercase hexadecimal SHA-256 digest stored in the ledger (SPEC §1.3 K5, §9.2).
func TokenHash(raw string) domain.Hash {
	sum := sha256.Sum256([]byte(raw))
	return domain.Hash(hex.EncodeToString(sum[:]))
}

// GenerateToken mints a random 256-bit secret token and its SHA-256 ledger digest client-side (SPEC §1.3 K5, §9.2).
func GenerateToken() (raw string, digest domain.Hash, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generate token: %w", err)
	}
	raw = hex.EncodeToString(buf)
	return raw, TokenHash(raw), nil
}
