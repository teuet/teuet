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
	since    time.Time // the start of the rule for closed items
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
	for _, a := range NewTokenWaste(l.dossiers, l.runs, l.at).Readings(l.since) {
		if a.Message != "" {
			byRoot[a.RootCauseKey] = a.Alert
		}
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
	const root = "token_waste:closed_items:alice"
	if a, ok := setup(500, domain.RunCauseRejected).alerts()[root]; ok {
		t.Fatalf("five times the median opened %+v", a)
	}
	a, ok := setup(501, domain.RunCauseRejected).alerts()[root]
	if !ok || a.Addressee != "alice" {
		t.Fatalf("above five times the median: %+v", a)
	}
	wantText(t, a.Message, "T-1 round 1", "501 tokens", "likely cause: rounds repeated after rejected")

	long := setup(1_000_000, domain.RunCauseFirst)
	long.runs[5].TokensBeforeFirstWrite = new(int64(500_000))
	if got := long.alerts(); len(got) != 0 {
		t.Fatalf("long item delivered in one round opened %+v", got)
	}
	values := func() map[string]*float64 {
		out := map[string]*float64{}
		for _, reading := range NewTokenWaste(long.dossiers, long.runs, long.at).Readings(long.since) {
			out[reading.RootCauseKey] = reading.Value
		}
		return out
	}
	measured := values()
	long.runs[5].Tokens, long.runs[5].TokensBeforeFirstWrite = nil, nil
	missing := values()
	for _, key := range []string{root, "token_waste:first_step:alice"} {
		if v := measured[key]; v == nil || *v != 0 {
			t.Errorf("%s: a measured clean finish should report zero waste, got %v", key, v)
		}
		if missing[key] != nil {
			t.Errorf("%s: a finish without measurements should report unknown", key)
		}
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

func TestTokenWasteClosedItemsShareOneAlert(t *testing.T) {
	l := newWasteLedger()
	for i := range 11 {
		l.run(l.item("bob", fmt.Sprintf("B-%d", i), domain.DossierConfirmed), domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 100)
	}
	l.run(l.item("bob", "B-large", domain.DossierConfirmed), domain.RunWorker, domain.RunCauseConflict, domain.RunSucceeded, 900)
	for i := range 5 {
		item := l.item("alice", fmt.Sprintf("T-%d", i), domain.DossierConfirmed)
		l.run(item, domain.RunWorker, domain.RunCauseRejected, domain.RunSucceeded, int64(1000+i))
		l.run(item, domain.RunWorker, domain.RunCauseFailedCheck, domain.RunSucceeded, 10)
	}
	closed := map[domain.ID]domain.Alert{}
	for _, a := range l.alerts() {
		if strings.Contains(a.Message, "median") {
			if _, twice := closed[a.Addressee]; twice {
				t.Fatalf("two alerts about closed items for %s", a.Addressee)
			}
			closed[a.Addressee] = a
		}
	}
	a := closed["alice"]
	wantText(t, a.Message, "kind: 5;", "teuet status --json", "T-4 round 2, 1014 tokens, likely cause: rounds repeated after rejected; T-3 round 2, 1013", "T-2 round 2, 1012")
	if strings.Contains(a.Message, "T-1 ") || len(a.DossierIDs) != 5 {
		t.Fatalf("want the largest three named and all five listed: %+v", a)
	}
	wantText(t, closed["bob"].Message, "kind: 1;", "B-large round 1, 900 tokens")

	// What closed before the rule took effect is past.
	l.since = l.at.Add(-time.Hour)
	if a, ok := l.alerts()["token_waste:closed_items:alice"]; ok {
		t.Fatalf("items closed before the rule opened %+v", a)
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

func TestTokenWasteWaitingAndLongHistory(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wait      *int64
		median    int64
		outcome   domain.RunOutcome
		want, top string
	}{
		{"waiting dominates", new(int64(180_000)), 70_000, domain.RunSucceeded, "200000 of 400000", "waiting for commands (180000 tokens)"},
		{"failed round has no double count", new(int64(50_000)), 70_000, domain.RunFailed, "400000 of 400000", "rounds without a result (200000 tokens)"},
		{"history with no wait measurement", nil, 70_000, domain.RunSucceeded, "200000 of 400000", "a long history (200000 tokens)"},
		{"exact thresholds", new(int64(40_000)), 64_000, domain.RunSucceeded, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newWasteLedger()
			item := l.item("alice", "T-1", domain.DossierRunning)
			for range 4 {
				l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 0)
			}
			run := l.run(item, domain.RunWorker, domain.RunCauseFirst, tc.outcome, 400_000)
			run.CacheRead = new(int64(300_000))
			run.StepUsage = domain.StepUsage{MedianStepTokens: &tc.median, PeakStepTokens: new(int64(100_000)), WaitingTokens: tc.wait}
			alert, ok := l.alerts()["token_waste:share:alice"]
			if ok != (tc.want != "") {
				t.Fatalf("alert = %+v, want %q", alert, tc.want)
			}
			if ok {
				wantText(t, alert.Message, tc.want, "likely cause: "+tc.top)
			}
		})
	}
}
