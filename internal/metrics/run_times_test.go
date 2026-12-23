package metrics

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestDossierExecutionTotalsWorkingTime(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	waited := domain.Run{
		ID: "run-waited", Role: domain.RunWorker,
		QueuedAt: t0, LeasedAt: new(t0.Add(20 * time.Minute)), EndedAt: new(t0.Add(21 * time.Minute)),
	}
	cancelled := domain.Run{
		ID: "run-cancelled", Role: domain.RunWorker,
		QueuedAt: t0, EndedAt: new(t0.Add(15 * time.Minute)), Outcome: new(domain.RunCancelled),
	}

	wall, hasWall, _, _ := dossierExecutionTotals([]domain.Run{waited})
	if !hasWall || wall != 60 {
		t.Fatalf("waited run = (%v, %v), want (60, true)", wall, hasWall)
	}
	_, hasWall, _, _ = dossierExecutionTotals([]domain.Run{cancelled})
	if hasWall {
		t.Fatalf("cancelled-in-queue run should have no working time")
	}
	wall, hasWall, _, _ = dossierExecutionTotals([]domain.Run{cancelled, waited})
	if !hasWall || wall != 60 {
		t.Fatalf("cancelled + waited = (%v, %v), want (60, true)", wall, hasWall)
	}
}

func TestCheckTimingsSlowestAndShare(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	win := domain.TimeRange{From: t0, To: t0.Add(time.Hour)}
	probes := []domain.ProbeResult{
		{ID: "p1", CheckID: "suite", RecordedAt: t0.Add(time.Minute), DurationMs: new(int64(3000)),
			PackageDurations: map[string]int64{"example.invalid/slow": 2500, "example.invalid/fast": 500}},
		{ID: "p2", CheckID: "lint", RecordedAt: t0.Add(2 * time.Minute), DurationMs: new(int64(1000))},
		{ID: "p3", CheckID: "suite", RecordedAt: t0.Add(3 * time.Minute), DurationMs: new(int64(1000)),
			PackageDurations: map[string]int64{"example.invalid/slow": 1500, "example.invalid/fast": 500}},
		// Old row with no timing: ignored.
		{ID: "p4", CheckID: "old", RecordedAt: t0.Add(4 * time.Minute)},
		// Outside window: ignored.
		{ID: "p5", CheckID: "outside", RecordedAt: t0.Add(-time.Minute), DurationMs: new(int64(9000))},
	}
	got := checkTimings(probes, win)
	if got == nil {
		t.Fatal("checkTimings = nil, want timings")
	}
	if got.TotalCheckSeconds != 5.0 || len(got.SlowestChecks) != 2 {
		t.Fatalf("SlowestChecks = %+v (total=%v)", got.SlowestChecks, got.TotalCheckSeconds)
	}
	if got.SlowestChecks[0].Name != "suite" || got.SlowestChecks[0].WorkingSeconds != 4.0 || got.SlowestChecks[0].Share != 0.8 {
		t.Errorf("top check = %+v, want suite 4s 80%%", got.SlowestChecks[0])
	}
	if got.TotalPackageSeconds != 5.0 || len(got.SlowestPackages) != 2 {
		t.Fatalf("SlowestPackages = %+v (total=%v)", got.SlowestPackages, got.TotalPackageSeconds)
	}
	if got.SlowestPackages[0].Name != "example.invalid/slow" || got.SlowestPackages[0].WorkingSeconds != 4.0 || got.SlowestPackages[0].Share != 0.8 {
		t.Errorf("top package = %+v, want example.invalid/slow 4s 80%%", got.SlowestPackages[0])
	}
}
