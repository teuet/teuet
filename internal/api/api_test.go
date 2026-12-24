package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/teuet/teuet/internal/webui"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

const (
	ownerID   = domain.ID("owner")
	dossierID = domain.ID("dossier-1")
	runID     = domain.ID("run-1")
	nodeID    = domain.ID("node-1")
)

var testTime = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

type testClock func() time.Time

func (c testClock) Now() time.Time { return c() }

type testIDs func() domain.ID

func (ids testIDs) NewID() domain.ID { return ids() }

func ptr[T any](value T) *T { return &value }

type testKernel struct {
	kernel.Service
	auth   map[domain.Hash]domain.AuthenticatedPrincipal
	mu     sync.Mutex
	rev    domain.Revision
	events []domain.AuditRow
}

func newTestKernel() *testKernel {
	principal := func(id domain.ID, kind domain.PrincipalKind) domain.AuthenticatedPrincipal {
		return domain.AuthenticatedPrincipal{Principal: domain.Principal{ID: id, Kind: kind}, Owner: ownerID}
	}
	headlessAuth := principal("headless", domain.PrincipalL3)
	headlessAuth.Scope.HeadlessL3 = true
	runAuth := principal(runID, domain.PrincipalRun)
	runAuth.Scope = domain.TokenScope{RunID: ptr(runID), DossierID: ptr(dossierID), LeaseEpoch: ptr(int64(4))}
	inviteAuth := principal("invite:one", domain.PrincipalHuman)
	inviteAuth.Scope.InviteOnly = true
	inviteAuth.TokenID = "invite:one"
	return &testKernel{
		rev: 1,
		auth: map[domain.Hash]domain.AuthenticatedPrincipal{
			TokenHash("human-secret"):    principal(ownerID, domain.PrincipalHuman),
			TokenHash("l3-secret"):       principal("l3-1", domain.PrincipalL3),
			TokenHash("l3-other"):        principal("l3-2", domain.PrincipalL3),
			TokenHash("headless-secret"): headlessAuth,
			TokenHash("run-secret"):      runAuth,
			TokenHash("node-secret"):     principal(nodeID, domain.PrincipalNode),
			TokenHash("invite-secret"):   inviteAuth,
			TokenHash("viewer-secret"):   principal("viewer-1", domain.PrincipalViewer),
		},
	}
}

func (f *testKernel) AuthenticateToken(_ context.Context, hash domain.Hash) (domain.AuthenticatedPrincipal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth, ok := f.auth[hash]
	if !ok {
		return auth, kernel.ErrForbidden
	}
	return auth, nil
}

func (f *testKernel) Outbox(context.Context, int64, int) ([]domain.OutboxRow, error) {
	return nil, nil
}

func (f *testKernel) Tokens(context.Context, *domain.ID) ([]domain.PrincipalToken, error) {
	return nil, nil
}

func (f *testKernel) Members(context.Context) ([]domain.TeamMember, error) {
	return []domain.TeamMember{{ID: ownerID, Timezone: "UTC"}}, nil
}

func (f *testKernel) KnownShow(context.Context) (domain.KnownPage, error) {
	return domain.KnownPage{Entries: []domain.KnownEntry{}, MaxBytes: domain.KnownMaxBytes}, nil
}

func (f *testKernel) Recall(context.Context, []string, int) (string, error) { return "", nil }

func (f *testKernel) KnownHistory(context.Context) ([]domain.KnownVersion, error) {
	return []domain.KnownVersion{}, nil
}

func (f *testKernel) Now(context.Context) (domain.NowView, error) {
	return domain.NowView{ContractVersion: domain.ReadContractVersion, AsOf: testTime}, nil
}

func (f *testKernel) DossierView(_ context.Context, id domain.ID) (domain.DossierView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return domain.DossierView{ContractVersion: domain.ReadContractVersion, Dossier: domain.Dossier{ID: id, Rev: f.rev}}, nil
}

func (f *testKernel) RecordItemRead(context.Context, domain.Principal, domain.ID) error { return nil }

func (f *testKernel) ExternalSnapshot(context.Context, kernel.SnapshotRequest) (domain.ExternalSnapshot, error) {
	return domain.ExternalSnapshot{SnapshotVersion: domain.SnapshotVersion}, nil
}

func (f *testKernel) AnswerAsk(_ context.Context, actor domain.Principal, req kernel.AskAnswer) (domain.Ask, error) {
	if actor.Kind == domain.PrincipalL3 && req.Option != "rerun_check" {
		return domain.Ask{}, kernel.ErrForbidden
	}
	if actor.Kind == domain.PrincipalL3 {
		return domain.Ask{ID: req.AskID}, nil
	}
	if actor.Kind != domain.PrincipalHuman || req.Option != "yes" {
		return domain.Ask{}, kernel.ErrInvalid
	}
	return domain.Ask{ID: req.AskID}, nil
}

func (f *testKernel) OpenAsk(_ context.Context, _ domain.Principal, req kernel.AskRequest) (domain.Ask, error) {
	return domain.Ask{DossierIDs: req.DossierIDs}, nil
}

func (f *testKernel) RecordVerdict(_ context.Context, actor domain.Principal, req kernel.VerdictRequest) (domain.Verdict, error) {
	return domain.Verdict{DossierID: req.DossierID, Principal: actor, Provenance: req.Provenance}, nil
}

func (f *testKernel) Join(_ context.Context, actor domain.Principal, req kernel.JoinRequest) (kernel.JoinResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if actor.ID == "invite:one" {
		if _, active := f.auth[TokenHash("invite-secret")]; !active {
			return kernel.JoinResult{}, kernel.ErrForbidden
		}
		delete(f.auth, TokenHash("invite-secret"))
	}
	return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}}, nil
}

func (f *testKernel) PullLease(_ context.Context, actor domain.Principal, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	if actor.ID != req.NodeID || actor.Kind != domain.PrincipalNode {
		return kernel.PullLeaseResult{}, kernel.ErrInvalid
	}
	return kernel.PullLeaseResult{
		Leased: true, Run: &domain.Run{ID: runID, DossierID: ptr(dossierID), NodeID: req.NodeID, LeaseEpoch: 4, PoolID: "pool-1"},
		PathClaims: []domain.PathClaim{{RepoID: "repo-1", RunID: runID, Paths: []string{"file.txt"}}},
		LeaseNonce: "fixture-nonce", RepoIDs: []domain.ID{"repo-1"}, BaseRefs: map[domain.ID]string{"repo-1": "main"},
	}, nil
}

func (f *testKernel) RecordReceipt(_ context.Context, actor domain.Principal, req kernel.RunReceipt) (domain.Run, error) {
	if actor.Kind == domain.PrincipalNode && req.RunID != runID {
		return domain.Run{}, kernel.ErrForbidden
	}
	return domain.Run{ID: req.RunID, LeaseEpoch: req.LeaseEpoch}, nil
}

func (f *testKernel) ApplySteer(_ context.Context, actor domain.Principal, req steer.Request) (steer.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Scope == domain.SteerInfo {
		return steer.Result{Outcome: steer.Applied, CurrentRev: f.rev}, nil
	}
	if req.BaseRev == nil || req.DossierID != dossierID {
		return steer.Result{}, kernel.ErrInvalid
	}
	if *req.BaseRev != f.rev {
		return steer.Result{Outcome: steer.Stale, CurrentRev: f.rev, Delta: append([]domain.AuditRow(nil), f.events...)}, nil
	}
	if req.Scope == domain.SteerApproach {
		return steer.Result{Outcome: steer.RateLimited, CurrentRev: f.rev}, nil
	}
	f.rev++
	f.events = append(f.events, domain.AuditRow{EventID: "steer-applied", Actor: actor, DossierRev: ptr(f.rev)})
	return steer.Result{Outcome: steer.Applied, CurrentRev: f.rev}, nil
}

func newTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	if cfg.Clock == nil {
		cfg.Clock = testClock(func() time.Time { return testTime })
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func newTestClient(t *testing.T, address, token string) *Client {
	t.Helper()
	client, err := NewClient(ClientConfig{BaseURL: address, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.http.CloseIdleConnections)
	return client
}

func hit(handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func TestPullLeaseAcrossVersions(t *testing.T) {
	t.Run("old node", func(t *testing.T) {
		handler := newTestServer(t, Config{Service: newTestKernel()}).Handler(TransportHTTP)
		w := hit(handler, "POST", "/node/pull-lease", "node-secret", `{"NodeID":"node-1"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("pull lease returned HTTP %d: %s", w.Code, w.Body)
		}
		var envelope rpcEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		// M3 used the Go field names and decoded with encoding/json.
		var legacy struct {
			Leased bool
			Run    struct {
				ID, DossierID, NodeID, PoolID domain.ID
				LeaseEpoch                    int64
			}
			PathClaims []struct{ RepoID, RunID domain.ID }
		}
		if err := json.Unmarshal(envelope.Result, &legacy); err != nil {
			t.Fatal(err)
		}
		if !legacy.Leased || legacy.Run.ID != runID || legacy.Run.LeaseEpoch != 4 || legacy.Run.NodeID != nodeID ||
			legacy.Run.DossierID != dossierID || legacy.Run.PoolID != "pool-1" {
			t.Fatalf("M3 node decoded unusable lease: %+v", legacy.Run)
		}
		if len(legacy.PathClaims) != 1 || legacy.PathClaims[0].RepoID != "repo-1" || legacy.PathClaims[0].RunID != runID {
			t.Fatalf("M3 node decoded unusable path claims: %+v", legacy.PathClaims)
		}
		var current kernel.PullLeaseResult
		if err := json.Unmarshal(envelope.Result, &current); err != nil {
			t.Fatal(err)
		}
		if current.Run.LeaseEpoch != 4 || *current.Run.DossierID != dossierID || current.PathClaims[0].RepoID != "repo-1" ||
			current.LeaseNonce != "fixture-nonce" || len(current.RepoIDs) != 1 || current.BaseRefs["repo-1"] != "main" {
			t.Fatalf("current node decoded unusable lease: %+v", current)
		}
	})

	t.Run("old watcher", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /node/pull-lease", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"result":{"Leased":true,"Run":{"ID":"run-1","DossierID":"dossier-1","NodeID":"node-1","LeaseEpoch":4,"PoolID":"pool-1"},"PathClaims":[{"RepoID":"repo-1","RunID":"run-1","Paths":["file.txt"]}]}}`)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		client := newTestClient(t, srv.URL, "node-secret")
		pull, err := client.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: nodeID})
		if err != nil {
			t.Fatal(err)
		}
		if !pull.Leased || pull.Run == nil || pull.Run.ID != runID || pull.Run.LeaseEpoch != 4 ||
			pull.Run.DossierID == nil || *pull.Run.DossierID != dossierID || pull.Run.PoolID != "pool-1" ||
			len(pull.PathClaims) != 1 || pull.PathClaims[0].RepoID != "repo-1" {
			t.Fatalf("decoded unusable M3 lease: %+v (run %+v)", pull, pull.Run)
		}
	})
}

func TestCredentialMatrix(t *testing.T) {
	handler := newTestServer(t, Config{Service: newTestKernel(), WebUI: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "web")
	})}).Handler(TransportHTTP)
	for _, test := range []struct {
		name, token, method, path, body string
		status                          int
	}{
		{"liveness", "", "GET", "/healthz", "", 200},
		{"static assets", "", "GET", "/assets/app.js", "", 200},
		{"network legacy command", "human-secret", "POST", "/command", "{}", 404},
		{"unknown API route", "human-secret", "GET", "/api/v1/missing", "", 404},
		{"anonymous health", "", "GET", "/api/v1/health", "", 401},
		{"unknown token", "nope", "GET", "/api/v1/views/now", "", 401},
		{"node cannot read views", "node-secret", "GET", "/api/v1/views/now", "", 403},
		{"l3 reads", "l3-secret", "GET", "/api/v1/views/now", "", 200},
		{"headless reads", "headless-secret", "GET", "/api/v1/views/now", "", 200},
		{"l3 records what it read", "l3-secret", "POST", "/api/v1/dossiers/dossier-1/read", "{}", 200},
		{"L0 checks the session of a human read", "human-secret", "POST", "/api/v1/dossiers/dossier-1/read", "{}", 200},
		{"node read is refused", "node-secret", "POST", "/api/v1/dossiers/dossier-1/read", "{}", 403},
		{"human snapshot", "human-secret", "GET", "/api/v1/snapshot", "", 200},
		{"l3 snapshot", "l3-secret", "GET", "/api/v1/snapshot", "", 403},
		{"invite withheld from API", "invite-secret", "GET", "/api/v1/auth/me", "", 403},
		{"invite bound to member", "invite-secret", "POST", "/api/v1/join", `{"member_id":"other"}`, 403},
		{"headless cannot create KR", "headless-secret", "POST", "/api/v1/key-results", "{}", 403},
		{"headless appends", "headless-secret", "POST", "/api/v1/dossiers/dossier-1/steer", `{"kind":"append_only","scope":"info"}`, 200},
		{"headless cannot cancel", "headless-secret", "POST", "/api/v1/dossiers/dossier-1/steer", `{"scope":"cancel"}`, 403},
		{"headless cannot relay verdict", "headless-secret", "POST", "/api/v1/verdicts", `{"provenance":"human-relayed"}`, 403},
		{"l3 cannot write a human verdict", "l3-secret", "POST", "/api/v1/verdicts", `{"provenance":"human"}`, 403},
		{"l3 can relay verdict", "l3-secret", "POST", "/api/v1/verdicts", `{"provenance":"human-relayed"}`, 200},
		{"l3 cannot answer Ask", "l3-secret", "POST", "/api/v1/asks/one/answer", `{"option":"yes"}`, 403},
		{"l3 can rerun a check", "l3-secret", "POST", "/api/v1/asks/one/answer", `{"option":"rerun_check"}`, 200},
		{"path binds omitted ID", "human-secret", "POST", "/api/v1/asks/one/answer", `{"option":"yes"}`, 200},
		{"path ID mismatch", "human-secret", "POST", "/api/v1/asks/one/answer", `{"ask_id":"two","option":"yes"}`, 400},
		{"duplicate JSON aliases rejected", "human-secret", "POST", "/api/v1/asks/one/answer", `{"AskID":"one","ask_id":"one","option":"yes"}`, 400},
		{"unknown JSON rejected", "human-secret", "POST", "/api/v1/asks/one/answer", `{"option":"yes","actor":"owner"}`, 400},
		{"trailing JSON rejected", "human-secret", "POST", "/api/v1/asks/one/answer", `{"option":"yes"}{}`, 400},
		{"run cannot list durable events", "run-secret", "GET", "/api/v1/events", "", 403},
		{"run cannot pull leases", "run-secret", "POST", "/node/pull-lease", "{}", 403},
		{"run own Ask", "run-secret", "POST", "/api/v1/asks", `{"dossier_ids":["dossier-1"]}`, 200},
		{"run out of scope Ask", "run-secret", "POST", "/api/v1/asks", `{"dossier_ids":["dossier-1","dossier-2"]}`, 403},
		{"run own verdict", "run-secret", "POST", "/api/v1/verdicts", `{"dossier_id":"dossier-1","provenance":"agent"}`, 200},
		{"run out of scope verdict", "run-secret", "POST", "/api/v1/verdicts", `{"dossier_id":"dossier-2","provenance":"agent"}`, 403},
		{"run own receipt", "run-secret", "POST", "/node/receipt", `{"run_id":"run-1","lease_epoch":4}`, 200},
		{"run out of scope receipt", "run-secret", "POST", "/node/receipt", `{"run_id":"run-2","lease_epoch":4}`, 403},
		{"run out of scope epoch", "run-secret", "POST", "/node/receipt", `{"run_id":"run-1","lease_epoch":5}`, 409},
		{"node inferred from credential", "node-secret", "POST", "/node/pull-lease", "{}", 200},
		{"node cannot impersonate", "node-secret", "POST", "/node/pull-lease", `{"node_id":"node-2"}`, 403},
		{"node cannot submit foreign run", "node-secret", "POST", "/node/receipt", `{"run_id":"run-2","lease_epoch":4}`, 403},
		{"human cannot call node RPC", "human-secret", "POST", "/node/pull-lease", "{}", 403},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := hit(handler, test.method, test.path, test.token, test.body)
			if res.Code != test.status {
				t.Fatalf("HTTP %d, want %d: %s", res.Code, test.status, res.Body)
			}
		})
	}
}

func TestUnixOwnerAndLegacyRPC(t *testing.T) {
	s := newTestServer(t, Config{
		Service: newTestKernel(), LocalOwner: &domain.Principal{ID: ownerID, Kind: domain.PrincipalHuman},
		LocalCommand: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
	})
	handler := s.Handler(TransportUnix)
	if res := hit(handler, "POST", "/command", "", "{}"); res.Code != http.StatusNoContent {
		t.Fatalf("legacy Unix handler returned %d: %s", res.Code, res.Body)
	}
	if res := hit(handler, "GET", "/api/v1/views/now", "wrong", ""); res.Code != http.StatusUnauthorized {
		t.Fatalf("bad credential used Unix owner fallback: %d", res.Code)
	}
	// Use a short path because Unix socket names have a platform length limit.
	path := t.TempDir() + "/a.sock"
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: handler}
	t.Cleanup(func() { _ = httpServer.Close() })
	go func() { _ = httpServer.Serve(listener) }()

	client, err := NewClient(ClientConfig{UnixSocket: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.http.CloseIdleConnections)
	me, err := client.Me(t.Context())
	if err != nil || me.Auth.Principal.ID != ownerID {
		t.Fatalf("Unix owner = %+v, %v", me, err)
	}
	cfg := ClientConfig{UnixSocket: path, Token: "node-secret"}
	fleet, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fleet.http.CloseIdleConnections)
	lease, err := fleet.PullLease(t.Context(), kernel.PullLeaseRequest{})
	if err != nil || !lease.Leased || lease.Run == nil || lease.Run.NodeID != nodeID {
		t.Fatalf("Unix lease = %+v, %v", lease, err)
	}
	_, err = fleet.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: "other"})
	if !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("foreign node error = %v", err)
	}
}

func TestSessionAndInvite(t *testing.T) {
	f := newTestKernel()
	s := newTestServer(t, Config{Service: f, SigningSecret: []byte("test-session-key")})
	server := httptest.NewTLSServer(s.Handler(TransportHTTP))
	t.Cleanup(server.Close)
	browser := server.Client()
	browser.Jar, _ = cookiejar.New(nil)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/auth/session", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer human-secret")
	res, err := browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	cookies := res.Cookies()
	if res.StatusCode != http.StatusOK || len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure ||
		cookies[0].SameSite != http.SameSiteStrictMode || strings.Contains(cookies[0].Value, "human-secret") {
		t.Fatalf("unexpected session response: %d, %v", res.StatusCode, cookies)
	}
	// #8': a token placed in the body instead of the header must hint where it belongs.
	bodyReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/auth/session",
		strings.NewReader(`{"token":"human-secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	bodyRes, err := browser.Do(bodyReq)
	if err != nil {
		t.Fatal(err)
	}
	defer bodyRes.Body.Close()
	bodyOut, err := io.ReadAll(bodyRes.Body)
	if err != nil {
		t.Fatal(err)
	}
	if bodyRes.StatusCode != http.StatusUnauthorized || !strings.Contains(string(bodyOut), "Authorization: Bearer") {
		t.Fatalf("token-in-body session request = %d %q, want 401 hinting Authorization: Bearer", bodyRes.StatusCode, bodyOut)
	}

	cookie := cookies[0]
	copyServer := newTestServer(t, Config{Service: f, SigningSecret: []byte("test-session-key")})
	handler := copyServer.Handler(TransportHTTP)
	for _, test := range []struct {
		name, method, path, origin, value string
		status                            int
	}{
		{"shared key across servers", "GET", "/api/v1/auth/me", "", cookie.Value, 200},
		{"cookie session reads health", "GET", "/api/v1/health", "", cookie.Value, 200},
		{"cookie session reads views", "GET", "/api/v1/views/now", "", cookie.Value, 200},
		{"tampered session", "GET", "/api/v1/auth/me", "", cookie.Value + "x", 401},
		{"cross-origin write", "POST", "/api/v1/asks/q/answer", "https://different.invalid", cookie.Value, 403},
		{"same-origin write", "POST", "/api/v1/asks/q/answer", "https://example.com", cookie.Value, 200},
		{"logout", "DELETE", "/api/v1/auth/session", "", cookie.Value, 204},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, "https://example.com"+test.path, strings.NewReader(`{"option":"yes"}`))
			request.Header.Set("Origin", test.origin)
			request.AddCookie(&http.Cookie{Name: cookie.Name, Value: test.value})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, request)
			if w.Code != test.status {
				t.Fatalf("HTTP %d, want %d: %s", w.Code, test.status, w.Body)
			}
			if test.method == "DELETE" && w.Result().Cookies()[0].MaxAge >= 0 {
				t.Fatal("logout did not clear the cookie")
			}
		})
	}

	expired := newTestServer(t, Config{
		Service: f, SigningSecret: []byte("test-session-key"),
		Clock: testClock(func() time.Time { return testTime.Add(sessionTTL) }),
	}).Handler(TransportHTTP)
	expiredRequest := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	expiredRequest.AddCookie(cookie)
	expiredResponse := httptest.NewRecorder()
	expired.ServeHTTP(expiredResponse, expiredRequest)
	if expiredResponse.Code != http.StatusUnauthorized {
		t.Fatalf("expired session returned HTTP %d", expiredResponse.Code)
	}

	// Sliding expiry: an authenticated cookie request renews the cookie from the current time.
	later := testTime.Add(sessionTTL / 2)
	sliding := newTestServer(t, Config{
		Service: f, SigningSecret: []byte("test-session-key"),
		Clock: testClock(func() time.Time { return later }),
	}).Handler(TransportHTTP)
	slideRequest := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	slideRequest.AddCookie(cookie)
	slideResponse := httptest.NewRecorder()
	sliding.ServeHTTP(slideResponse, slideRequest)
	renewed := slideResponse.Result().Cookies()
	if slideResponse.Code != http.StatusOK || len(renewed) != 1 ||
		!renewed[0].Expires.Equal(later.Add(sessionTTL).Truncate(time.Second)) || !renewed[0].Expires.After(cookie.Expires) {
		t.Fatalf("session not renewed: HTTP %d, cookies %v", slideResponse.Code, renewed)
	}

	f.mu.Lock()
	delete(f.auth, TokenHash("human-secret"))
	f.mu.Unlock()
	request := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	request.AddCookie(cookie)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session returned HTTP %d", w.Code)
	}

	join := `{"member_id":"owner"}`
	if w := hit(handler, "POST", "/api/v1/join", "invite-secret", join); w.Code != 200 {
		t.Fatalf("invite join: %d %s", w.Code, w.Body)
	}
	if w := hit(handler, "POST", "/api/v1/join", "invite-secret", join); w.Code != 401 {
		t.Fatalf("invite replay: %d %s", w.Code, w.Body)
	}
}

// TestCookieSessionReadsEventStream guards against the cookie auth path (internal/api/auth.go)
// drifting from the bearer path: a browser session cookie must open the SSE stream exactly
// like a Bearer token does, through the same AuthenticateToken + role(auth) check (SPEC §11.2).
func TestCookieSessionReadsEventStream(t *testing.T) {
	f := newTestKernel()
	server := httptest.NewTLSServer(newTestServer(t, Config{Service: f, SigningSecret: []byte("test-session-key")}).Handler(TransportHTTP))
	t.Cleanup(server.Close)
	browser := server.Client()
	browser.Jar, _ = cookiejar.New(nil)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/auth/session", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer human-secret")
	res, err := browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d", res.StatusCode)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	streamReq, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	streamRes, err := browser.Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	defer streamRes.Body.Close()
	if streamRes.StatusCode != http.StatusOK {
		t.Fatalf("cookie-authenticated event stream status = %d, want 200", streamRes.StatusCode)
	}
	line, err := bufio.NewReader(streamRes.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, ": connected") {
		t.Fatalf("event stream first line = %q, %v", line, err)
	}
}

func TestSteerConflictRoundTrip(t *testing.T) {
	f := newTestKernel()
	server := httptest.NewServer(newTestServer(t, Config{Service: f}).Handler(TransportHTTP))
	t.Cleanup(server.Close)
	clients := []*Client{newTestClient(t, server.URL, "l3-secret"), newTestClient(t, server.URL, "l3-other")}
	type attempt struct {
		client *Client
		result steer.Result
		err    error
	}
	results := make(chan attempt, len(clients))
	start := make(chan struct{})
	for _, client := range clients {
		go func() {
			<-start
			result, err := client.ApplySteer(t.Context(), steer.Request{
				DossierID: dossierID, Scope: domain.SteerPriority, BaseRev: ptr(domain.Revision(1)),
			})
			results <- attempt{client, result, err}
		}()
	}
	close(start)
	var stale *Client
	var applied int
	for range clients {
		try := <-results
		if try.err == nil && try.result.Outcome == steer.Applied && try.result.CurrentRev == 2 {
			applied++
			continue
		}
		if !errors.Is(try.err, store.ErrConflict) || try.result.Outcome != steer.Stale || try.result.CurrentRev != 2 ||
			len(try.result.Delta) != 1 || try.result.Delta[0].EventID != "steer-applied" {
			t.Fatalf("stale response did not preserve conflict and delta: %+v", try)
		}
		stale = try.client
	}
	if applied != 1 || stale == nil {
		t.Fatalf("applied %d steers without conflict", applied)
	}
	result, err := stale.ApplySteer(t.Context(), steer.Request{
		DossierID: dossierID, Scope: domain.SteerPriority, BaseRev: ptr(domain.Revision(2)),
	})
	if err != nil || result.CurrentRev != 3 {
		t.Fatalf("rebased steer: %+v, %v", result, err)
	}
	result, err = stale.ApplySteer(t.Context(), steer.Request{
		DossierID: dossierID, Scope: domain.SteerApproach, BaseRev: ptr(domain.Revision(3)),
	})
	if !errors.Is(err, errSteerRateLimit) || result.Outcome != steer.RateLimited {
		t.Fatalf("rate-limited steer: %+v, %v", result, err)
	}

	for _, id := range []domain.ID{"repo/a b#c", ".."} {
		view, err := stale.DossierView(t.Context(), id)
		if err != nil || view.Dossier.ID != id {
			t.Fatalf("escaped dossier %q: %+v, %v", id, view.Dossier, err)
		}
	}
}

type eventKernel struct {
	*testKernel
	mu      sync.Mutex
	rows    []domain.OutboxRow
	changed chan struct{}
	waiting chan int64
}

func (f *eventKernel) Outbox(_ context.Context, after int64, limit int) ([]domain.OutboxRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var result []domain.OutboxRow
	for _, row := range f.rows {
		if row.Cursor > after && len(result) < limit {
			result = append(result, row)
		}
	}
	return result, nil
}

func (f *eventKernel) advance(cursor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, domain.OutboxRow{
		Cursor: cursor, Event: domain.AuditRow{EventID: domain.ID(fmt.Sprintf("event-%d", cursor)), Kind: domain.EventSteerApplied},
	})
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *eventKernel) Wait(ctx context.Context, after int64) error {
	f.mu.Lock()
	changed := f.changed
	hasRows := len(f.rows) > 0 && f.rows[len(f.rows)-1].Cursor > after
	f.mu.Unlock()
	if hasRows {
		return nil
	}
	select {
	case f.waiting <- after:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-changed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestEventsCatchUpAndWake(t *testing.T) {
	f := &eventKernel{testKernel: newTestKernel(), changed: make(chan struct{}), waiting: make(chan int64, 1)}
	f.advance(2)
	f.advance(5)
	server := httptest.NewServer(newTestServer(t, Config{Service: f, Outbox: f}).Handler(TransportHTTP))
	t.Cleanup(server.Close)
	client := newTestClient(t, server.URL, "l3-secret")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rows, err := client.Outbox(ctx, 2, 1)
	if err != nil || len(rows) != 1 || rows[0].Cursor != 5 {
		t.Fatalf("durable batch = %+v, %v", rows, err)
	}

	stop := errors.New("stop after live event")
	received := make(chan domain.OutboxRow, 2)
	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events/stream?after=2", nil)
		if err != nil {
			done <- err
			return
		}
		req.Header.Set("Authorization", "Bearer l3-secret")
		res, err := client.http.Do(req)
		if err != nil {
			done <- err
			return
		}
		defer res.Body.Close()
		done <- readTestSSE(res.Body, func(row domain.OutboxRow) error {
			received <- row
			if row.Cursor == 9 {
				return stop
			}
			return nil
		})
	}()
	select {
	case cursor := <-f.waiting:
		if cursor != 5 {
			t.Fatalf("expected wait at durable cursor 5, got %d", cursor)
		}
	case <-ctx.Done():
		t.Fatal("SSE handler did not reach the outbox wait")
	}
	f.advance(9)
	select {
	case err := <-done:
		if err != stop {
			t.Fatalf("stream callback exit = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("SSE handler did not emit the live event")
	}
	close(received)
	var cursors []int64
	for row := range received {
		cursors = append(cursors, row.Cursor)
	}
	if len(cursors) != 2 || cursors[0] != 5 || cursors[1] != 9 {
		t.Fatalf("stream cursors = %v", cursors)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events/stream?after=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer l3-secret")
	req.Header.Set("Last-Event-ID", "5")
	res, err := client.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("SSE resume returned HTTP %d", res.StatusCode)
	}
	var event domain.OutboxRow
	err = readTestSSE(res.Body, func(row domain.OutboxRow) error {
		event = row
		return stop
	})
	if err != stop || event.Cursor != 9 || event.Event.Kind != domain.EventSteerApplied {
		t.Fatalf("Last-Event-ID catch-up = %+v, %v", event, err)
	}
}

func readTestSSE(body io.Reader, onEvent func(domain.OutboxRow) error) error {
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		line := scanner.Text()
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			var row domain.OutboxRow
			if err := json.Unmarshal([]byte(payload), &row); err != nil {
				return err
			}
			if err := onEvent(row); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}

type evidenceKernel struct {
	*testKernel
	artifact domain.Artifact
	filter   store.AuditFilter
}

func (f *evidenceKernel) ArtifactContent(_ context.Context, hash domain.Hash) (domain.Artifact, []byte, error) {
	if hash != f.artifact.SHA256 {
		return domain.Artifact{}, nil, cas.ErrNotFound
	}
	return f.artifact, []byte("safe evidence"), nil
}

func (f *evidenceKernel) NodeArtifact(_ context.Context, actor domain.Principal, hash domain.Hash) ([]byte, error) {
	if actor.Kind != domain.PrincipalNode || hash != f.artifact.SHA256 {
		return nil, kernel.ErrForbidden
	}
	return []byte("log\x001\x00safe evidence"), nil
}

func (f *evidenceKernel) Audit(_ context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	f.filter = filter
	return []domain.AuditRow{{EventID: "first"}, {EventID: "second"}}, nil
}

func TestCASAndEvidence(t *testing.T) {
	content, digest := cas.Envelope(domain.ArtifactLog, 1, []byte("safe evidence"))
	secret := []byte("test-signing-key")
	blob, err := cas.NewLocal(cas.LocalConfig{
		Root: t.TempDir(), BaseURL: "http://example.com", SigningSecret: secret,
		Clock: testClock(func() time.Time { return testTime }),
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &evidenceKernel{testKernel: newTestKernel(), artifact: domain.Artifact{
		SHA256: digest, Type: domain.ArtifactLog, SecretScan: domain.ScanRedacted, Size: int64(len(content)),
	}}
	s := newTestServer(t, Config{Service: f, CAS: blob, SigningSecret: secret})
	handler := s.Handler(TransportHTTP)
	if res := hit(handler, "GET", "/node/artifacts/"+string(digest), "node-secret", ""); res.Code != 200 || res.Body.String() != string(content) {
		t.Fatalf("node artifact = %d %q", res.Code, res.Body)
	}
	for _, path := range []string{"/node/artifacts/" + strings.Repeat("0", 64), "/node/artifacts/none"} {
		if res := hit(handler, "GET", path, "node-secret", ""); res.Code != 403 {
			t.Fatalf("GET %s = %d, want 403", path, res.Code)
		}
	}
	path := "/api/v1/cas/objects/" + string(digest)
	if res := hit(handler, "PUT", path, "node-secret", string(content)); res.Code != 403 {
		t.Fatalf("unsigned object upload returned HTTP %d", res.Code)
	}
	body, err := json.Marshal(PresignCASRequest{SHA256: digest, Size: int64(len(content))})
	if err != nil {
		t.Fatal(err)
	}
	res := hit(handler, "POST", "/api/v1/cas/presign", "node-secret", string(body))
	var signed cas.PresignedURL
	if err := json.Unmarshal(res.Body.Bytes(), &signed); err != nil || res.Code != 200 ||
		signed.Method != http.MethodPut || !signed.ExpiresAt.Equal(testTime.Add(cas.DefaultPresignTTL)) {
		t.Fatalf("presign = %d %v, %v", res.Code, signed, err)
	}
	if res := hit(handler, "PUT", signed.URL, "", "tampered"); res.Code != 422 {
		t.Fatalf("digest mismatch returned HTTP %d", res.Code)
	}
	if res := hit(handler, "PUT", signed.URL, "", string(content)); res.Code != 204 {
		t.Fatalf("upload = %d, %s", res.Code, res.Body)
	}
	if res := hit(handler, "GET", signed.URL, "", ""); res.Code != 403 {
		t.Fatalf("upload signature authorized download: %d", res.Code)
	}
	download, err := blob.PresignDownload(t.Context(), digest, cas.DefaultPresignTTL)
	if err != nil {
		t.Fatal(err)
	}
	if res := hit(handler, "GET", download.URL, "", ""); res.Code != 200 || !bytes.Equal(res.Body.Bytes(), content) {
		t.Fatalf("signed download = %d, %q", res.Code, res.Body)
	}
	if res := hit(handler, "GET", "/api/v1/artifacts/"+string(digest), "human-secret", ""); res.Code != 200 ||
		res.Header().Get("X-Secret-Scan") != string(domain.ScanRedacted) || res.Body.String() != "safe evidence" {
		t.Fatalf("artifact drill-down = %d, %q", res.Code, res.Body.String())
	}
	res = hit(handler, "GET", "/api/v1/audit?dossier_id=dossier-1&kinds=steer.applied,ask.opened&after_rev=2&event_ids=second", "human-secret", "")
	var rows []domain.AuditRow
	if err := json.Unmarshal(res.Body.Bytes(), &rows); err != nil || res.Code != 200 || len(rows) != 1 || rows[0].EventID != "second" {
		t.Fatalf("audit drill-down = %d, %s, %v", res.Code, res.Body, err)
	}
	if f.filter.DossierID == nil || *f.filter.DossierID != dossierID || len(f.filter.Kinds) != 2 ||
		f.filter.AfterRev == nil || *f.filter.AfterRev != 2 {
		t.Fatalf("audit filter = %+v", f.filter)
	}
}

func TestSignedCASUploadAuditsScanRejection(t *testing.T) {
	ctx := t.Context()
	clock := testClock(func() time.Time { return testTime })
	secret := []byte("test-signing-key")
	blob, err := cas.NewLocal(cas.LocalConfig{Root: t.TempDir(), BaseURL: "http://example.com", SigningSecret: secret, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := kernel.New(db, clock, testIDs(func() domain.ID { return "scan-rejection" }), kernel.Config{CAS: blob}, nil, nil)
	handler := newTestServer(t, Config{Service: svc, CAS: blob, SigningSecret: secret}).Handler(TransportHTTP)
	framed, hash := cas.Envelope(domain.ArtifactLog, 1, []byte("-----BEGIN PRIVATE KEY-----\nfixture"))
	signed, err := blob.PresignUpload(ctx, hash, int64(len(framed)), cas.DefaultPresignTTL)
	if err != nil {
		t.Fatal(err)
	}
	if res := hit(handler, "PUT", signed.URL, "", string(framed)); res.Code != 422 || !strings.Contains(res.Body.String(), "secret_blocked") {
		t.Fatalf("blocked upload = %d, %s", res.Code, res.Body)
	}
	if _, err := blob.Stat(ctx, hash); !errors.Is(err, cas.ErrNotFound) {
		t.Fatalf("blocked upload reached storage: %v", err)
	}
	rows, err := svc.Outbox(ctx, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].Event.Kind != domain.EventArtifactScanBlocked || rows[0].Event.EntityID != domain.ID(hash) {
		t.Fatalf("scan outbox = %+v, %v", rows, err)
	}
}

func TestHealthCarriesBuildID(t *testing.T) {
	handler := newTestServer(t, Config{Service: newTestKernel()}).Handler(TransportHTTP)
	for _, path := range []string{"/healthz", "/api/v1/health"} {
		var h HealthStatus
		rec := hit(handler, "GET", path, "human-secret", "")
		if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil || h.Build != webui.AssetsVersion() || h.Build == "dev" {
			t.Errorf("%s build = %q err=%v body=%s", path, h.Build, err, rec.Body)
		}
	}
}

func TestHealthNamesModeAndLeader(t *testing.T) {
	for demo, want := range map[bool]string{false: `"mode":"solo","is_leader":true`, true: `"mode":"demo","is_leader":false`} {
		handler := newTestServer(t, Config{Service: newTestKernel(), Demo: demo}).Handler(TransportHTTP)
		if rec := hit(handler, "GET", "/healthz", "", ""); !strings.Contains(rec.Body.String(), want) {
			t.Errorf("demo=%v health = %s, want %s", demo, rec.Body, want)
		}
	}
}

func TestSteerChecksAbsentKeepAndEmptyClear(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	fatal := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fatal(err)
	defer db.Close()
	seq := 0
	ids := testIDs(func() domain.ID { seq++; return domain.ID(fmt.Sprintf("id-%d", seq)) })
	svc := kernel.New(db, testClock(func() time.Time { return testTime }), ids, kernel.Config{}, steer.New(ids), nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	o, err := svc.CreateObjective(ctx, alice, "Publish", 1)
	fatal(err)
	kr, err := svc.CreateKeyResult(ctx, alice, o.ID, "Report")
	fatal(err)
	review := domain.Check{ID: "c1", Kind: domain.CheckHuman, Spec: "review prose", Required: true}
	d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{KRID: kr.ID, Owner: alice.ID,
		Intent: domain.IntentDraft{Goal: "Write", Acceptance: []domain.Check{review}}})
	fatal(err)
	_, err = svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: alice, Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("human-secret"))})
	fatal(err)
	handler := newTestServer(t, Config{Service: svc}).Handler(TransportHTTP)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	expect := func(goal string, checks ...domain.Check) {
		t.Helper()
		d, err = svc.Dossier(ctx, d.ID)
		fatal(err)
		if d.Intent.Goal != goal || !slices.Equal(d.Intent.Acceptance, checks) {
			t.Fatalf("intent = %+v, want goal %q and checks %v", d.Intent, goal, checks)
		}
	}
	// The Go client sends the checks it was not given as null.
	_, err = newTestClient(t, srv.URL, "human-secret").ApplySteer(ctx, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		BaseRev: &d.Rev, Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revise"}},
	})
	fatal(err)
	expect("Revise", review)
	post := func(intent string) {
		t.Helper()
		rec := hit(handler, "POST", "/api/v1/dossiers/"+string(d.ID)+"/steer", "human-secret",
			fmt.Sprintf(`{"kind":"state_mutating","scope":"goal_acceptance","base_rev":%d,"payload":{"intent":%s}}`, d.Rev, intent))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d, body %s", intent, rec.Code, rec.Body)
		}
	}
	post(`{"goal":"Publish"}`)
	expect("Publish", review)
	post(`{"acceptance":[]}`)
	expect("Publish")
}
