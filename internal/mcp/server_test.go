package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
)

const (
	ownerID   = domain.ID("alice")
	nodeID    = domain.ID("node-1")
	runID     = domain.ID("run-1")
	dossierID = domain.ID("dossier-1")
)

func ptr[T any](v T) *T { return &v }

// fakeKernel is the fake L0 the stdio protocol drives through the real API package: it
// implements what the MCP tools and authentication need, and counts each call so a
// test can confirm a tool reaches its one endpoint and nothing beyond it.
type fakeKernel struct {
	kernel.Service
	auth               map[domain.Hash]domain.AuthenticatedPrincipal
	pullLeaseCalls     int
	pulledInstance     string
	heartbeatCalls     int
	recordReceiptCalls int
	openAskCalls       int
	nowCalls           int
	goalsViewCalls     int
	createDossierCalls int
	applySteerCalls    int
	answerAskCalls     int
	decideFindingCalls int
	// now is returned verbatim by the fake Now/NowAll, so a test can plant inbox findings
	// and a node list without reaching for the real kernel's queries.
	now domain.NowView
}

func newFakeKernel() *fakeKernel {
	principal := func(id domain.ID, kind domain.PrincipalKind) domain.AuthenticatedPrincipal {
		return domain.AuthenticatedPrincipal{Principal: domain.Principal{ID: id, Kind: kind}, Owner: ownerID}
	}
	return &fakeKernel{auth: map[domain.Hash]domain.AuthenticatedPrincipal{
		api.TokenHash("node-secret"):  principal(nodeID, domain.PrincipalNode),
		api.TokenHash("human-secret"): principal(ownerID, domain.PrincipalHuman),
	}}
}

func (f *fakeKernel) AuthenticateToken(_ context.Context, hash domain.Hash) (domain.AuthenticatedPrincipal, error) {
	auth, ok := f.auth[hash]
	if !ok {
		return auth, kernel.ErrForbidden
	}
	return auth, nil
}

func (f *fakeKernel) Members(context.Context) ([]domain.TeamMember, error) {
	return []domain.TeamMember{{ID: ownerID, Timezone: "UTC"}}, nil
}

func (f *fakeKernel) PullLease(_ context.Context, actor domain.Principal, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	f.pullLeaseCalls++
	f.pulledInstance = req.Instance
	if actor.Kind != domain.PrincipalNode {
		return kernel.PullLeaseResult{}, kernel.ErrForbidden
	}
	return kernel.PullLeaseResult{
		Leased: true,
		Run:    &domain.Run{ID: runID, DossierID: ptr(dossierID), NodeID: actor.ID, LeaseEpoch: 1},
		Brief:  "do the thing",
	}, nil
}

func (f *fakeKernel) Heartbeat(_ context.Context, actor domain.Principal, _ kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	f.heartbeatCalls++
	if actor.Kind != domain.PrincipalNode {
		return kernel.HeartbeatResult{}, kernel.ErrForbidden
	}
	return kernel.HeartbeatResult{}, nil
}

func (f *fakeKernel) RecordReceipt(_ context.Context, actor domain.Principal, req kernel.RunReceipt) (domain.Run, error) {
	f.recordReceiptCalls++
	if actor.Kind != domain.PrincipalNode && actor.Kind != domain.PrincipalRun {
		return domain.Run{}, kernel.ErrForbidden
	}
	return domain.Run{ID: req.RunID, LeaseEpoch: req.LeaseEpoch}, nil
}

func (f *fakeKernel) OpenAsk(_ context.Context, _ domain.Principal, req kernel.AskRequest) (domain.Ask, error) {
	f.openAskCalls++
	return domain.Ask{Kind: req.Kind, Question: req.Question, DossierIDs: req.DossierIDs}, nil
}

func (f *fakeKernel) Now(context.Context, domain.ID) (domain.NowView, error) {
	f.nowCalls++
	f.now.ContractVersion = domain.ReadContractVersion
	return f.now, nil
}

func (f *fakeKernel) NowAll(context.Context, domain.ID) (domain.NowView, error) {
	f.nowCalls++
	f.now.ContractVersion = domain.ReadContractVersion
	return f.now, nil
}

func (f *fakeKernel) GoalsView(context.Context) (domain.GoalsView, error) {
	f.goalsViewCalls++
	return domain.GoalsView{ContractVersion: domain.ReadContractVersion, AsOf: f.now.AsOf}, nil
}

func (f *fakeKernel) CreateDossier(_ context.Context, _ domain.Principal, draft domain.DossierDraft) (domain.Dossier, error) {
	f.createDossierCalls++
	return domain.Dossier{KRID: draft.KRID, Intent: domain.Intent{IntentDraft: draft.Intent}}, nil
}

func (f *fakeKernel) ApplySteer(_ context.Context, _ domain.Principal, req steer.Request) (steer.Result, error) {
	f.applySteerCalls++
	return steer.Result{Outcome: steer.Applied}, nil
}

func (f *fakeKernel) AnswerAsk(_ context.Context, _ domain.Principal, req kernel.AskAnswer) (domain.Ask, error) {
	f.answerAskCalls++
	return domain.Ask{ID: req.AskID, AnswerOption: &req.Option}, nil
}

func (f *fakeKernel) DecideFinding(_ context.Context, _ domain.Principal, req kernel.DecideFindingRequest) (domain.AuditFinding, error) {
	f.decideFindingCalls++
	return domain.AuditFinding{ID: req.FindingID, State: req.Action}, nil
}

// newFakeServer spins the real API package over fk and returns an authenticated client for token.
func newFakeServer(t *testing.T, fk *fakeKernel, token string) *api.Client {
	t.Helper()
	srv, err := api.NewServer(api.Config{Service: fk})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler(api.TransportHTTP))
	t.Cleanup(ts.Close)
	client, err := api.NewClient(api.ClientConfig{BaseURL: ts.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// rpcLine builds one newline-terminated JSON-RPC 2.0 request line.
func rpcLine(t *testing.T, id int, method string, params any) string {
	t.Helper()
	req := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id,omitempty"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

type rawResponse struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type toolCallParsed struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError"`
}

// driveStdio feeds requests through server.Serve and returns one parsed response per line
// written back, in order: exactly how a real MCP client drives the stdio transport.
func driveStdio(t *testing.T, server *Server, requests string) []rawResponse {
	t.Helper()
	var out bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(requests), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var responses []rawResponse
	scanner := bufio.NewScanner(&out)
	for scanner.Scan() {
		var r rawResponse
		if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
			t.Fatalf("decode response line %q: %v", scanner.Text(), err)
		}
		responses = append(responses, r)
	}
	return responses
}

func toolResult(t *testing.T, r rawResponse) toolCallParsed {
	t.Helper()
	if r.Error != nil {
		t.Fatalf("tools/call returned a protocol error: %+v", r.Error)
	}
	var result toolCallParsed
	if err := json.Unmarshal(r.Result, &result); err != nil {
		t.Fatalf("decode tools/call result: %v", err)
	}
	return result
}

// TestMCPNodeToolsLeaseHeartbeatSubmit drives next_item, heartbeat, and submit over the stdio
// protocol against a node-scoped token and checks each round trip lands on the fake L0.
func TestMCPNodeToolsLeaseHeartbeatSubmit(t *testing.T) {
	fk := newFakeKernel()
	client := newFakeServer(t, fk, "node-secret")
	server, err := NewServer(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}

	requests := rpcLine(t, 1, "tools/call", map[string]any{"name": "next_item", "arguments": map[string]any{"Instance": "node-process"}}) +
		rpcLine(t, 2, "tools/call", map[string]any{"name": "heartbeat", "arguments": map[string]any{
			"Leases": []map[string]any{{"RunID": runID, "LeaseEpoch": 1}},
		}}) +
		rpcLine(t, 3, "tools/call", map[string]any{"name": "submit", "arguments": map[string]any{
			"RunID": runID, "LeaseEpoch": 1, "Outcome": "succeeded",
		}})

	responses := driveStdio(t, server, requests)
	if len(responses) != 3 {
		t.Fatalf("got %d responses, want 3: %+v", len(responses), responses)
	}

	lease := toolResult(t, responses[0])
	if lease.IsError || !strings.Contains(lease.Content[0].Text, string(runID)) {
		t.Fatalf("next_item did not lease the fake run: %+v", lease)
	}
	if fk.pulledInstance != "" {
		t.Fatalf("next_item pulled as the node process %q", fk.pulledInstance)
	}
	heartbeat := toolResult(t, responses[1])
	if heartbeat.IsError {
		t.Fatalf("heartbeat failed: %+v", heartbeat)
	}
	submit := toolResult(t, responses[2])
	if submit.IsError || !strings.Contains(submit.Content[0].Text, string(runID)) {
		t.Fatalf("submit did not record the receipt: %+v", submit)
	}

	if fk.pullLeaseCalls != 1 || fk.heartbeatCalls != 1 || fk.recordReceiptCalls != 1 {
		t.Fatalf("unexpected call counts: lease=%d heartbeat=%d receipt=%d",
			fk.pullLeaseCalls, fk.heartbeatCalls, fk.recordReceiptCalls)
	}
}

// TestMCPToolsMapToSingleEndpoints confirms each node tool reaches exactly one fake-L0 method,
// and only that one: the thin-translator contract (SPEC goal O8.KR1 requirement 3).
func TestMCPToolsMapToSingleEndpoints(t *testing.T) {
	cases := []struct {
		tool    string
		args    map[string]any
		counter func(*fakeKernel) int
	}{
		{"next_item", map[string]any{}, func(f *fakeKernel) int { return f.pullLeaseCalls }},
		{"heartbeat", map[string]any{}, func(f *fakeKernel) int { return f.heartbeatCalls }},
		{"submit", map[string]any{"RunID": runID, "LeaseEpoch": 1, "Outcome": "succeeded"}, func(f *fakeKernel) int { return f.recordReceiptCalls }},
	}
	for _, c := range cases {
		t.Run(c.tool, func(t *testing.T) {
			fk := newFakeKernel()
			client := newFakeServer(t, fk, "node-secret")
			server, err := NewServer(context.Background(), client)
			if err != nil {
				t.Fatal(err)
			}
			responses := driveStdio(t, server, rpcLine(t, 1, "tools/call", map[string]any{"name": c.tool, "arguments": c.args}))
			result := toolResult(t, responses[0])
			if result.IsError {
				t.Fatalf("%s returned an error: %+v", c.tool, result)
			}
			total := fk.pullLeaseCalls + fk.heartbeatCalls + fk.recordReceiptCalls + fk.openAskCalls
			if total != 1 || c.counter(fk) != 1 {
				t.Fatalf("%s: want exactly one call to its own endpoint, got lease=%d heartbeat=%d receipt=%d ask=%d",
					c.tool, fk.pullLeaseCalls, fk.heartbeatCalls, fk.recordReceiptCalls, fk.openAskCalls)
			}
		})
	}
}

func TestSetupDocumentsAvailableNodeMCPTools(t *testing.T) {
	raw, digest, err := api.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	fk := newFakeKernel()
	fk.auth[digest] = domain.AuthenticatedPrincipal{
		Principal: domain.Principal{ID: nodeID, Kind: domain.PrincipalNode}, Owner: ownerID,
	}
	server, err := NewServer(t.Context(), newFakeServer(t, fk, raw))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "SETUP.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	_, section, found := strings.Cut(doc, "## Use teuet from your agent\n")
	if !found {
		t.Fatal("setup guide has no agent section")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	if !strings.Contains(section, "teuet mcp") || !strings.Contains(strings.ToLower(section), "mcp client") {
		t.Fatal("setup guide does not describe configuring an MCP client")
	}
	_, verify, found := strings.Cut(section, "**Verify:**")
	if !found {
		t.Fatal("setup guide has no MCP verification step")
	}
	var documented []string
	for _, match := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(verify, -1) {
		documented = append(documented, match[1])
	}
	got := listedTools(t, server)
	slices.Sort(documented)
	slices.Sort(got)
	if !slices.Equal(documented, got) {
		t.Fatalf("setup documents %v, node tools/list returned %v", documented, got)
	}
}
