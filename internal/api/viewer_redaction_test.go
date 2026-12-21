package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

// Planted secret-shaped values: one of each external-snapshot redaction category
// (SPEC §14.3) placed in a dossier goal, an Ask question, and an audit finding's
// recommended action. The run's own error message is redacted by the kernel itself
// before it is ever stored (K5, see TestSecurityBaselineRedactsRelayedOutput); it is
// planted here too so the viewer path still has to pass a genuinely redacted field
// through its filter without mangling it further.
const (
	plantedHost   = "db-primary.internal"
	plantedIP     = "10.4.5.6"
	plantedPath   = "/home/alice/.ssh/id_rsa"
	plantedBearer = "Bearer sk-ant-api03-ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	plantedEmail  = "ops-9f3e@example.com"
)

var allPlanted = []string{plantedHost, plantedIP, plantedPath, plantedBearer, plantedEmail}

// viewerRedactionFixture wires a real kernel.Service to an on-disk SQLite ledger (like
// baselineFixture) plus an audit engine and a notifier, so a P0 finding's recommended
// action reaches a live SSE event exactly as it would in production.
type viewerRedactionFixture struct {
	t         *testing.T
	svc       kernel.Service
	owner     domain.Principal
	ownerRaw  string
	viewer    domain.Principal
	viewerRaw string
	dossierID domain.ID
}

func newViewerRedactionFixture(t *testing.T) *viewerRedactionFixture {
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
	ids := testIDs(func() domain.ID { seq++; return domain.ID(fmt.Sprintf("viewer-redact-%04d", seq)) })
	clock := testClock(func() time.Time { return testTime })
	notifier := func(context.Context, domain.InboxTier, string) (bool, string, error) { return true, "", nil }
	cfg := kernel.Config{
		LocalExecutor: &kernel.LocalExecutor{NodeID: "viewer-node", Runtime: "local", CostCap: 20},
		Audit:         audit.New(ids), Notifier: notifier,
	}
	svc := kernel.New(db, clock, ids, cfg, steer.New(ids), work.New(ids))

	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	ownerRaw, ownerHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("generate owner token: %v", err)
	}
	if _, err := svc.IssueToken(ctx, owner, kernel.IssueTokenRequest{Principal: owner, Owner: owner.ID, TokenHash: ownerHash}); err != nil {
		t.Fatalf("issue owner token: %v", err)
	}

	viewer := domain.Principal{ID: "viewer-1", Kind: domain.PrincipalViewer}
	viewerRaw, viewerHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("generate viewer token: %v", err)
	}
	if _, err := svc.IssueToken(ctx, owner, kernel.IssueTokenRequest{Principal: viewer, Owner: viewer.ID, TokenHash: viewerHash}); err != nil {
		t.Fatalf("issue viewer token: %v", err)
	}

	obj, err := svc.CreateObjective(ctx, owner, "Objective", 1)
	if err != nil {
		t.Fatalf("create objective: %v", err)
	}
	kr, err := svc.CreateKeyResult(ctx, owner, obj.ID, "Result")
	if err != nil {
		t.Fatalf("create key result: %v", err)
	}
	goal := fmt.Sprintf("Note: [alice] [bob] malice bobby. Migrate the workload off %s (%s) before the freeze", plantedHost, plantedIP)
	dossier, err := svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Weight: domain.WeightStandard, Intent: domain.IntentDraft{Goal: goal},
	})
	if err != nil {
		t.Fatalf("create dossier: %v", err)
	}

	worker, err := svc.StartRun(ctx, owner, kernel.StartRunRequest{DossierID: dossier.ID, BaseRev: dossier.Rev, Role: domain.RunWorker, ReservedCost: 1})
	if err != nil {
		t.Fatalf("start worker run: %v", err)
	}
	content := "viewer redaction receipt " + string(worker.ID)
	hash := TokenHash(content)
	artifact := domain.Artifact{
		SHA256: hash, CASRef: "cas:sha256:" + string(hash), Type: domain.ArtifactDeployReceipt,
		SchemaVer: 1, Size: int64(len(content)), RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
	actor := domain.Principal{ID: worker.ID, Kind: domain.PrincipalRun}
	if _, err := svc.RecordReceipt(ctx, actor, kernel.RunReceipt{
		RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact}, DeliverySHA256: &artifact.SHA256,
		Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured),
		ErrorMessage: "delivery warning: notify " + plantedEmail,
	}); err != nil {
		t.Fatalf("record receipt: %v", err)
	}

	question := fmt.Sprintf("bob, ask alice: is it safe to delete %s before rotating keys?", plantedPath)
	if _, err := svc.OpenAsk(ctx, owner, kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{dossier.ID}, Question: question,
	}); err != nil {
		t.Fatalf("open ask: %v", err)
	}

	auditorRun := domain.Run{
		ID: "auditor-run-1", DossierID: &dossier.ID, IntentRev: dossier.Intent.Rev, Role: domain.RunAuditor, Runtime: "audit",
		LeaseEpoch: 1, NodeID: "audit-node", RouterStateVer: "router-v1", PolicyPackVer: "p", StartedAt: testTime,
	}
	if err := db.Update(ctx, func(tx store.Tx) error {
		return tx.InsertRun(ctx, auditorRun, domain.AuditRow{
			EventID: "ev-auditor-run", Kind: domain.EventRunStarted, EntityKind: domain.EntityRun, EntityID: auditorRun.ID,
			DossierID: &dossier.ID, Actor: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}, At: testTime,
		})
	}); err != nil {
		t.Fatalf("insert auditor run: %v", err)
	}
	action := "alice and bob: Rotate immediately: " + plantedBearer
	if _, err := svc.SubmitAuditFindings(ctx, domain.Principal{ID: auditorRun.ID, Kind: domain.PrincipalRun}, kernel.SubmitAuditFindingsRequest{
		RunID: auditorRun.ID, LeaseEpoch: auditorRun.LeaseEpoch,
		Findings: []audit.FindingDraft{{
			DossierID: dossier.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP0,
			Scope: "s", EvidenceRefs: []string{"x"}, RecommendedAction: action,
		}},
	}); err != nil {
		t.Fatalf("submit finding: %v", err)
	}

	return &viewerRedactionFixture{t: t, svc: svc, owner: owner, ownerRaw: ownerRaw, viewer: viewer, viewerRaw: viewerRaw, dossierID: dossier.ID}
}

// TestViewerResponsesAreRedacted pins SPEC §14.3-§14.4's single response-layer filter:
// an email, a local path, a bearer token, an internal hostname, and an IP are planted
// in a dossier goal, a run error message, an Ask question, and an audit finding. A
// viewer must see none of them anywhere in any /api/v1/views/* response or in the SSE
// stream, while a human (unfiltered) sees the ones the kernel itself never redacts.
func TestViewerResponsesAreRedacted(t *testing.T) {
	f := newViewerRedactionFixture(t)
	server := httptest.NewServer(newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP))
	t.Cleanup(server.Close)

	meRes := hit(server.Config.Handler, "GET", "/api/v1/auth/me", f.viewerRaw, "")
	if meRes.Code != http.StatusOK || !strings.Contains(meRes.Body.String(), `"kind":"viewer"`) {
		t.Fatalf("GET /api/v1/auth/me for a viewer token = %d %s, want 200 and kind \"viewer\"", meRes.Code, meRes.Body)
	}

	var humanDossierBody string
	for _, path := range f.paths() {
		viewerRes := hit(server.Config.Handler, "GET", path, f.viewerRaw, "")
		if viewerRes.Code != http.StatusOK {
			t.Fatalf("viewer GET %s = %d: %s", path, viewerRes.Code, viewerRes.Body)
		}
		viewerBody := viewerRes.Body.String()
		for _, secret := range allPlanted {
			if strings.Contains(viewerBody, secret) {
				t.Errorf("viewer GET %s leaked planted value %q: %s", path, secret, viewerBody)
			}
		}

		humanRes := hit(server.Config.Handler, "GET", path, f.ownerRaw, "")
		if humanRes.Code != http.StatusOK {
			t.Fatalf("human GET %s = %d: %s", path, humanRes.Code, humanRes.Body)
		}
		if strings.HasSuffix(path, string(f.dossierID)) {
			humanDossierBody = humanRes.Body.String()
		}
	}

	// The kernel itself redacts a run's error message before it is ever stored (K5),
	// so only the three fields the kernel leaves untouched prove a human still sees
	// the raw value the viewer filter had to strip.
	for _, secret := range []string{plantedHost, plantedIP, plantedPath, plantedBearer} {
		if !strings.Contains(humanDossierBody, secret) {
			t.Errorf("human GET dossier view did not contain planted value %q; test fixture is not exercising the field", secret)
		}
	}
	if strings.Contains(humanDossierBody, plantedEmail) {
		t.Error("planted email unexpectedly survived the kernel's own error-message redaction (K5); fixture assumption is stale")
	}

	streamCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	streamReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, server.URL+"/api/v1/events/stream?after=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	streamReq.Header.Set("Authorization", "Bearer "+f.viewerRaw)
	streamRes, err := http.DefaultClient.Do(streamReq)
	if err != nil {
		t.Fatalf("viewer event stream: %v", err)
	}
	defer streamRes.Body.Close()
	if streamRes.StatusCode != http.StatusOK {
		t.Fatalf("viewer event stream status = %d, want 200", streamRes.StatusCode)
	}
	streamBody, _ := io.ReadAll(streamRes.Body)
	for _, secret := range allPlanted {
		if strings.Contains(string(streamBody), secret) {
			t.Errorf("viewer SSE stream leaked planted value %q", secret)
		}
	}

	humanStreamCtx, humanCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer humanCancel()
	humanStreamReq, err := http.NewRequestWithContext(humanStreamCtx, http.MethodGet, server.URL+"/api/v1/events/stream?after=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	humanStreamReq.Header.Set("Authorization", "Bearer "+f.ownerRaw)
	humanStreamRes, err := http.DefaultClient.Do(humanStreamReq)
	if err != nil {
		t.Fatalf("human event stream: %v", err)
	}
	defer humanStreamRes.Body.Close()
	humanStreamBody, _ := io.ReadAll(humanStreamRes.Body)
	if !strings.Contains(string(humanStreamBody), plantedBearer) {
		t.Error("human SSE stream did not carry the P0 finding's inbox push text; test fixture is not exercising the stream path")
	}
}

func (f *viewerRedactionFixture) paths() []string {
	return []string{
		"/api/v1/views/now", "/api/v1/views/goals", "/api/v1/views/board", "/api/v1/views/evolution",
		"/api/v1/views/dossiers/" + string(f.dossierID), "/api/v1/views/mine", "/api/v1/views/attention",
		"/api/v1/views/team", "/api/v1/views/efficiency",
	}
}

func TestDemoAliasesMemberHandles(t *testing.T) {
	f := newViewerRedactionFixture(t)
	if _, err := f.svc.UpsertMember(t.Context(), f.owner, kernel.UpsertMemberRequest{MemberID: f.owner.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.IssueToken(t.Context(), f.owner, kernel.IssueTokenRequest{
		Principal: domain.Principal{ID: "bob", Kind: domain.PrincipalL3}, Owner: f.owner.ID, TokenHash: TokenHash("bob-secret"),
	}); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, Config{Service: f.svc, Demo: true})
	handler := srv.Handler(TransportHTTP)
	entry := hit(handler, "POST", "/api/v1/auth/demo", "", "{}")
	cookie := demoCookie(t, entry.Result())
	if cookie == nil {
		t.Fatal("missing demo cookie")
	}
	handles := regexp.MustCompile(`\b(alice|bob)\b`)
	get := func(ctx context.Context, path string) string {
		req := httptest.NewRequestWithContext(ctx, "GET", path, nil)
		req.AddCookie(cookie)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body)
		}
		body := res.Body.String()
		if match := handles.FindString(body); match != "" {
			t.Errorf("%s leaked %q", path, match)
		}
		return body
	}
	if body := get(t.Context(), "/api/v1/auth/me"); !strings.Contains(body, `"id":"demo-viewer"`) {
		t.Errorf("unexpected demo identity %s", body)
	}
	get(t.Context(), "/api/v1/health")
	dossier := "/api/v1/views/dossiers/" + string(f.dossierID)
	for _, path := range f.paths() {
		body := get(t.Context(), path)
		if path == dossier {
			for _, want := range []string{`"owner":"member-1"`, "[member-1] [member-2] malice bobby", string(f.dossierID), "viewer-node"} {
				if !strings.Contains(body, want) {
					t.Errorf("dossier missing %q", want)
				}
			}
		}
	}
	streamCtx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if body := get(streamCtx, "/api/v1/events/stream?after=0"); !strings.Contains(body, "member-1 and member-2") {
		t.Error("missing aliased finding in SSE")
	}
	normal := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	if res := hit(normal, "GET", dossier, f.viewerRaw, ""); !strings.Contains(res.Body.String(), `"owner":"alice"`) {
		t.Error("normal viewer lost real owner")
	}
}

func TestViewerHealthReadable(t *testing.T) {
	f := newViewerRedactionFixture(t)
	handler := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	res := hit(handler, "GET", "/api/v1/health", f.viewerRaw, "")
	if res.Code != http.StatusOK || strings.Contains(res.Body.String(), "alice") || !strings.Contains(res.Body.String(), `"ok":true`) {
		t.Fatalf("viewer health: %d %s", res.Code, res.Body)
	}
}
