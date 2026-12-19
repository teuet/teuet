package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
)

type attentionKernel struct {
	*fakeKernel
	view domain.AttentionView
}

func (k attentionKernel) AttentionView(context.Context, domain.Principal, domain.ID) (domain.AttentionView, error) {
	return k.view, nil
}

func TestMCPAttentionSingleViewRead(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ask := domain.AttentionItem{
		Kind: domain.AttentionAsk, AskID: "ask-1", AskKind: domain.AskAuthorization,
		Question: "Approve deployment?", Options: []string{"approve", "hold"},
		Since: now, Deadline: ptr(now.Add(time.Hour)),
	}
	hold := domain.AttentionItem{Kind: domain.AttentionConflict, DossierID: dossierID, Summary: "Merge held"}
	alert := domain.AttentionItem{Kind: domain.AttentionFinding, FindingID: "finding-1", Summary: "Review failed", OpenFindings: 1}
	view := domain.AttentionView{
		ContractVersion: domain.ReadContractVersion, AsOf: now,
		Items: []domain.AttentionItem{ask, hold, alert},
		Owner: []domain.AttentionItem{ask}, L3: []domain.AttentionItem{hold, alert},
		Reminders: []string{"Review pool configuration"},
	}
	handler := attentionAPI(t, attentionKernel{newFakeKernel(), view})
	var calls, reads atomic.Int32
	l0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == http.MethodGet && r.URL.RequestURI() == "/api/v1/views/attention" {
			reads.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(l0.Close)
	for _, token := range []string{"human-secret", "l3-secret"} {
		t.Run(token, func(t *testing.T) {
			server := attentionServer(t, l0.URL, token)
			beforeCalls, beforeReads := calls.Load(), reads.Load()
			response := driveStdio(t, server, attentionCall(t))[0]
			result := toolResult(t, response)
			if result.IsError || len(result.Content) != 1 {
				t.Fatalf("attention result = %+v", result)
			}
			want, err := json.Marshal(view)
			if err != nil {
				t.Fatal(err)
			}
			if got := result.Content[0].Text; got != string(want) {
				t.Errorf("attention result = %s, want %s", got, want)
			}
			if total, attention := calls.Load()-beforeCalls, reads.Load()-beforeReads; total != 1 || attention != 1 {
				t.Errorf("attention made %d HTTP calls, %d to GET /api/v1/views/attention, want 1 each", total, attention)
			}
		})
	}
}

func TestMCPAttentionDeniedForNodeAndRun(t *testing.T) {
	l0 := httptest.NewServer(attentionAPI(t, attentionKernel{fakeKernel: newFakeKernel()}))
	t.Cleanup(l0.Close)
	// Confirm the tool exists for an authorized credential before testing denial.
	if !slices.Contains(listedTools(t, attentionServer(t, l0.URL, "human-secret")), "attention") {
		t.Error("human tools/list is missing attention")
	}
	for _, token := range []string{"node-secret", "run-secret"} {
		t.Run(token, func(t *testing.T) {
			server := attentionServer(t, l0.URL, token)
			if slices.Contains(listedTools(t, server), "attention") {
				t.Error("tools/list advertises attention")
			}
			response := driveStdio(t, server, attentionCall(t))[0]
			if got := response.Error; got == nil || got.Code != -32001 || got.Message != "permission denied: attention" {
				t.Errorf("attention error = %+v, want MCP permission denied", got)
			}
		})
	}
}

func attentionAPI(t *testing.T, k attentionKernel) http.Handler {
	t.Helper()
	k.auth[api.TokenHash("l3-secret")] = domain.AuthenticatedPrincipal{
		Principal: domain.Principal{ID: "bob", Kind: domain.PrincipalL3}, Owner: ownerID,
	}
	k.auth[api.TokenHash("run-secret")] = domain.AuthenticatedPrincipal{
		Principal: domain.Principal{ID: runID, Kind: domain.PrincipalRun}, Owner: ownerID,
		Scope: domain.TokenScope{RunID: ptr(runID), DossierID: ptr(dossierID), LeaseEpoch: ptr(int64(1))},
	}
	srv, err := api.NewServer(api.Config{Service: k})
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler(api.TransportHTTP)
}

func attentionServer(t *testing.T, url, token string) *Server {
	t.Helper()
	client, err := api.NewClient(api.ClientConfig{BaseURL: url, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func attentionCall(t *testing.T) string {
	t.Helper()
	return rpcLine(t, 1, "tools/call", map[string]any{"name": "attention", "arguments": struct{}{}})
}
