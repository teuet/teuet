package mcp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

func listedTools(t *testing.T, server *Server) []string {
	t.Helper()
	response := driveStdio(t, server, rpcLine(t, 1, "tools/list", nil))[0]
	if response.Error != nil {
		t.Fatal(response.Error)
	}
	var result toolsListResult
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestMCPToolsMatchEffectiveRightsPerKind(t *testing.T) {
	cases := []struct {
		name  string
		kind  domain.PrincipalKind
		scope domain.TokenScope
		want  []string
	}{
		{"human", domain.PrincipalHuman, domain.TokenScope{}, []string{"progress", "attention", "dispatch", "steer", "answer", "findings", "node_health"}},
		{"l3", domain.PrincipalL3, domain.TokenScope{}, []string{"progress", "attention", "dispatch", "steer", "answer", "findings", "node_health"}},
		{"headless", domain.PrincipalL3, domain.TokenScope{HeadlessL3: true}, []string{"progress", "attention", "steer", "findings", "node_health"}},
		{"viewer", domain.PrincipalViewer, domain.TokenScope{}, []string{"progress", "attention", "node_health"}},
		{"node", domain.PrincipalNode, domain.TokenScope{}, []string{"next_item", "heartbeat", "submit"}},
		{"run", domain.PrincipalRun, domain.TokenScope{RunID: ptr(runID), DossierID: ptr(dossierID), LeaseEpoch: ptr(int64(1))}, []string{"submit"}},
	}
	calls := []struct {
		name string
		args map[string]any
	}{
		{"progress", nil},
		{"progress", map[string]any{"view": "goals"}},
		{"dispatch", map[string]any{"kr_id": "kr-1", "owner": ownerID, "intent": map[string]any{"goal": "do it"}}},
		{"steer", map[string]any{"DossierID": dossierID, "Kind": "info"}},
		{"answer", map[string]any{"AskID": "ask-1", "Option": "approve"}},
		{"findings", nil},
		{"findings", map[string]any{"FindingID": "finding-1", "Action": domain.FindingAcknowledged}},
		{"node_health", nil},
		{"next_item", nil},
		{"heartbeat", nil},
		{"submit", map[string]any{"RunID": runID, "LeaseEpoch": 1, "Outcome": "succeeded"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fk := newFakeKernel()
			const token = "test-secret"
			fk.auth[api.TokenHash(token)] = domain.AuthenticatedPrincipal{
				Principal: domain.Principal{ID: runID, Kind: tc.kind}, Scope: tc.scope, Owner: ownerID,
			}
			server, err := NewServer(t.Context(), newFakeServer(t, fk, token))
			if err != nil {
				t.Fatal(err)
			}
			if got := listedTools(t, server); !slices.Equal(got, tc.want) {
				t.Errorf("tools/list = %v, want %v", got, tc.want)
			}
			for _, call := range calls {
				req := rpcLine(t, 1, "tools/call", map[string]any{"name": call.name, "arguments": call.args})
				response := driveStdio(t, server, req)[0]
				if slices.Contains(tc.want, call.name) {
					if response.Error != nil {
						t.Errorf("%s: unexpected protocol error %+v", call.name, response.Error)
					} else if result := toolResult(t, response); result.IsError {
						t.Errorf("%s: tool failed: %+v", call.name, result)
					}
				} else if response.Error == nil || response.Error.Message != "permission denied: "+call.name {
					t.Errorf("%s: expected MCP permission error, got %+v", call.name, response)
				}
			}
		})
	}
}

func TestMCPNodeHasNoAskTool(t *testing.T) {
	fk := newFakeKernel()
	server, err := NewServer(t.Context(), newFakeServer(t, fk, "node-secret"))
	if err != nil {
		t.Fatal(err)
	}
	names := listedTools(t, server)
	for _, name := range []string{"ask", "open_ask"} {
		if slices.Contains(names, name) {
			t.Errorf("node tools/list advertises %s", name)
		}
		response := driveStdio(t, server, rpcLine(t, 1, "tools/call", map[string]any{
			"name": name, "arguments": map[string]any{"Question": "Can I proceed?"},
		}))[0]
		if got := response.Error; got == nil || got.Code != -32001 || got.Message != "permission denied: "+name {
			t.Errorf("node %s error = %+v, want MCP permission denied", name, got)
		}
	}
	if fk.openAskCalls != 0 {
		t.Errorf("node reached the L0 Ask writer %d times", fk.openAskCalls)
	}
}

func TestMCPNoIdentityInferenceFromDenial(t *testing.T) {
	l0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"forbidden","code":"forbidden"}`, http.StatusForbidden)
	}))
	defer l0.Close()
	client, err := api.NewClient(api.ClientConfig{BaseURL: l0.URL, Token: "test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(t.Context(), client)
	if server != nil || !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("denied discovery yielded server=%v, err=%v, want forbidden", server, err)
	}
}
