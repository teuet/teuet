package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

const (
	browserTestOrigin = "https://example.invalid"
	browserTestProof  = "alice-l3-proof-fixture-0123456789"
	browserTestPlan   = `{"title":"Plan","priority":1}`
)

func browserL3Post(h http.Handler, path, body, bearer string, cookie *http.Cookie, origin, proof string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, browserTestOrigin+"/api/v1/"+path, strings.NewReader(body))
	req.Header.Set("Origin", origin)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if proof != "" {
		req.Header.Set(L3SessionHeader, proof)
	}
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	return res
}

func requireBrowserL3Response(t *testing.T, res *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var response rpcEnvelope
	if res.Code != status || code != "" && (json.Unmarshal(res.Body.Bytes(), &response) != nil || response.Code != code) {
		t.Fatalf("response = %d %s, want %d %s", res.Code, res.Body.String(), status, code)
	}
}

func browserL3Login(t *testing.T, h http.Handler, token string) *http.Cookie {
	t.Helper()
	res := browserL3Post(h, "auth/session", "", token, nil, browserTestOrigin, "")
	requireBrowserL3Response(t, res, http.StatusOK, "")
	cookie := demoCookie(t, res.Result())
	if cookie == nil {
		t.Fatal("login issued no session cookie")
	}
	return cookie
}

func selectBrowserL3(t *testing.T, f *baselineFixture, mode string, epoch int64) domain.HostedL3Lease {
	t.Helper()
	req := kernel.L3SwitchRequest{Mode: mode, ExpectedEpoch: &epoch}
	if mode != domain.L3Paused {
		req.Runtime = "local"
	}
	if mode == domain.L3Manual {
		req.ProofHash = TokenHash(browserTestProof)
	}
	lease, err := f.svc.SwitchL3(t.Context(), f.owner, req)
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

func TestBrowserSessionWritesDuringManagedL3(t *testing.T) {
	f := newBaselineFixture(t)
	id := f.deliverRun("")
	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	cookie := browserL3Login(t, h, f.ownerRaw)
	var epoch int64
	for _, mode := range []string{domain.L3Manual, domain.L3Hosted, domain.L3Paused} {
		t.Run(mode, func(t *testing.T) {
			before := selectBrowserL3(t, f, mode, epoch)
			const steer = `{"kind":"append_only","scope":"info","payload":{"note":"Keep going"}}`
			res := browserL3Post(h, "dossiers/"+string(id)+"/steer", steer, "", cookie, browserTestOrigin, "")
			requireBrowserL3Response(t, res, http.StatusOK, "")
			body := fmt.Sprintf(`{"content":"Keep going","expected_version":%d}`, epoch)
			res = browserL3Post(h, "l3/journal", body, "", cookie, browserTestOrigin, "")
			requireBrowserL3Response(t, res, http.StatusOK, "")
			res = browserL3Post(h, "l3/renew", "{}", "", cookie, browserTestOrigin, "")
			requireBrowserL3Response(t, res, http.StatusConflict, "stale_epoch")
			after, err := f.svc.L3Status(t.Context(), f.owner)
			if err != nil || after != before {
				t.Fatalf("lease changed from %+v to %+v (%v)", before, after, err)
			}
			epoch = before.Epoch
		})
	}
}

func TestBearerWritesStillNeedL3Session(t *testing.T) {
	f := newBaselineFixture(t)
	const bob = "bob-l3-token-fixture"
	if _, err := f.svc.IssueToken(t.Context(), f.owner, kernel.IssueTokenRequest{
		Owner: f.owner.ID, Principal: domain.Principal{ID: f.owner.ID, Kind: domain.PrincipalL3}, TokenHash: TokenHash(bob),
	}); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, Config{Service: f.svc, LocalOwner: &f.owner})
	h := srv.Handler(TransportHTTP)
	cookie := browserL3Login(t, h, f.ownerRaw)
	selectBrowserL3(t, f, domain.L3Manual, 0)
	for version, tc := range []struct {
		name, bearer string
		transport    TransportKind
		cookie       *http.Cookie
	}{
		{"human bearer with cookie", f.ownerRaw, TransportHTTP, cookie},
		{"L3 bearer with cookie", bob, TransportHTTP, cookie},
		{"local owner", "", TransportUnix, nil},
		{"local socket with cookie", "", TransportUnix, cookie},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := srv.Handler(tc.transport)
			body := fmt.Sprintf(`{"content":"Plan","expected_version":%d}`, version)
			for _, proof := range []string{"", "2." + browserTestProof} {
				res := browserL3Post(h, "l3/journal", body, tc.bearer, tc.cookie, browserTestOrigin, proof)
				requireBrowserL3Response(t, res, http.StatusConflict, "stale_epoch")
			}
			res := browserL3Post(h, "l3/journal", body, tc.bearer, tc.cookie, browserTestOrigin, "1."+browserTestProof)
			requireBrowserL3Response(t, res, http.StatusOK, "")
		})
	}
}

func TestBrowserSessionKeepsExistingWriteChecks(t *testing.T) {
	f := newBaselineFixture(t)
	id := f.deliverRun("")
	const bob = "bob-viewer-token-fixture"
	if _, err := f.svc.IssueToken(t.Context(), f.owner, kernel.IssueTokenRequest{
		Owner: "bob", Principal: domain.Principal{ID: "bob", Kind: domain.PrincipalViewer}, TokenHash: TokenHash(bob),
	}); err != nil {
		t.Fatal(err)
	}
	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	alice, viewer := browserL3Login(t, h, f.ownerRaw), browserL3Login(t, h, bob)
	selectBrowserL3(t, f, domain.L3Manual, 0)
	for _, tc := range []struct {
		name, path, body, origin, proof, code string
		cookie                                *http.Cookie
		status                                int
	}{
		{"viewer", "objectives", browserTestPlan, browserTestOrigin, "", "forbidden", viewer, 403},
		{"origin", "objectives", browserTestPlan, "https://other.invalid", "", "forbidden", alice, 403},
		{"scope", "l3/journal", `{"owner":"bob","content":"Plan","expected_version":0}`, browserTestOrigin, "", "forbidden", alice, 403},
		{"revision", "dossiers/" + string(id) + "/steer", `{"kind":"state_mutating","scope":"priority","base_rev":1,"payload":{"priority":1}}`, browserTestOrigin, "", "stale", alice, 409},
		{"supplied stale proof", "objectives", browserTestPlan, browserTestOrigin, "2." + browserTestProof, "stale_epoch", alice, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := browserL3Post(h, tc.path, tc.body, "", tc.cookie, tc.origin, tc.proof)
			requireBrowserL3Response(t, res, tc.status, tc.code)
		})
	}
}

func TestHostedL3DirectVerdictsUseWebPage(t *testing.T) {
	f := newBaselineFixture(t)
	id := f.deliverRun("")
	d, err := f.svc.Dossier(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	cookie := browserL3Login(t, h, f.ownerRaw)
	selectBrowserL3(t, f, domain.L3Hosted, 0)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	for _, tc := range []struct{ proof, message string }{
		{"", "a hosted L3 is on duty. Approve or reject on the web page"},
		{"2." + browserTestProof, "stale lease epoch: stale lease epoch"},
	} {
		client, err := NewClient(ClientConfig{BaseURL: server.URL, Token: f.ownerRaw, L3Session: tc.proof})
		if err != nil {
			t.Fatal(err)
		}
		for _, decision := range []domain.Decision{domain.DecisionApprove, domain.DecisionReject} {
			req := kernel.VerdictRequest{
				DossierID: id, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
				Decision: decision, Provenance: domain.VerdictHuman, IdempotencyKey: string(decision), Reason: "Reviewed",
			}
			_, err := client.RecordVerdict(t.Context(), req)
			if !errors.Is(err, kernel.ErrStaleEpoch) || !strings.HasPrefix(err.Error(), tc.message) {
				t.Fatalf("%s error = %v, want %q", decision, err, tc.message)
			}
		}
	}
	body, err := json.Marshal(kernel.VerdictRequest{
		DossierID: id, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
		Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, IdempotencyKey: "approve",
	})
	if err != nil {
		t.Fatal(err)
	}
	res := browserL3Post(h, "verdicts", string(body), "", cookie, browserTestOrigin, "")
	requireBrowserL3Response(t, res, http.StatusOK, "")
}

func TestHostedL3DirectPlanningRefusal(t *testing.T) {
	f := newBaselineFixture(t)
	id := f.deliverRun("")
	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	selectBrowserL3(t, f, domain.L3Hosted, 0)
	for _, tc := range []struct{ path, body string }{
		{"dossiers", `{"owner":"alice","intent":{"goal":"Add a file"}}`},
		{"dossiers/" + string(id) + "/steer", `{"kind":"append_only","scope":"info","payload":{"note":"Keep going"}}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			for _, proof := range []string{"", "2." + browserTestProof} {
				res := browserL3Post(h, tc.path, tc.body, f.ownerRaw, nil, browserTestOrigin, proof)
				requireBrowserL3Response(t, res, http.StatusConflict, "stale_epoch")
				var reply rpcEnvelope
				if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil {
					t.Fatal(err)
				}
				want := "stale lease epoch"
				if proof == "" {
					want += ": your hosted supervisor is on duty and plans for you, so send your request with teuet say --to <member>"
				}
				if reply.Error != want {
					t.Errorf("error = %q, want %q", reply.Error, want)
				}
			}
		})
	}
	res := browserL3Post(h, "l3/say", `{"to":"alice","text":"Please add a file"}`, f.ownerRaw, nil, browserTestOrigin, "")
	requireBrowserL3Response(t, res, http.StatusOK, "")
}

func TestCreateDossierPriority(t *testing.T) {
	f := newBaselineFixture(t)
	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	for _, tc := range []struct {
		name, field string
		want        *int
	}{
		{"unset", "", nil},
		{"zero", `,"priority":0`, ptr(0)},
		{"negative", `,"priority":-1`, ptr(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"owner":"alice","intent":{"goal":"Add a file"}` + tc.field + "}"
			res := browserL3Post(h, "dossiers", body, f.ownerRaw, nil, browserTestOrigin, "")
			if tc.name == "negative" {
				requireBrowserL3Response(t, res, http.StatusUnprocessableEntity, "invalid")
				return
			}
			requireBrowserL3Response(t, res, http.StatusOK, "")
			var created domain.Dossier
			if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			item, err := f.svc.Dossier(t.Context(), created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == nil && item.Priority != nil || tc.want != nil && (item.Priority == nil || *item.Priority != *tc.want) {
				t.Fatalf("stored priority does not match request %s: %s", body, res.Body)
			}
		})
	}
}
