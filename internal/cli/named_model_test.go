package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

func TestRouteCommandNotesNamedModelPrecedence(t *testing.T) {
	high := domain.TierHigh
	l0 := &routes{
		dossiers: map[domain.ID]domain.Dossier{"d-1": {ID: "d-1", Rev: 2, MinModelTier: &high}},
		steerResult: steer.Result{
			Outcome:    steer.Applied,
			OldRouting: &steer.Routing{Tier: &high},
			NewRouting: &steer.Routing{Capabilities: []string{"codex/gpt-5-nano"}, Tier: &high},
		},
	}
	parsed, err := parseOperator([]string{"route", "d-1", "codex/gpt-5-nano", "--text"})
	if err != nil {
		t.Fatalf("parseOperator: %v", err)
	}
	out, err := parsed.run(t.Context(), &operator{l0: l0, actor: testActor, clock: fixedClock{}}, "")
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if !strings.Contains(out.text, "Named model codex/gpt-5-nano takes precedence over minimum tier high and difficulty tier.") {
		t.Fatalf("route output = %q, want precedence line", out.text)
	}
}

func TestFormatDossierViewShowsUnlistedTierCostAndUnknownModelReason(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	model := "gpt-99"
	view := dossierJSON{
		DossierView: domain.DossierView{
			AsOf: now,
			Dossier: domain.Dossier{
				ID: "d-unlisted", State: domain.DossierRunning, WaitingOn: domain.WaitL3,
				Intent: domain.Intent{Title: "Try unlisted", Goal: "Run gpt-99", Rev: 1},
			},
			Cost: domain.Unavailable[float64]("unlisted_model", now),
			Wait: &domain.DossierWait{
				WaitingOn: domain.WaitL3,
				Detail:    &domain.WaitDetail{Token: "codex does not know the model gpt-99: The model 'gpt-99' does not exist."},
			},
		},
		Runs: []runJSON{encodeRun(domain.Run{
			ID: "r-1", Role: domain.RunWorker, Runtime: "codex", Model: &model, NodeID: "node-1", LeaseEpoch: 1, QueuedAt: now, LeasedAt: &now,
		}, now)},
	}
	text := formatDossierView(view, now)
	for _, want := range []string{
		"Cost:       unavailable (unlisted_model)",
		"tier=unavailable (unlisted model)",
		"cost=unavailable (unlisted model)",
		"Reason:     codex does not know the model gpt-99: The model 'gpt-99' does not exist.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("formatDossierView missing %q in:\n%s", want, text)
		}
	}
}
