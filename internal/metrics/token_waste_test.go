package metrics

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type wasteLedger struct {
	dossiers []domain.Dossier
	runs     []domain.Run
	at       time.Time
}

func newWasteLedger() *wasteLedger {
	return &wasteLedger{at: time.Date(2030, 1, 15, 12, 0, 0, 0, time.UTC)}
}

func (l *wasteLedger) item(owner, name string, state domain.DossierState) domain.ID {
	d := domain.Dossier{ID: domain.ID(name), Owner: domain.ID(owner), State: state}
	d.Handle.Handle = name
	if state == domain.DossierConfirmed {
		d.ConfirmedAt = new(l.at.Add(-time.Hour))
	}
	l.dossiers = append(l.dossiers, d)
	return d.ID
}

func (l *wasteLedger) run(item domain.ID, role domain.RunRole, cause domain.RunCause, outcome domain.RunOutcome, tokens int64) *domain.Run {
	queued := l.at.Add(-2*time.Hour + time.Duration(len(l.runs))*time.Second)
	r := domain.Run{ID: domain.ID(fmt.Sprintf("run-%03d", len(l.runs))), DossierID: &item, Role: role, Cause: cause,
		QueuedAt: queued, LeasedAt: &queued, EndedAt: &queued, Outcome: &outcome}
	if tokens >= 0 {
		r.Tokens = &tokens
	}
	l.runs = append(l.runs, r)
	return &l.runs[len(l.runs)-1]
}

func (l *wasteLedger) alerts() map[string]domain.Alert {
	byRoot := map[string]domain.Alert{}
	for _, a := range NewTokenWaste(l.dossiers, l.runs, l.at).Alerts() {
		byRoot[a.RootCauseKey] = a
	}
	return byRoot
}

func wantText(t *testing.T, got string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(got, part) {
			t.Fatalf("got %q, want %q in it", got, part)
		}
	}
}

func TestTokenWasteShare(t *testing.T) {
	const worker, reviewer = domain.RunWorker, domain.RunReviewer
	for _, tc := range []struct {
		name  string
		cause string
		add   func(l *wasteLedger, item domain.ID, tokens int64)
	}{
		{"repeated round", "after failed check", func(l *wasteLedger, item domain.ID, n int64) {
			l.run(item, worker, domain.RunCauseFailedCheck, domain.RunSucceeded, n)
		}},
		{"repeated review", "repeated reviews", func(l *wasteLedger, item domain.ID, n int64) {
			l.run(item, reviewer, domain.RunCauseFirst, domain.RunSucceeded, n)
		}},
		{"no result", "without a result", func(l *wasteLedger, item domain.ID, n int64) {
			l.run(item, worker, domain.RunCauseFirst, domain.RunFailed, n)
		}},
	} {
		for tokens, open := range map[int64]bool{150: false, 151: true} {
			t.Run(fmt.Sprintf("%s %d", tc.name, tokens), func(t *testing.T) {
				l := newWasteLedger()
				item := l.item("alice", "T-1", domain.DossierRunning)
				l.run(item, worker, domain.RunCauseFirst, domain.RunSucceeded, 1000-tokens)
				l.run(item, reviewer, domain.RunCauseFirst, domain.RunSucceeded, 0)
				l.run(item, worker, domain.RunCauseInterrupted, domain.RunSucceeded, 0)
				l.run(item, worker, domain.RunCauseInterrupted, domain.RunSucceeded, 0)
				tc.add(l, item, tokens)
				alert, ok := l.alerts()["token_waste:share:alice"]
				if ok != open {
					t.Fatalf("alert open = %v, want %v", ok, open)
				}
				if open {
					wantText(t, alert.Message, "151 of 1000 tokens", "T-1 round", tc.cause)
				}
			})
		}
	}
}

func TestTokenWasteFirstReviewsAreNotRepeated(t *testing.T) {
	l := newWasteLedger()
	item := l.item("alice", "T-1", domain.DossierRunning)
	for _, cause := range []domain.RunCause{domain.RunCauseFirst, domain.RunCauseFirst, domain.RunCauseGoalChanged} {
		l.run(item, domain.RunWorker, cause, domain.RunSucceeded, 100)
		l.run(item, domain.RunReviewer, domain.RunCauseFirst, domain.RunSucceeded, 100)
	}
	if got := l.alerts(); len(got) != 0 {
		t.Fatalf("design, code and new goal reviews opened %+v", got)
	}
}

func TestTokenWasteClosedItem(t *testing.T) {
	setup := func(tokens int64, cause domain.RunCause) *wasteLedger {
		l := newWasteLedger()
		for i := range 5 {
			l.run(l.item("bob", fmt.Sprintf("B-%d", i), domain.DossierConfirmed), domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 100)
		}
		l.run(l.item("alice", "T-1", domain.DossierConfirmed), domain.RunWorker, cause, domain.RunSucceeded, tokens)
		return l
	}
	const root = "token_waste:item:T-1"
	if a, ok := setup(500, domain.RunCauseRejected).alerts()[root]; ok {
		t.Fatalf("five times the median opened %+v", a)
	}
	a, ok := setup(501, domain.RunCauseRejected).alerts()[root]
	if !ok || a.Addressee != "alice" {
		t.Fatalf("above five times the median: %+v", a)
	}
	wantText(t, a.Message, "T-1 round 1", "501 tokens", "likely cause")

	long := setup(1_000_000, domain.RunCauseFirst)
	long.runs[5].TokensBeforeFirstWrite = new(int64(500_000))
	if got := long.alerts(); len(got) != 0 {
		t.Fatalf("long item delivered in one round opened %+v", got)
	}
	few := setup(501, domain.RunCauseRejected)
	few.dossiers, few.runs = few.dossiers[2:], few.runs[2:]
	if _, ok := few.alerts()[root]; ok {
		t.Fatal("a kind with four closed items has no median")
	}
	old := setup(501, domain.RunCauseRejected)
	old.at = old.at.Add(24 * time.Hour)
	if _, ok := old.alerts()[root]; ok {
		t.Fatal("alert outlives its day")
	}
}

func TestTokenWasteFirstStep(t *testing.T) {
	for tokens, open := range map[int64]bool{30_000: false, 30_001: true, -1: false} {
		l := newWasteLedger()
		item := l.item("alice", "T-1", domain.DossierRunning)
		r := l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 40_000)
		if tokens >= 0 {
			r.TokensBeforeFirstWrite = &tokens
		}
		a, ok := l.alerts()["token_waste:first_step:alice"]
		if ok != open {
			t.Fatalf("%d tokens: alert open = %v", tokens, ok)
		}
		if open {
			wantText(t, a.Message, "T-1 round 1", "30001 tokens", "likely cause")
		}
	}
}

func TestTokenWasteMissingNumbers(t *testing.T) {
	l := newWasteLedger()
	item := l.item("alice", "T-1", domain.DossierRunning)
	line := func() string { return NewTokenWaste(l.dossiers, l.runs, l.at).DigestLine("alice") }
	for range 4 {
		l.run(item, domain.RunWorker, domain.RunCauseRejected, domain.RunSucceeded, -1)
	}
	wantText(t, line(), "no data (no closed item", "no data (4 finished rounds, 5 needed)")
	l.run(item, domain.RunWorker, domain.RunCauseRejected, domain.RunSucceeded, -1)
	wantText(t, line(), "no data (no run reported tokens)", "5 runs without a number: T-1 round 1")
	if got := l.alerts(); len(got) != 0 {
		t.Fatalf("missing numbers opened %+v", got)
	}
	l.run(item, domain.RunWorker, domain.RunCauseRejected, domain.RunSucceeded, 10)
	wantText(t, l.alerts()["token_waste:share:alice"].Message, "10 of 10 tokens", "5 runs without a number: T-1 round 1")
	l.run(l.item("alice", "T-2", domain.DossierConfirmed), domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 30)
	wantText(t, line(), "median 30 (1 items)", "24 h: 25% of tokens")
}
