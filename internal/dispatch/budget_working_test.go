package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWallTimeLimitCountsWorkingTimeOnly(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)
	d := domain.Dossier{
		ID:     "d-alice",
		Budget: domain.Budget{WallCap: new(5 * time.Minute)},
	}
	t0 := now.Add(-30 * time.Minute)
	// Run 1: waited 10 minutes in the queue, worked 2 minutes.
	waited := domain.Run{
		ID: "run-waited", DossierID: &d.ID, Role: domain.RunWorker, LeaseEpoch: 1,
		QueuedAt: t0, LeasedAt: new(t0.Add(10 * time.Minute)), EndedAt: new(t0.Add(12 * time.Minute)),
		Outcome: new(domain.RunSucceeded),
	}
	// Run 2: cancelled in the queue after waiting 10 minutes (never leased -> 0 working time).
	cancelled := domain.Run{
		ID: "run-cancelled", DossierID: &d.ID, Role: domain.RunWorker, LeaseEpoch: 1,
		QueuedAt: t0, EndedAt: new(t0.Add(10 * time.Minute)),
		Outcome: new(domain.RunCancelled),
	}

	facts := NewBudgetFacts([]domain.Dossier{d}, []domain.Run{waited, cancelled}, now, "")
	if capReason := facts.Dossier(d).CapReached(d.Budget); capReason != "" {
		t.Fatalf("CapReached with 2m working / 20m waiting = %q, want empty", capReason)
	}

	// Run 3: worked 3 more minutes -> total working time reaches the 5m cap.
	more := domain.Run{
		ID: "run-more", DossierID: &d.ID, Role: domain.RunWorker, LeaseEpoch: 1,
		QueuedAt: t0.Add(12 * time.Minute), LeasedAt: new(t0.Add(15 * time.Minute)), EndedAt: new(t0.Add(18 * time.Minute)),
		Outcome: new(domain.RunSucceeded),
	}
	facts = NewBudgetFacts([]domain.Dossier{d}, []domain.Run{waited, cancelled, more}, now, "")
	if capReason := facts.Dossier(d).CapReached(d.Budget); capReason != "dossier wall-time cap reached" {
		t.Fatalf("CapReached at 5m working = %q, want dossier wall-time cap reached", capReason)
	}
}
