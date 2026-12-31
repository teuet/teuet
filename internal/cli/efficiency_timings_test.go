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
		LandingToConfirmation: &domain.LandingToConfirmation{
			MedianSeconds: domain.Measured(300.0, t0), Confirmed: 3, Pending: 1,
		},
		ItemElapsed: &domain.ItemElapsed{
			Current: domain.ItemElapsedWindow{Confirmed: 2, Measured: 1,
				MedianSeconds: domain.Measured(80.0, t0),
				P90Seconds:    domain.Unavailable[float64]("fewer than 5 items with a recorded worker start", t0),
				Parts: []domain.ItemElapsedPart{
					{Name: "waiting", MedianSeconds: 20, TotalSeconds: 20},
					{Name: "merge", MedianSeconds: 0.3, TotalSeconds: 0.3},
				}},
			PriorUnavailable: "window has no fixed length",
		},
		TokenReport: &domain.TokenReport{
			Total: new(int64(100)),
			Stages: []domain.TokenGroup{{
				Name: "first_writing", Runs: 1,
				TokenTally: domain.TokenTally{Tokens: new(int64(100))},
			}},
			Expensive: []domain.ExpensiveRun{{
				ID: "run-1", Item: "d-1", Stage: "first_writing", Model: "m1",
				TokenTally:     domain.TokenTally{Tokens: new(int64(100))},
				WorkingSeconds: new(60.0), WaitingSeconds: new(1200.0),
			}},
		},
		TokenWaste: []domain.TokenWasteShare{{
			Owner: "alice", Total: 100, Waste: 40, Share: 40, FinishedRounds: 5,
			Parts: []domain.TokenWastePart{{Cause: "rounds repeated after rejected", Tokens: 40, Share: 40,
				Runs: []domain.TokenWasteRun{{Item: "d-1", Round: 1, RunID: "run-1", Tokens: 100, Waste: 40,
					ModelCalls: new(int64(10)), MedianTokensPerCall: new(int64(9)), BeforeFirstWrite: new(int64(20))}}}},
		}},
		CheckTimings: &domain.CheckTimings{
			TotalCheckSeconds:   10.0,
			SlowestChecks:       []domain.DurationShare{{Name: "suite", Runs: 2, WorkingSeconds: 8.0, Share: 0.8}},
			TotalPackageSeconds: 10.0,
			SlowestPackages:     []domain.DurationShare{{Name: "example.invalid/slow", Runs: 2, WorkingSeconds: 7.5, Share: 0.75}},
		},
	}
	out := formatEfficiencyView(view)
	compact := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{
		"Efficiency (def v1, 2026-12-10 10:00:00 to 2026-12-11 10:00:00 UTC)",
		"Landing to confirmation", "Median 300.0s (measured), 3 landings confirmed, 1 awaiting confirmation",
		"merge execution — 0.3s",
		"First worker start to first confirmation",
		"2 first confirmations", "1 without a recorded worker start", "Median 80.0s",
		"P90 unavailable (fewer than 5 items with a recorded worker start)",
		"Prior window: unavailable (window has no fixed length)", "waiting 20.0s",
		"working=60.0s", "waiting=1200.0s",
		"Slowest checks", "suite", "80.0%",
		"Slowest packages", "example.invalid/slow", "75.0%",
		"alice — Token waste, 24 h: 40.0% of tokens (40 of 100)",
		"rounds repeated after rejected: 40 tokens (40.0% of all tokens)",
		"d-1 round 1 (run run-1), 100 tokens (40 counted), 10 model calls, 9 median tokens per call, 20 tokens before first write",
	} {
		if !strings.Contains(compact, want) {
			t.Errorf("formatEfficiencyView missing %q in:\n%s", want, out)
		}
	}

	if strings.Count(out, "0.3s") != 1 {
		t.Errorf("merge duration should appear only in the total column: %s", out)
	}
	if strings.Contains(out, "kind median") {
		t.Errorf("formatEfficiencyView contains the removed kind median: %s", out)
	}

	line := formatActiveRun(nodeagent.ActiveRun{
		RunID: "run-alice", DossierID: "d-bob", Role: "worker", Runtime: "claude",
		LeasedAt: t0,
	}, t0.Add(45*time.Second))
	if !strings.Contains(line, "working 45s") {
		t.Errorf("formatActiveRun = %q, want working 45s", line)
	}
}

func TestFormatEfficiencyViewWindowHeader(t *testing.T) {
	wholeDays := formatEfficiencyView(domain.EfficiencyView{
		MetricDefVer: 8,
		Window: domain.TimeRange{
			From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			To:   time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC),
		},
	})
	if !strings.HasPrefix(wholeDays, "Efficiency (def v8, 2026-12-01 to 2026-12-29 UTC)\n") {
		t.Errorf("whole-day header = %q", strings.SplitN(wholeDays, "\n", 2)[0])
	}

	subMinute := formatEfficiencyView(domain.EfficiencyView{
		MetricDefVer: 8,
		Window: domain.TimeRange{
			From: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
			To:   time.Date(2026, 12, 31, 10, 0, 24, 0, time.UTC),
		},
	})
	if !strings.HasPrefix(subMinute, "Efficiency (def v8, 2026-12-31 10:00:00 to 2026-12-31 10:00:24 UTC)\n") {
		t.Errorf("sub-minute header = %q", strings.SplitN(subMinute, "\n", 2)[0])
	}
}
