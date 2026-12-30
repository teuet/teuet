package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"github.com/teuet/teuet/internal/work"
)

// demoWriteRoutes is a representative sample of every write route family a running server
// exposes (SPEC §9.2): human/planner writes, run/node fleet routes (absent entirely in demo
// mode, so a POST here must 404, never 200), and the legacy node RPC namespace.
var demoWriteRoutes = []string{
	"/api/v1/objectives", "/api/v1/key-results", "/api/v1/dossiers", "/api/v1/verdicts",
	"/api/v1/asks", "/api/v1/tokens", "/api/v1/members/profile", "/api/v1/grants",
	"/node/heartbeat", "/node/pull-lease", "/node/receipt", "/deadman/alert",
}

// TestDemoModeNeverWritesTheLedger pins requirement 1 (SPEC §14.4): `teuet serve --demo` opens
// the ledger strictly read-only and never registers a node/run route. It seeds a real ledger file
// with an objective, a key result and a dossier, starts demoServe over it, exercises every GET
// view route, the SSE stream, and a POST to every write route above, then asserts the ledger
// file's bytes never changed and every write attempt was refused.
func TestDemoModeNeverWritesTheLedger(t *testing.T) {
	requireTestServer(t)
	home := t.TempDir()
	if err := initialize(t.Context(), home, testActor.ID, store.OpenSQLite); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ledgerName)

	seedDB, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ids := localIDs{testActor.ID}
	seedSvc := kernel.New(seedDB, fixedClock{}, ids, kernel.Config{}, steer.New(ids), work.New(ids))
	obj, err := seedSvc.CreateObjective(t.Context(), testActor, "Objective", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := seedSvc.CreateKeyResult(t.Context(), testActor, obj.ID, "Key result")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seedSvc.CreateDossier(t.Context(), testActor, domain.DossierDraft{
		KRID: kr.ID, Owner: testActor.ID, Intent: domain.IntentDraft{Goal: "Demo dossier goal"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 {
		t.Fatal("seed ledger is empty; test would vacuously pass")
	}

	base, stop := startDemo(t, home)
	client := &http.Client{Timeout: testcmd.WaitTimeout}
	// Every read-only view route, plus the SSE stream, must be reachable without any credential.
	for _, route := range []string{
		"/api/v1/health", "/api/v1/views/now", "/api/v1/views/goals", "/api/v1/views/board",
		"/api/v1/views/evolution", "/api/v1/views/team", "/api/v1/views/efficiency", "/api/v1/audit",
		"/healthz",
	} {
		res, err := client.Get(base + route)
		if err != nil {
			t.Fatalf("GET %s: %v", route, err)
		}
		res.Body.Close()
		if res.StatusCode >= 500 {
			t.Errorf("GET %s: unexpected %d", route, res.StatusCode)
		}
	}
	if res, err := client.Get(base + "/api/v1/events/stream"); err != nil {
		t.Fatalf("GET events/stream: %v", err)
	} else {
		res.Body.Close()
	}

	// Every write route must refuse, whether or not it even exists in demo mode's mux.
	for _, route := range demoWriteRoutes {
		res, err := client.Post(base+route, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("POST %s: %v", route, err)
		}
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			t.Errorf("POST %s: got 200, want a refusal", route)
		}
	}

	// A real Bearer token is refused outright in demo mode (requirement 1): it is never looked
	// up against the read-only ledger, let alone honored.
	req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer any-token-whatsoever")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /auth/me with a Bearer token: got %d, want 401", res.StatusCode)
	}

	stop()
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("demo mode changed the ledger file's bytes")
	}
}

func startDemo(t *testing.T, home string) (string, func()) {
	t.Helper()
	cfg, err := parseWatchArgs("serve", []string{"--demo", "--listen", "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	addrCh := make(chan string, 1)
	deps := defaultWatchDeps()
	deps.listen = func(network, address string) (net.Listener, error) {
		l, err := net.Listen(network, address)
		if err == nil {
			addrCh <- l.Addr().String()
		}
		return l, err
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- demoServe(ctx, home, cfg, io.Discard, deps) }()

	var addr string
	select {
	case err := <-done:
		t.Fatalf("demoServe exited at startup: %v", err)
	case addr = <-addrCh:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("demoServe did not start")
	}

	return "http://" + addr, func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("demoServe: %v", err)
		}
	}
}

func TestDemoViewsUseSnapshotClock(t *testing.T) {
	requireTestServer(t)
	ctx, home := t.Context(), t.TempDir()
	path := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(path, os.O_CREATE|os.O_RDWR); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	at := domain.UTC(time.Now().Add(-30 * time.Minute))
	clock, ids := &stubClock{at.Add(-time.Hour)}, localIDs{testActor.ID}
	service := func(c domain.Clock) kernel.Service {
		return kernel.New(db, c, ids, kernel.Config{}, nil, nil)
	}
	seed := service(clock)
	node, err := seed.RegisterNode(ctx, testActor, kernel.RegisterNodeRequest{TokenHash: api.TokenHash("demo-node")})
	if err != nil {
		t.Fatal(err)
	}
	clock.at = at
	if _, err := seed.Heartbeat(ctx, domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, kernel.HeartbeatRequest{NodeID: node.ID}); err != nil {
		t.Fatal(err)
	}

	check := func(base string, online bool) {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		httpClient := &http.Client{Jar: jar, Timeout: testcmd.WaitTimeout}
		if online {
			res, err := httpClient.Post(base+"/api/v1/auth/demo", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
		}
		client, err := api.NewClient(api.ClientConfig{BaseURL: base, HTTPClient: httpClient})
		if err != nil {
			t.Fatal(err)
		}
		view, err := client.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if view.Nodes.Value == nil || len(*view.Nodes.Value) != 1 {
			t.Fatalf("nodes: %+v", view.Nodes)
		}
		got := (*view.Nodes.Value)[0]
		if got.Healthy != online || got.LastHeartbeat.Stale == online {
			t.Errorf("healthy=%v stale=%v, want online=%v", got.Healthy, got.LastHeartbeat.Stale, online)
		}
		if online {
			health, err := client.Health(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !view.AsOf.Equal(at) || !health.AsOf.Equal(at) {
				t.Errorf("fleet as_of=%v health as_of=%v, want %v", view.AsOf, health.AsOf, at)
			}
		}
	}
	server, err := api.NewServer(api.Config{Service: service(wallClock{}), LocalOwner: &testActor})
	if err != nil {
		t.Fatal(err)
	}
	normal := httptest.NewServer(server.Handler(api.TransportUnix))
	check(normal.URL, false)
	normal.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	base, stop := startDemo(t, home)
	defer stop()
	check(base, true)
}
