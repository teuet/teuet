package api

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/webui"
)

// Server exposes the unified L0 HTTP API, node RPC endpoints, SSE event stream, CAS presign/object routes,
// and embedded Web SPA over one shared handler stack (SPEC §9.2, §11.1–§11.3, §14).
type Server struct {
	extensions  portalExtensions
	cfg         Config
	sessionKey  []byte
	demoLimiter demoLimiter
	filter      viewerFilter
	streamMu    sync.Mutex
	streams     map[streamCaller]map[context.Context]context.CancelFunc
}

// NewServer constructs a unified L0 API server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Service == nil {
		return nil, fmt.Errorf("API requires a kernel service")
	}
	if cfg.SSELimit < 0 {
		return nil, fmt.Errorf("SSE limit must be positive")
	}
	if cfg.SSELimit == 0 {
		cfg.SSELimit = DefaultSSELimit
	}
	if cfg.LocalOwner != nil {
		owner := *cfg.LocalOwner
		if owner.Kind != domain.PrincipalHuman || owner.ID == "" {
			return nil, fmt.Errorf("local owner must be a human principal with an ID")
		}
		cfg.LocalOwner = &owner
	}
	cfg.SigningSecret = append([]byte(nil), cfg.SigningSecret...)
	sessionKey := cfg.SigningSecret
	if len(sessionKey) == 0 {
		sessionKey = make([]byte, 32)
		if _, err := rand.Read(sessionKey); err != nil {
			return nil, fmt.Errorf("generate API session signing key: %w", err)
		}
	}
	if cfg.Demo && cfg.TurnstileSiteKey != "" && cfg.WebUI != nil {
		cfg.WebUI = webui.WithTurnstileCSP(cfg.WebUI)
	}
	s := &Server{cfg: cfg, sessionKey: sessionKey, streams: make(map[streamCaller]map[context.Context]context.CancelFunc)}
	if !cfg.Demo {
		extensions, err := parsePortalExtensions(cfg.PortalExtensions)
		if err != nil {
			return nil, err
		}
		s.extensions = extensions
	}
	if cfg.Demo {
		filter, err := demoFilter(cfg.Service)
		if err != nil {
			return nil, fmt.Errorf("load demo member aliases: %w", err)
		}
		s.filter = filter
	}
	return s, nil
}

// Handler returns an http.Handler configured for the given transport (TransportUnix or TransportHTTP).
func (s *Server) Handler(transport TransportKind) http.Handler {
	return s.routes(transport).serve()
}

// routes builds and registers the mux for the given transport. It is split out from Handler so
// the security baseline test can walk every registered pattern (registered field) directly.
func (s *Server) routes(transport TransportKind) router {
	routes := router{Server: s, mux: http.NewServeMux(), transport: transport, registered: &[]routeRecord{}}
	routes.open("GET /healthz", s.health)
	if transport == TransportHTTP && !s.cfg.Demo {
		routes.handle("GET /x/", human, s.extension)
		routes.handle("POST /x/", human, s.extension)
		routes.handle("PUT /x/", human, s.extension)
		routes.handle("PATCH /x/", human, s.extension)
		routes.handle("DELETE /x/", human, s.extension)
	}
	routes.handle("GET /api/v1/health", authenticated|demo, func(w http.ResponseWriter, r *http.Request, _ domain.AuthenticatedPrincipal) {
		s.health(w, r)
	})
	routes.handle("GET /api/v1/auth/me", viewerReads, s.me)
	routes.handle("POST /api/v1/auth/session", human|demo, s.login)
	routes.open("DELETE /api/v1/auth/session", s.logout)
	// demo/config answers on every server (200 with demo=false outside demo mode), so a
	// signed-out load never logs a 404; only demo entry itself is demo-only.
	routes.open("GET /api/v1/auth/demo/config", s.demoConfig)
	if s.cfg.Demo {
		routes.open("POST /api/v1/auth/demo", s.demoEntry)
	}

	routes.reads()
	routes.writes()
	routes.l3Switch()
	if !s.cfg.Demo {
		// Demo mode never has a real node or run connecting to it (SPEC §14.4): these routes are
		// simply absent rather than merely denied, so there is nothing here for a probe to find.
		routes.fleet()
	}
	routes.open("PUT /api/v1/cas/objects/{sha256}", s.casObject)
	routes.open("GET /api/v1/cas/objects/{sha256}", s.casObject)
	if transport == TransportUnix && s.cfg.LocalCommand != nil && s.cfg.LocalOwner != nil {
		routes.handle("POST /command", human, func(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
			if auth.Principal != *s.cfg.LocalOwner {
				writeError(w, r, errForbidden)
				return
			}
			s.cfg.LocalCommand.ServeHTTP(w, r)
		})
	}
	routes.mcpTools()
	return routes
}

func (routes router) serve() http.Handler {
	s := routes.Server
	mux := compressViews(routes.mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		root, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch root {
		case "api", "node", "deadman", "command", "healthz", "x":
			w.Header().Set("Cache-Control", "no-store")
			mux.ServeHTTP(w, r)
		default:
			if s.cfg.WebUI != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				if routes.transport == TransportHTTP && len(s.extensions.names) > 0 {
					r = webui.WithExtensions(r)
				}
				s.cfg.WebUI.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		}
	})
}

// compressViews gzips a GET /api/v1/views/* response when the client says it accepts gzip (W70
// requirement 4): these read views are what the webui portal polls, board by far the largest of
// them, and none streams, so wrapping the writer here needs no Flush forwarding.
func compressViews(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/api/v1/views/") ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, gz: gz}, r)
	})
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz *gzip.Writer
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) { return g.gz.Write(p) }

func (s *Server) now() time.Time {
	if s.cfg.Clock != nil {
		return s.cfg.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	mode, leads, asOf := "solo", !s.cfg.Demo, s.now()
	if s.cfg.IsLeader != nil {
		mode, leads = "team", s.cfg.IsLeader()
	}
	if s.cfg.Demo {
		mode, asOf = "demo", s.cfg.DemoAsOf
	}
	writeJSON(w, r, http.StatusOK, HealthStatus{
		OK: true, Mode: mode, IsLeader: leads,
		AcceptanceTarget: !s.cfg.Demo,
		ContractVersion:  domain.ReadContractVersion, AsOf: asOf, Build: webui.AssetsVersion(),
	})
}
