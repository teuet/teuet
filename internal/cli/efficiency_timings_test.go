package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

func TestFormatEfficiencyViewTimingsAndActiveRun(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	view := domain.EfficiencyView{
		MetricDefVer: 1,
		Window:       domain.TimeRange{From: t0, To: t0.Add(24 * time.Hour)},
		TokenReport: &domain.TokenReport{
			Total: new(int64(100)),
			Stages: []domain.TokenGroup{{
				Name: "first_writing", Runs: 1,
				TokenTally:     domain.TokenTally{Tokens: new(int64(100))},
				WorkingSeconds: new(60.0), WaitingSeconds: new(1200.0),
			}},
			Expensive: []domain.ExpensiveRun{{
				ID: "run-1", Item: "d-1", Stage: "first_writing", Model: "m1",
				TokenTally:     domain.TokenTally{Tokens: new(int64(100))},
				WorkingSeconds: new(60.0), WaitingSeconds: new(1200.0),
			}},
		},
		CheckTimings: &domain.CheckTimings{
			TotalCheckSeconds:   10.0,
			SlowestChecks:       []domain.DurationShare{{Name: "suite", Runs: 2, WorkingSeconds: 8.0, Share: 0.8}},
			TotalPackageSeconds: 10.0,
			SlowestPackages:     []domain.DurationShare{{Name: "example.invalid/slow", Runs: 2, WorkingSeconds: 7.5, Share: 0.75}},
		},
	}
	out := formatEfficiencyView(view)
	for _, want := range []string{
		"WORKING", "WAITING", "60.0s", "1200.0s",
		"working=60.0s", "waiting=1200.0s",
		"Slowest checks", "suite", "80.0%",
		"Slowest packages", "example.invalid/slow", "75.0%",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("formatEfficiencyView missing %q in:\n%s", want, out)
		}
	}

	line := formatActiveRun(nodeagent.ActiveRun{
		RunID: "run-alice", DossierID: "d-bob", Role: "worker", Runtime: "claude",
		LeasedAt: t0,
	}, t0.Add(45*time.Second))
	if !strings.Contains(line, "working 45s") {
		t.Errorf("formatActiveRun = %q, want working 45s", line)
	}
}
