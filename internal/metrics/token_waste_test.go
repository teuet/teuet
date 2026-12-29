package metrics

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
)

type wasteLedger struct {
	dossiers []domain.Dossier
	runs     []domain.Run
	at       time.Time
	prices   Prices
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

func (l *wasteLedger) share(usage ...domain.AuditRow) domain.TokenWasteShare {
	for _, s := range MeasureTokenWaste(l.dossiers, l.runs, usage, l.prices, l.at) {
		if s.Owner == "alice" {
			return s
		}
	}
	return domain.TokenWasteShare{}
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
				s := l.share()
				if s.Unavailable != "" || (s.Share > audit.TokenWastePercent) != open || s.Waste != tokens ||
					len(s.Parts) != 1 || !strings.Contains(s.Parts[0].Cause, tc.cause) {
					t.Fatalf("unexpected share: %+v", s)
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
	if got := l.share(); got.Waste != 0 {
		t.Fatalf("design, code and new goal reviews opened %+v", got)
	}
}

func TestTokenWasteKindReference(t *testing.T) {
	l := newWasteLedger()
	for _, tc := range []struct {
		name   string
		role   domain.RunRole
		work   string
		tier   domain.ComplexityTier
		age    time.Duration
		tokens int64
	}{
		{"reference", domain.RunWorker, "code", domain.ComplexityTier("medium"), 6 * 24 * time.Hour, 100},
		{"old", domain.RunWorker, "code", domain.ComplexityTier("medium"), 8 * 24 * time.Hour, 10_000},
		{"wrong role", domain.RunReviewer, "code", domain.ComplexityTier("medium"), 48 * time.Hour, 10_000},
		{"wrong work", domain.RunWorker, "docs", domain.ComplexityTier("medium"), 48 * time.Hour, 10_000},
		{"wrong tier", domain.RunWorker, "code", domain.ComplexityTier("low"), 48 * time.Hour, 10_000},
	} {
		for i := range 5 {
			item := l.item("bob", fmt.Sprintf("%s-%d", tc.name, i), domain.DossierRunning)
			d := &l.dossiers[len(l.dossiers)-1]
			d.TaskType, d.ComplexityTier = tc.work, &tc.tier
			r := l.run(item, tc.role, domain.RunCauseFirst, domain.RunSucceeded, tc.tokens)
			r.EndedAt = new(l.at.Add(-tc.age))
		}
	}
	item := l.item("alice", "T-1", domain.DossierRunning)
	l.dossiers[len(l.dossiers)-1].TaskType = "code"
	l.dossiers[len(l.dossiers)-1].ComplexityTier = new(domain.ComplexityTier("medium"))
	r := l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 1000)
	r.WaitingTokens = new(int64(200))
	l.run(item, domain.RunReviewer, domain.RunCauseFirst, domain.RunSucceeded, 1000)
	l.run(item, domain.RunWorker, domain.RunCauseInterrupted, domain.RunSucceeded, -1)
	s := l.share()
	if s.Waste != 700 || s.Unmeasured != 1 || s.KindUnmeasured != 0 || len(s.Parts) != 2 ||
		s.Parts[0].Tokens != 500 || s.Parts[1].Tokens != 200 {
		t.Fatalf("want 500 above the kind after 200 waiting: %+v", s)
	}
	// Four measured worker runs plus the outlier still form a reference. Remove
	// two to leave the kind unmeasured, even though there is unmeasured usage.
	l.runs = l.runs[2:]
	if s := l.share(); s.Waste != 200 || s.KindUnmeasured != 2 {
		t.Fatalf("undersampled kind: %+v", s)
	}
}

func TestTokenWasteSupervisorUsesDayAndPerson(t *testing.T) {
	l := newWasteLedger()
	item := l.item("alice", "T-1", domain.DossierRunning)
	for range 5 {
		l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 200)
	}
	var usage []domain.AuditRow
	for _, sample := range []struct {
		person  domain.ID
		age     time.Duration
		session string
		tokens  int64
	}{
		{"alice", 2 * time.Hour, "session-1", 100},
		{"alice", time.Hour, "session-2", 250},
		{"alice", 0, "session-2", 250},
		{"alice", 25 * time.Hour, "old-session", 10_000},
		{"bob", time.Hour, "other-person", 10_000},
	} {
		usage = append(usage, domain.AuditRow{Kind: domain.EventHostedTokenUsage, EntityID: sample.person,
			At: l.at.Add(-sample.age), Detail: domain.EventDetail{TokenIncrease: &domain.HostedTokenUsage{Session: sample.session, Tokens: &sample.tokens}}})
	}
	s := l.share(usage...)
	if s.Waste != 300 || s.Total != 1600 || len(s.Parts) != 1 || len(s.Parts[0].Runs) != 1 ||
		s.Parts[0].Runs[0].Session != "session-2" || s.Parts[0].Runs[0].Tokens != 500 {
		t.Fatalf("unexpected supervisor share: %+v", s)
	}
}

func TestTokenWasteWaitingAndLongHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wait    *int64
		median  int64
		outcome domain.RunOutcome
		want    int64
		top     string
	}{
		{"waiting dominates", new(int64(180_000)), 70_000, domain.RunSucceeded, 200000, "waiting for commands"},
		{"failed round has no double count", new(int64(50_000)), 70_000, domain.RunFailed, 400000, "rounds without a result"},
		{"history with no wait measurement", nil, 70_000, domain.RunSucceeded, 200000, "a long history"},
		{"exact thresholds", new(int64(40_000)), 64_000, domain.RunSucceeded, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newWasteLedger()
			item := l.item("alice", "T-1", domain.DossierRunning)
			for range 5 {
				r := l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 400_000)
				r.EndedAt = new(l.at.Add(-48 * time.Hour))
			}
			for range 4 {
				l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 0)
			}
			run := l.run(item, domain.RunWorker, domain.RunCauseFirst, tc.outcome, 400_000)
			run.CacheRead = new(int64(300_000))
			run.StepUsage = domain.StepUsage{MedianStepTokens: &tc.median, PeakStepTokens: new(int64(100_000)), WaitingTokens: tc.wait}
			s := l.share()
			if s.Waste != tc.want || tc.want > 0 && (len(s.Parts) == 0 || s.Parts[0].Cause != tc.top) {
				t.Fatalf("unexpected attribution: %+v", s)
			}
		})
	}
}

func TestTokenWasteSupervisorWithUnmeasuredWorker(t *testing.T) {
	for _, tc := range []struct {
		name            string
		measured, waste int64
		unavailable     string
	}{
		{"some workers measured", 1000, 3500, ""},
		{"no worker measured", -1, 0, "no worker run reported tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newWasteLedger()
			item := l.item("alice", "T-1", domain.DossierRunning)
			for range 5 {
				l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, tc.measured)
			}
			l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunCancelled, -1)
			s := l.share(domain.AuditRow{Kind: domain.EventHostedTokenUsage, EntityID: "alice", At: l.at,
				Detail: domain.EventDetail{TokenIncrease: &domain.HostedTokenUsage{Session: "session-1", Tokens: new(int64(5000))}}})
			if s.Waste != tc.waste || s.Unavailable != tc.unavailable || s.Unmeasured == 0 {
				t.Fatalf("unexpected supervisor share: %+v, waste %d, unmeasured %d", s, s.Waste, s.Unmeasured)
			}
		})
	}
}

func TestTokenWasteUsesDeclaredPricesForTheWholeDay(t *testing.T) {
	l := newWasteLedger()
	item := l.item("alice", "T-1", domain.DossierRunning)
	const million = 1_000_000
	run := func(cause domain.RunCause, input, cache, output int64) *domain.Run {
		r := l.run(item, domain.RunWorker, cause, domain.RunSucceeded, input+cache+output)
		r.Runtime, r.Model = "worker", new("example-worker")
		r.TokenParts = domain.TokenParts{Input: &input, CacheRead: &cache, Output: &output}
		return r
	}
	history := run(domain.RunCauseFirst, 200_000, 9*million, 0)
	history.MedianStepTokens, history.PeakStepTokens = new(int64(100_000)), new(int64(million))
	history.WaitingTokens = new(int64(million))
	run(domain.RunCauseRejected, 0, 0, million)
	run(domain.RunCauseRejected, 0, 2*million, 0)
	for range 3 {
		run(domain.RunCauseFirst, 100_000, 0, 0)
	}
	runWithoutUsage := l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, -1)
	runWithoutUsage.Model = new("unreported")
	l.run(item, domain.RunVerifier, domain.RunCauseFirst, domain.RunSucceeded, 0)
	l.run(item, domain.RunMerge, domain.RunCauseFirst, domain.RunSucceeded, 0)
	l.prices = ModelPrices([]domain.PoolSnapshot{
		{Runtime: "worker", ModelCapabilities: []domain.ModelCapability{{Name: "example-worker", Price: &domain.ModelPrice{Input: 20, CacheRead: 1, Output: 40}}}},
		{Runtime: "claude", ModelCapabilities: []domain.ModelCapability{{Name: "example-supervisor", Price: &domain.ModelPrice{Output: 30}}}},
	})
	supervisor := domain.HostedTokenUsage{Session: "session-1", Model: "example-supervisor", Tokens: new(int64(million)),
		TokenParts: domain.TokenParts{Input: new(int64(0)), CacheRead: new(int64(0)), Output: new(int64(million))}}
	hosted := domain.AuditRow{Kind: domain.EventHostedTokenUsage, EntityID: "alice", At: l.at,
		Detail: domain.EventDetail{TokenIncrease: &supervisor}}
	zeroIncrease := hosted
	zeroIncrease.Detail.TokenIncrease = &domain.HostedTokenUsage{Session: supervisor.Session, Tokens: new(int64(0))}

	// History is 7M of 13.5M tokens. The workers cost $61 and the supervisor
	// costs $30. Waste is $42 in retries, $11.70 in supervisor excess, $7 in
	// history and $1 in waiting. The dollar ranking also reverses the retries.
	s := l.share(hosted, zeroIncrease)
	checkAmount := func(name string, got *float64, want float64) {
		t.Helper()
		if got == nil || math.Abs(*got-want) > 1e-9 {
			t.Fatalf("%s = %v, want %g", name, got, want)
		}
	}
	if s.Unit != domain.WasteUSD || s.Basis != domain.BasisEstimated || s.Unmeasured != 1 || s.PricingReason != "" ||
		s.Total != 13_500_000 || s.Waste != 11_000_000 || math.Abs(s.Share-100*61.7/91) > 1e-9 || len(s.Parts) != 4 {
		t.Fatalf("dollar reading = %+v", s)
	}
	checkAmount("total", s.TotalUSD, 91)
	checkAmount("waste", s.WasteUSD, 61.7)
	for i, want := range []float64{42, 11.7, 7, 1} {
		checkAmount(s.Parts[i].Cause, s.Parts[i].USD, want)
	}
	first := s.Parts[0].Runs[0]
	if first.Tokens != million || s.Parts[1].Runs[0].Session != domain.ID(supervisor.Session) {
		t.Fatalf("contributors = %+v", s.Parts)
	}

	l.runs[2].Model = new("unpriced")
	s = l.share(hosted, zeroIncrease)
	if s.Unit != domain.WasteTokens || s.TotalUSD != nil || s.WasteUSD != nil || s.Parts[0].USD != nil ||
		s.Parts[0].Cause != "a long history" || s.Parts[0].Tokens != 7_000_000 ||
		!strings.Contains(s.PricingReason, "1 run (no price for worker/unpriced)") {
		t.Fatalf("fallback reading = %+v", s)
	}
}

func TestTokenWasteDollarMedianExcludesUnpricedHistory(t *testing.T) {
	l := newWasteLedger()
	item := l.item("alice", "T-1", domain.DossierRunning)
	l.prices = Prices{{"worker", "example"}: &domain.ModelPrice{Input: 20, CacheRead: 1}}
	for range 11 {
		r := l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 100_000_000)
		r.EndedAt = new(l.at.Add(-48 * time.Hour))
	}
	for i := range 5 {
		r := l.run(item, domain.RunWorker, domain.RunCauseFirst, domain.RunSucceeded, 100_000)
		r.Runtime, r.Model = "worker", new("example")
		r.CacheRead = r.Tokens
		if i == 4 {
			r.Input, r.CacheRead = r.Tokens, nil
		}
	}

	// The five priced samples have a $0.10 median. The $2 round has $1.70
	// above its kind even though it uses the same tokens as the other rounds.
	s := l.share()
	if s.Unit != domain.WasteUSD || s.KindUnmeasured != 0 || s.Waste != 0 || len(s.Parts) != 1 ||
		s.Parts[0].Cause != "rounds above their kind" || s.WasteUSD == nil || math.Abs(*s.WasteUSD-1.7) > 1e-9 {
		t.Fatalf("median reading = %+v", s)
	}
	l.runs[len(l.runs)-1].Input = nil
	s = l.share()
	if s.Unit != domain.WasteTokens || !strings.Contains(s.PricingReason, "1 run (token split unavailable for worker/example)") {
		t.Fatalf("missing split reading = %+v", s)
	}
}
