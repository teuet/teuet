package dispatch

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestTokenCapStopNamesCause(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	d := domain.Dossier{ID: "item", Handle: domain.Handle{Handle: "O1.KR1.W1"}, Budget: domain.Budget{TokensCap: new(int64(100))}}
	runs := []domain.Run{
		{ID: "check", Role: domain.RunVerifier},
		{ID: "merge", Role: domain.RunMerge},
		{ID: "stopped", Role: domain.RunWorker, TokensUnavailable: domain.TokensUnavailableInterrupted},
		{ID: "paid", Role: domain.RunWorker, Tokens: new(int64(99))},
		{ID: "review", Role: domain.RunReviewer},
		{ID: "work", Role: domain.RunWorker},
	}
	for i := range runs {
		runs[i].DossierID, runs[i].LeasedAt, runs[i].EndedAt = &d.ID, &now, &now
	}
	stop := func(runs []domain.Run) string {
		return NewBudgetFacts([]domain.Dossier{d}, runs, now, "").Dossier(d).CapReached(d.Budget)
	}
	if got := stop(runs[:4]); got != "" {
		t.Fatalf("under the cap with only an interruption and deterministic runs missing readings: %s", got)
	}
	const command = "teuet route O1.KR1.W1 --tokens-cap none"
	if got := stop(runs); !strings.Contains(got, "usage records missing for runs review, work") || !strings.Contains(got, command) {
		t.Fatalf("missing records: %s", got)
	}
	runs[3].Tokens = new(int64(101))
	if got := stop(runs); !strings.Contains(got, "token cap reached (101 of 100 tokens reported)") || !strings.Contains(got, command) {
		t.Fatalf("over the cap: %s", got)
	}
}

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
