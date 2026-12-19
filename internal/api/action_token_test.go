package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// actionKernel answers the token lookup for exactly one (principal, token) pair.
type actionKernel struct{ *testKernel }

func (actionKernel) ActionResult(_ context.Context, actor domain.Principal, token string) (kernel.ActionResult, error) {
	if actor.ID != ownerID || token != "portal:known" {
		return kernel.ActionResult{}, nil
	}
	return kernel.ActionResult{Found: true, Kind: "ask.answered", EntityKind: domain.EntityAsk, EntityID: "ask-1"}, nil
}

func TestActionTokenLookupIsScopedToTheCaller(t *testing.T) {
	handler := newTestServer(t, Config{Service: actionKernel{newTestKernel()}}).Handler(TransportHTTP)
	for _, test := range []struct {
		name, token, path string
		status            int
		found             bool
	}{
		{"known token", "human-secret", "/api/v1/actions/portal:known", 200, true},
		{"unknown token is empty", "human-secret", "/api/v1/actions/portal:other", 200, false},
		{"another principal sees nothing", "l3-secret", "/api/v1/actions/portal:known", 200, false},
		{"runs cannot look up", "run-secret", "/api/v1/actions/portal:known", 403, false},
		{"anonymous refused", "", "/api/v1/actions/portal:known", 401, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := hit(handler, "GET", test.path, test.token, "")
			if res.Code != test.status {
				t.Fatalf("HTTP %d, want %d: %s", res.Code, test.status, res.Body)
			}
			if test.status != 200 {
				return
			}
			var got kernel.ActionResult
			if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil || got.Found != test.found {
				t.Fatalf("lookup = %+v (%v), want found=%v", got, err, test.found)
			}
		})
	}
}

func TestActionTokenAcceptedOnActionRoutes(t *testing.T) {
	handler := newTestServer(t, Config{Service: newTestKernel()}).Handler(TransportHTTP)
	for _, test := range []struct{ name, path, body string }{
		{"answer", "/api/v1/asks/one/answer", `{"option":"yes","action_token":"portal:t"}`},
		{"steer", "/api/v1/dossiers/dossier-1/steer", `{"kind":"append_only","scope":"info","action_token":"portal:t"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if res := hit(handler, "POST", test.path, "human-secret", test.body); res.Code != http.StatusOK {
				t.Fatalf("HTTP %d: %s", res.Code, res.Body)
			}
		})
	}
}
