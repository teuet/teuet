package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// findingKernel records the decision the finding route hands to L0.
type findingKernel struct {
	*testKernel
	got []kernel.DecideFindingRequest
}

func (f *findingKernel) DecideFinding(_ context.Context, _ domain.Principal, req kernel.DecideFindingRequest) (domain.AuditFinding, error) {
	f.got = append(f.got, req)
	return domain.AuditFinding{ID: req.FindingID, State: req.Action}, nil
}

// The portal acknowledges or dismisses a finding with an action token; the route binds the path ID and passes the
// token, action and reason through to L0, which replays (principal, token) to the original decision.
func TestFindingDecideCarriesTheActionToken(t *testing.T) {
	fk := &findingKernel{testKernel: newTestKernel()}
	handler := newTestServer(t, Config{Service: fk}).Handler(TransportHTTP)
	for _, body := range []string{
		`{"finding_id":"f-1","action":"acknowledged","action_token":"portal:a"}`,
		`{"finding_id":"f-1","action":"dismissed","reason":"known noise","action_token":"portal:b"}`,
	} {
		if res := hit(handler, "POST", "/api/v1/findings/f-1/decide", "human-secret", body); res.Code != http.StatusOK {
			t.Fatalf("HTTP %d: %s", res.Code, res.Body)
		}
	}
	want := []kernel.DecideFindingRequest{
		{FindingID: "f-1", Action: domain.FindingAcknowledged, ActionToken: "portal:a"},
		{FindingID: "f-1", Action: domain.FindingDismissed, Reason: "known noise", ActionToken: "portal:b"},
	}
	if len(fk.got) != len(want) || fk.got[0] != want[0] || fk.got[1] != want[1] {
		t.Fatalf("L0 received %+v, want %+v", fk.got, want)
	}
}
