package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

type alertAnswerKernel struct {
	*testKernel
	got kernel.AlertAnswerRequest
}

func (k *alertAnswerKernel) AnswerAlert(_ context.Context, _ domain.Principal, req kernel.AlertAnswerRequest) (domain.Alert, error) {
	k.got = req
	return domain.Alert{ID: req.AlertID, State: domain.AlertResolved}, nil
}

func TestAlertAnswerBindsIDAndCarriesReason(t *testing.T) {
	k := &alertAnswerKernel{testKernel: newTestKernel()}
	handler := newTestServer(t, Config{Service: k}).Handler(TransportHTTP)
	res := hit(handler, "POST", "/api/v1/alerts/alert-1/answer", "human-secret",
		`{"option":"accepted","reason":"The extra review was worth its cost.","action_token":"alert-answer"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", res.Code, res.Body)
	}
	want := kernel.AlertAnswerRequest{AlertID: "alert-1", Option: "accepted", Reason: "The extra review was worth its cost.", ActionToken: "alert-answer"}
	if k.got != want {
		t.Fatalf("L0 received %+v, want %+v", k.got, want)
	}
}
