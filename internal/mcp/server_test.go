package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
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
// implements only what the node tools and GET /api/v1/auth/me need, and counts each call so a
// test can confirm a tool reaches its one endpoint and nothing beyond it.
type fakeKernel struct {
	kernel.Service
	auth               map[domain.Hash]domain.AuthenticatedPrincipal
	pullLeaseCalls     int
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
	if actor.Kind != domain.PrincipalNode {
		return domain.Run{}, kernel.ErrForbidden
	}
	return domain.Run{ID: req.RunID, LeaseEpoch: req.LeaseEpoch}, nil
}

func (f *fakeKernel) OpenAsk(_ context.Context, _ domain.Principal, req kernel.AskRequest) (domain.Ask, error) {
	f.openAskCalls++
	return domain.Ask{Kind: req.Kind, Question: req.Question, DossierIDs: req.DossierIDs}, nil
}

func (f *fakeKernel) Now(context.Context) (domain.NowView, error) {
	f.nowCalls++
	return f.now, nil
}

func (f *fakeKernel) NowAll(context.Context) (domain.NowView, error) {
	f.nowCalls++
	return f.now, nil
}

func (f *fakeKernel) GoalsView(context.Context) (domain.GoalsView, error) {
	f.goalsViewCalls++
	return domain.GoalsView{AsOf: f.now.AsOf}, nil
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

	requests := rpcLine(t, 1, "tools/call", map[string]any{"name": "next_item", "arguments": map[string]any{}}) +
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

// TestMCPScopesToolsByToken confirms a node token's tools/list carries the four node tools and a
// human token's carries none of them (SPEC goal O8.KR1 requirement 2).
func TestMCPScopesToolsByToken(t *testing.T) {
	fk := newFakeKernel()

	nodeServer, err := NewServer(context.Background(), newFakeServer(t, fk, "node-secret"))
	if err != nil {
		t.Fatal(err)
	}
	humanServer, err := NewServer(context.Background(), newFakeServer(t, fk, "human-secret"))
	if err != nil {
		t.Fatal(err)
	}

	list := func(t *testing.T, server *Server) []string {
		t.Helper()
		responses := driveStdio(t, server, rpcLine(t, 1, "tools/list", nil))
		if len(responses) != 1 || responses[0].Error != nil {
			t.Fatalf("tools/list: %+v", responses)
		}
		var result toolsListResult
		if err := json.Unmarshal(responses[0].Result, &result); err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(result.Tools))
		for i, tool := range result.Tools {
			names[i] = tool.Name
		}
		return names
	}

	nodeTools := list(t, nodeServer)
	want := []string{"next_item", "heartbeat", "submit", "ask"}
	if len(nodeTools) != len(want) {
		t.Fatalf("node tools/list = %v, want %v", nodeTools, want)
	}
	for i, name := range want {
		if nodeTools[i] != name {
			t.Fatalf("node tools/list = %v, want %v", nodeTools, want)
		}
	}

	humanTools := list(t, humanServer)
	wantHuman := []string{"progress", "dispatch", "steer", "answer", "findings", "node_health"}
	if len(humanTools) != len(wantHuman) {
		t.Fatalf("human tools/list = %v, want %v", humanTools, wantHuman)
	}
	for i, name := range wantHuman {
		if humanTools[i] != name {
			t.Fatalf("human tools/list = %v, want %v", humanTools, wantHuman)
		}
	}
	for _, name := range nodeTools {
		if slices.Contains(humanTools, name) {
			t.Fatalf("human tools/list = %v, must not carry any node tool (%s)", humanTools, name)
		}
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
		{"ask", map[string]any{"Kind": "authorization", "Question": "proceed?", "DossierIDs": []domain.ID{dossierID}}, func(f *fakeKernel) int { return f.openAskCalls }},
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

// TestSetupDocsHaveMCPSection checks docs/SETUP.md documents `teuet mcp` and its four tools
// (SPEC goal O8.KR1 requirement 4), so onboarding a desktop or IDE agent has a written recipe.
func TestSetupDocsHaveMCPSection(t *testing.T) {
	path := filepath.Join("..", "..", "docs", "SETUP.md") // go test runs in this package's directory
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	doc := string(data)
	if !strings.Contains(doc, "teuet mcp") {
		t.Error("docs/SETUP.md does not mention `teuet mcp`")
	}
	for _, tool := range []string{"next_item", "heartbeat", "submit", "ask"} {
		if !strings.Contains(doc, tool) {
			t.Errorf("docs/SETUP.md does not mention the %q tool", tool)
		}
	}
	if !strings.Contains(strings.ToLower(doc), "mcp client") {
		t.Error("docs/SETUP.md does not describe configuring an MCP client")
	}
}
