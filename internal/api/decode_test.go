package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil"
)

func TestOldNodeCheckReceiptAdvancesDossier(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := t.Context()
	const token = "node-secret"
	node, err := f.svc.RegisterNode(ctx, f.owner, kernel.RegisterNodeRequest{ID: nodeID, TokenHash: TokenHash(token)})
	if err != nil {
		t.Fatal(err)
	}
	check := domain.Check{ID: "check", Kind: domain.CheckProbe, Spec: "verify delivery", Required: true}
	d, err := f.svc.Dossier(ctx, f.deliverRun("", check))
	if err != nil {
		t.Fatal(err)
	}
	if d.State != domain.DossierDelivered || d.Delivery == nil {
		t.Fatalf("item before check = %s, want delivered", d.State)
	}
	f.approveDelivery(d)
	run := testutil.SeedRun(t, f.db, d, domain.RunVerifier, node.ID, testTime)
	const content = "acceptance evidence"
	hash := domain.SHA256Hex([]byte(content))
	evidence := domain.Artifact{
		SHA256: hash, CASRef: "cas:sha256:" + string(hash), Type: domain.ArtifactAcceptanceReceipt,
		SchemaVer: 1, Size: int64(len(content)), RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
	type oldProbe struct {
		kernel.ProbeEvidence
		ReplayBasis string
	}
	body, err := json.Marshal(struct {
		kernel.RunReceipt
		Probes []oldProbe
	}{
		RunReceipt: kernel.RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{evidence}},
		Probes: []oldProbe{{ProbeEvidence: kernel.ProbeEvidence{
			CheckID: check.ID, DeliverySHA256: d.Delivery.ArtifactSHA256, EvidenceSHA256: hash, Result: domain.VerificationPass,
		}, ReplayBasis: "previous result"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	w := hit(handler, "POST", "/node/receipt", token, string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("receipt HTTP %d: %s", w.Code, w.Body)
	}
	d, err = f.svc.Dossier(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.State != domain.DossierConfirmed {
		t.Fatalf("item after check = %s, want confirmed", d.State)
	}
}

// TestRefusedBodyNamesTheField: a refusal says which field is wrong and what was expected, and
// never repeats the value.
func TestRefusedBodyNamesTheField(t *testing.T) {
	handler := newTestServer(t, Config{Service: newTestKernel()}).Handler(TransportHTTP)
	for _, tc := range []struct{ name, path, body, want string }{
		{"wrong duration", "/api/v1/dossiers", `{"budget":{"wall_cap":"hidden-bob"}}`, `field "budget.wall_cap": expected a whole number of nanoseconds`},
		{"list for a string", "/api/v1/dossiers", `{"owner":["hidden-bob"]}`, `field "owner": expected a string`},
		{"string for a list", "/api/v1/dossiers", `{"tags":"hidden-bob"}`, `field "tags": expected a list`},
		{"inside a list", "/api/v1/dossiers", `{"repo_targets":[{"repo_id":{"hidden-bob":1}}]}`, `field "repo_targets.0.repo_id": expected a string`},
		{"number out of range", "/api/v1/dossiers", `{"budget":{"tokens_cap":7777777777777777777777}}`, `field "budget.tokens_cap": expected a whole number (int64)`},
		{"unknown field", "/api/v1/dossiers", `{"budget":{"wall_limit":"hidden-bob"}}`, `unknown field "budget.wall_limit": expected one of tokens_cap, cost_cap, wall_cap`},
		{"repeated field", "/api/v1/dossiers", `{"owner":"alice","owner":"hidden-bob"}`, `field "owner" is given more than once`},
		{"own decoder", "/node/report-probe", `{"ModelCapabilities":[{"name":"m","efforts":[{"name":"low","tier":7777}]}]}`, `field "ModelCapabilities.0.efforts.0.tier": expected a string`},
		{"another document", "/api/v1/dossiers", `"hidden-bob"`, `document: expected an object`},
		{"null", "/api/v1/dossiers", `null`, `expected a value, not null`},
		{"no JSON", "/api/v1/dossiers", `hidden-bob`, `not valid JSON at byte 0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := "human-secret"
			if strings.HasPrefix(tc.path, "/node/") {
				token = "node-secret"
			}
			w := hit(handler, "POST", tc.path, token, tc.body)
			var reply rpcEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusBadRequest || reply.Code != "invalid" || !strings.Contains(reply.Error, tc.want) {
				t.Fatalf("HTTP %d %+v, want %q", w.Code, reply, tc.want)
			}
			if strings.Contains(reply.Error, "hidden") || strings.Contains(reply.Error, "7777") {
				t.Fatalf("the refusal repeats the value: %s", reply.Error)
			}
		})
	}
}

// TestRequestsKeepEveryField sends the requests that carry durations, and every option of a new item.
func TestRequestsKeepEveryField(t *testing.T) {
	keepsFields(t, domain.DossierDraft{
		KRID: "kr", Owner: "alice", Intent: domain.IntentDraft{Goal: "Ship", Title: "Ship", Acceptance: []domain.Check{{ID: "c", Kind: domain.CheckHuman, Spec: "s", Required: true}}},
		ComplexityTier: ptr(domain.ComplexityTier("M")), TaskType: "feature", Tags: []string{"go"}, DependsOn: []domain.ID{"d"},
		RepoTargets:  []domain.RepoTarget{{RepoID: "r", PathsHint: []string{"a"}}},
		Budget:       domain.Budget{TokensCap: ptr(int64(5)), CostCap: ptr(1.5), WallCap: ptr(time.Hour)},
		MinModelTier: ptr(domain.TierMid), RequiredCapabilities: []string{"not:codex"},
	})
	keepsFields(t, domain.DossierDraft{RepoTargets: []domain.RepoTarget{}}) // --no-repo
	keepsFields(t, kernel.AddRuleRequest{Text: "Run gofmt", Role: domain.RunWorker, Why: "item-1", ForAll: true})
}

func keepsFields[T any](t *testing.T, want T) {
	t.Helper()
	body, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readJSON[T](httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(string(body))))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read %+v, %v, want %+v", got, err, want)
	}
}

func TestUnreadableLeaseNamesTheField(t *testing.T) {
	answer := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) }))
	t.Cleanup(server.Close)
	client := newTestClient(t, server.URL, "node-secret")
	for body, want := range map[string]string{
		`{"result":{"Leased":true,"WallCap":"hidden"}}`: `field "WallCap": expected a whole number of nanoseconds`,
		`<html>hidden</html>`:                           "not a teuet node response",
	} {
		answer = body
		_, err := client.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: nodeID})
		if !errors.Is(err, kernel.ErrUnreadable) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hidden") {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
	answer = `{"result":{"Leased":true,"WallCap":2000000000}}`
	pull, err := client.PullLease(t.Context(), kernel.PullLeaseRequest{NodeID: nodeID})
	if err != nil || pull.WallCap == nil || *pull.WallCap != 2*time.Second {
		t.Fatalf("wall cap = %v, %v", pull.WallCap, err)
	}
}
