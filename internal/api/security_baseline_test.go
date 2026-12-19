package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/webui"
	"github.com/teuet/teuet/internal/work"
)

// baselineOpen are patterns that intentionally register without handle()'s Bearer/session
// gate, and why that is safe: see SECURITY.md "Baseline review".
var baselineOpen = map[string]bool{
	"GET /healthz":                 true, // liveness only; no state, SPEC's explicit allowlist entry
	"DELETE /api/v1/auth/session":  true, // clears only the caller's own cookie; same-origin checked, no data returned
	"GET /api/v1/auth/demo/config": true, // public demo-mode flag + Turnstile site key; no ledger state
}

// wildcardSegment turns a mux pattern's path wildcards ({id}, {sha256}, {objectname...}) into a
// concrete path segment so a synthetic request can be routed to it.
var wildcardSegment = regexp.MustCompile(`\{[^}]*\}`)

func concretePath(pattern string) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	return method, wildcardSegment.ReplaceAllString(path, "x")
}

// TestSecurityBaselineRoutesRequireAuth pins SPEC §9.2's rule that every /api and /node route
// demands a valid credential except the explicit allowlist. It walks the real mux's registrations
// (via Server.routes, not a hand-maintained list) so a future route wired up without going through
// router.handle fails here instead of shipping unauthenticated.
func TestSecurityBaselineRoutesRequireAuth(t *testing.T) {
	srv := newTestServer(t, Config{Service: newTestKernel(), SigningSecret: []byte("baseline-signing-secret")})
	routes := srv.routes(TransportHTTP)
	if len(*routes.registered) == 0 {
		t.Fatal("no routes registered; test would vacuously pass")
	}
	for _, rec := range *routes.registered {
		if baselineOpen[rec.pattern] {
			continue
		}
		method, path := concretePath(rec.pattern)
		if !strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/node/") && !strings.HasPrefix(path, "/deadman/") {
			continue
		}
		req := httptest.NewRequest(method, path, nil)
		w := httptest.NewRecorder()
		routes.mux.ServeHTTP(w, req)
		switch {
		case rec.gated:
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s: unauthenticated request got %d, want %d (not gated by handle(), or allowlist needs updating)",
					rec.pattern, w.Code, http.StatusUnauthorized)
			}
		default:
			// Registered via open(): it must enforce its own credential, so a request
			// carrying none of it must still be rejected, not served.
			if w.Code < 400 {
				t.Errorf("%s: request without its own credential got %d, want a rejection", rec.pattern, w.Code)
			}
		}
	}
}

// TestSecurityBaselineStaticNoTraversal pins that the embedded static handler can never read a
// file outside its embed root and never lists a directory, for plain "../", percent-encoded
// "%2e%2e", and absolute-looking paths.
func TestSecurityBaselineStaticNoTraversal(t *testing.T) {
	srv := newTestServer(t, Config{Service: newTestKernel(), WebUI: webui.Handler()})
	handler := srv.Handler(TransportHTTP)

	outside, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatalf("read a real file outside the embed root to compare against: %v", err)
	}

	for _, target := range []string{
		"/../../../../go.mod",
		"/static/../../../go.mod",
		"/%2e%2e/%2e%2e/%2e%2e/go.mod",
		"/..%2f..%2f..%2fgo.mod",
		"//etc/passwd",
		"/etc/passwd",
	} {
		w := hit(handler, "GET", target, "", "")
		if bytes.Contains(w.Body.Bytes(), outside) {
			t.Errorf("GET %s escaped the embed root and returned go.mod's contents", target)
		}
		if w.Code != http.StatusOK && w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 200 (SPA shell fallback) or 404", target, w.Code)
		}
	}

	// A directory never serves a listing: it is either the SPA shell fallback (text/html,
	// not an index) or not found, never a body enumerating file names.
	w := hit(handler, "GET", "/", "", "")
	if ct := w.Header().Get("Content-Type"); w.Code == http.StatusOK && !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET / = %d %s, want the SPA shell, not a directory listing", w.Code, ct)
	}
}

// baselineFixture wires a real kernel.Service to a real on-disk SQLite ledger (not the fake
// testKernel used elsewhere in this package) so these tests can inspect the actual persisted
// bytes and exercise redaction and role checks end to end.
type baselineFixture struct {
	t        *testing.T
	svc      kernel.Service
	path     string
	owner    domain.Principal
	ownerRaw string
}

func newBaselineFixture(t *testing.T) *baselineFixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.sqlite")
	db, err := store.OpenSQLite(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	seq := 0
	ids := testIDs(func() domain.ID {
		seq++
		return domain.ID(fmt.Sprintf("baseline-%04d", seq))
	})
	clock := testClock(func() time.Time { return testTime })
	cfg := kernel.Config{LocalExecutor: &kernel.LocalExecutor{NodeID: "baseline-node", Runtime: "local", CostCap: 20}}
	svc := kernel.New(db, clock, ids, cfg, steer.New(ids), work.New(ids))

	owner := domain.Principal{ID: "owner-1", Kind: domain.PrincipalHuman}
	raw, hash, err := GenerateToken()
	if err != nil {
		t.Fatalf("generate owner token: %v", err)
	}
	if _, err := svc.IssueToken(ctx, owner, kernel.IssueTokenRequest{Principal: owner, Owner: owner.ID, TokenHash: hash}); err != nil {
		t.Fatalf("issue owner token: %v", err)
	}
	return &baselineFixture{t: t, svc: svc, path: path, owner: owner, ownerRaw: raw}
}

// deliverRun creates an objective/KR/dossier, starts a worker run against it, and records a
// successful receipt carrying errorMessage, returning the dossier ID.
func (f *baselineFixture) deliverRun(errorMessage string) domain.ID {
	f.t.Helper()
	ctx := context.Background()
	obj, err := f.svc.CreateObjective(ctx, f.owner, "Baseline objective", 1)
	if err != nil {
		f.t.Fatalf("create objective: %v", err)
	}
	kr, err := f.svc.CreateKeyResult(ctx, f.owner, obj.ID, "Baseline key result")
	if err != nil {
		f.t.Fatalf("create key result: %v", err)
	}
	dossier, err := f.svc.CreateDossier(ctx, f.owner, domain.DossierDraft{
		KRID: kr.ID, Owner: f.owner.ID, Weight: domain.WeightStandard, Intent: domain.IntentDraft{Goal: "baseline delivery"},
	})
	if err != nil {
		f.t.Fatalf("create dossier: %v", err)
	}
	run, err := f.svc.StartRun(ctx, f.owner, kernel.StartRunRequest{DossierID: dossier.ID, BaseRev: dossier.Rev, Role: domain.RunWorker, ReservedCost: 1})
	if err != nil {
		f.t.Fatalf("start run: %v", err)
	}
	content := "baseline receipt artifact " + string(run.ID)
	hash := TokenHash(content)
	artifact := domain.Artifact{
		SHA256: hash, CASRef: "cas:sha256:" + string(hash), Type: domain.ArtifactDeployReceipt,
		SchemaVer: 1, Size: int64(len(content)), RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
	actor := domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
	_, err = f.svc.RecordReceipt(ctx, actor, kernel.RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact}, DeliverySHA256: &artifact.SHA256,
		Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured), ErrorMessage: errorMessage,
	})
	if err != nil {
		f.t.Fatalf("record receipt: %v", err)
	}
	return dossier.ID
}

// ledgerBytes reads every on-disk file backing the WAL-mode ledger (main file plus -wal/-shm),
// so a substring search covers everything ever written, committed or not yet checkpointed.
func ledgerBytes(t *testing.T, path string) []byte {
	t.Helper()
	var data []byte
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(path + suffix)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("read ledger file %s%s: %v", path, suffix, err)
		}
		data = append(data, b...)
	}
	return data
}

// TestSecurityBaselineNoPlaintextTokensInLedger pins K5: every raw secret minted across a join,
// a direct token mint, and a run lifecycle is stored only as its SHA-256 digest (domain.Hash) —
// never the plaintext string — anywhere in the persisted ledger.
func TestSecurityBaselineNoPlaintextTokensInLedger(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := context.Background()

	// Token mint: an invite, issued directly by the owner.
	inviteRaw, inviteHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("generate invite token: %v", err)
	}
	invite, err := f.svc.IssueToken(ctx, f.owner, kernel.IssueTokenRequest{
		Principal: f.owner, Owner: "teammate-1", TokenHash: inviteHash, Scope: domain.TokenScope{InviteOnly: true},
	})
	if err != nil {
		t.Fatalf("issue invite token: %v", err)
	}

	// Join: the invite mints a human, headless-L3 and node token for the new teammate.
	humanRaw, humanHash, _ := GenerateToken()
	l3Raw, l3Hash, _ := GenerateToken()
	nodeRaw, nodeHash, _ := GenerateToken()
	inviteActor := domain.Principal{ID: invite.ID, Kind: domain.PrincipalHuman}
	if _, err := f.svc.Join(ctx, inviteActor, kernel.JoinRequest{
		MemberID: "teammate-1", Timezone: "UTC", HumanTokenHash: humanHash,
		L3PrincipalID: "l3-teammate", L3TokenHash: &l3Hash, HeadlessL3: true,
		Node: &kernel.RegisterNodeRequest{ID: "teammate-node", TokenHash: nodeHash, Runtimes: []string{"local"}},
	}); err != nil {
		t.Fatalf("join: %v", err)
	}

	// Run lifecycle: a credential-shaped error message must be redacted (covered by its own
	// test below), but the raw secrets above must never appear regardless.
	f.deliverRun("token leak check: ghp_" + strings.Repeat("A", 36))

	ledger := ledgerBytes(t, f.path)
	for name, raw := range map[string]string{
		"owner token":  f.ownerRaw,
		"invite token": inviteRaw,
		"human token":  humanRaw,
		"l3 token":     l3Raw,
		"node token":   nodeRaw,
	} {
		if bytes.Contains(ledger, []byte(raw)) {
			t.Errorf("ledger leaked the plaintext %s", name)
		}
	}
}

// TestSecurityBaselineRedactsRelayedOutput pins that a credential-shaped string injected into
// run output (RunReceipt.ErrorMessage) never reaches an API response in the clear: it is
// redacted before it is written to the audit ledger that GET /api/v1/audit serves.
func TestSecurityBaselineRedactsRelayedOutput(t *testing.T) {
	f := newBaselineFixture(t)
	secret := "sk-ant-api03-" + strings.Repeat("X", 60)
	dossierID := f.deliverRun("adapter failed: leaked credential " + secret)

	srv := newTestServer(t, Config{Service: f.svc})
	handler := srv.Handler(TransportHTTP)
	w := hit(handler, "GET", "/api/v1/audit?dossier_id="+string(dossierID), f.ownerRaw, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d: %s", w.Code, w.Body)
	}
	body := w.Body.String()
	if strings.Contains(body, secret) {
		t.Fatalf("GET /api/v1/audit returned the raw credential in run output: %s", body)
	}
	if !strings.Contains(body, "[REDACTED_SECRET]") {
		t.Fatalf("GET /api/v1/audit dropped the error message instead of redacting it: %s", body)
	}
}

// TestSecurityBaselineMemberCannotActAsOther pins that a human member's write route cannot be
// used to act on another member's resource: role() gates by token kind, but the kernel still
// checks actor identity against the resource it is mutating (RevokeGrant's HumanID check), and
// the API layer must surface that as a 403, not silently allow it or 200 regardless of actor.
func TestSecurityBaselineMemberCannotActAsOther(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := context.Background()

	memberB := domain.Principal{ID: "member-b", Kind: domain.PrincipalHuman}
	memberBRaw, memberBHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("generate member-b token: %v", err)
	}
	if _, err := f.svc.IssueToken(ctx, f.owner, kernel.IssueTokenRequest{Principal: memberB, Owner: memberB.ID, TokenHash: memberBHash}); err != nil {
		t.Fatalf("issue member-b token: %v", err)
	}

	srv := newTestServer(t, Config{Service: f.svc})
	handler := srv.Handler(TransportHTTP)

	created := hit(handler, "POST", "/api/v1/grants", f.ownerRaw, `{"grantee_id":"l3-grantee","scope":"approve"}`)
	if created.Code != http.StatusOK {
		t.Fatalf("owner POST /api/v1/grants = %d: %s", created.Code, created.Body)
	}
	var grant domain.AuthorizationGrant
	if err := json.Unmarshal(created.Body.Bytes(), &grant); err != nil {
		t.Fatalf("decode grant: %v", err)
	}

	// member-b holds a valid human token but did not create this grant; it must not be able
	// to revoke it on owner's behalf.
	denied := hit(handler, "POST", "/api/v1/grants/"+string(grant.ID)+"/revoke", memberBRaw, "")
	if denied.Code != http.StatusForbidden {
		t.Fatalf("member-b revoking owner's grant = %d, want %d: %s", denied.Code, http.StatusForbidden, denied.Body)
	}

	// Sanity: the owner who created the grant can still revoke it, proving the 403 above is
	// an identity check, not a blanket failure of the route.
	allowed := hit(handler, "POST", "/api/v1/grants/"+string(grant.ID)+"/revoke", f.ownerRaw, "")
	if allowed.Code != http.StatusOK {
		t.Fatalf("owner revoking its own grant = %d, want %d: %s", allowed.Code, http.StatusOK, allowed.Body)
	}
}
