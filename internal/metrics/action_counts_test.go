package metrics

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestActionCountsByKindAndSource(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	win := domain.TimeRange{From: base.Add(-time.Hour), To: base.Add(time.Hour)}
	l3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	l2 := domain.Principal{ID: "run-coord", Kind: domain.PrincipalRun}
	sys := domain.Principal{ID: "l0", Kind: domain.PrincipalKernel}

	retry := "retry"
	asks := []domain.Ask{
		{ID: "ask-restart", RootCauseKey: domain.AboutReworkCap.Key("d-1"), AnswerOption: &retry},
		{ID: "ask-replay", RootCauseKey: "merge_remote_refused:d-2", AnswerOption: &retry},
	}
	actions := []domain.AuditRow{
		// Order: 2 supervisor, 1 L2
		{At: base, Actor: l3, Kind: domain.EventDependencyChanged},
		{At: base, Actor: l3, Kind: domain.EventDossierFirstSet},
		{At: base, Actor: l2, Kind: domain.EventDependencyChanged},
		// Runtime: 1 supervisor, 1 L2, 1 rules
		{At: base, Actor: l3, Kind: domain.EventDossierSteered, Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "required_capabilities"}}}},
		{At: base, Actor: l2, Kind: domain.EventDossierSteered, Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "min_model_tier"}}}},
		{At: base, Actor: sys, Kind: domain.EventRunFailover},
		// Restart: 2 supervisor (reactivate steer + retry ask), 3 L2 (restart, patch, redesign), 2 rules (resumed + requeued)
		{At: base, Actor: l3, Kind: domain.EventDossierSteered, Detail: domain.EventDetail{ReasonCode: string(domain.SteerReactivate)}},
		{At: base, Actor: l3, Kind: domain.EventAskAnswered, EntityID: "ask-restart"},
		{At: base, Actor: l2, Kind: domain.EventRunRevoked, Detail: domain.EventDetail{ReasonCode: "coordinator_restart"}},
		{At: base, Actor: l2, Kind: domain.EventRunRevoked, Detail: domain.EventDetail{ReasonCode: "coordinator_patch"}},
		{At: base, Actor: l2, Kind: domain.EventRunRevoked, Detail: domain.EventDetail{ReasonCode: "coordinator_redesign"}},
		{At: base, Actor: sys, Kind: domain.EventRuleApplied, Detail: domain.EventDetail{ReasonCode: "worker_stopped:resumed"}},
		{At: base, Actor: sys, Kind: domain.EventRuleApplied, Detail: domain.EventDetail{ReasonCode: "run_silent:requeued"}},
		// Replay: 1 supervisor (merge_remote_refused retry ask), 1 L2 (close_check), 1 rules (merge_conflict:replayed)
		{At: base, Actor: l3, Kind: domain.EventAskAnswered, EntityID: "ask-replay"},
		{At: base, Actor: l2, Kind: domain.EventL2Decision, Detail: domain.EventDetail{ReasonCode: string(domain.CoordCloseCheck)}},
		{At: base, Actor: sys, Kind: domain.EventRuleApplied, Detail: domain.EventDetail{ReasonCode: "merge_conflict:replayed"}},
		// Outside window: must not be counted
		{At: base.Add(-2 * time.Hour), Actor: l3, Kind: domain.EventDependencyChanged},
	}

	got := actionCounts(actions, asks, win)
	want := []domain.ActionCounts{
		{Kind: "order", Supervisor: 2, L2: 1, Rules: 0},
		{Kind: "runtime", Supervisor: 1, L2: 1, Rules: 1},
		{Kind: "restart", Supervisor: 2, L2: 3, Rules: 2},
		{Kind: "replay", Supervisor: 1, L2: 1, Rules: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("len(actionCounts) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d (%s) = %+v, want %+v", i, want[i].Kind, got[i], want[i])
		}
	}
}
