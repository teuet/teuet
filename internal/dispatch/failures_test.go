package dispatch

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// Each failure is final after as many failures, and tells the same person, as its row says.
func TestFailuresReadTheTable(t *testing.T) {
	environment, rework := domain.FailureEnvironment, domain.RunFromRework
	d := domain.Dossier{Intent: domain.Intent{Rev: 2}}
	counted := []domain.Attempt{{IntentRev: 2, CountsAgainstBudget: true}}
	broken := []domain.Attempt{{FailureClass: &environment}}
	noSession := []domain.Attempt{{FailureClass: &environment, LearnedHypothesis: sessionlessWorkerFailureHypothesis}}
	refused := domain.Attempt{FailureClass: &environment, LearnedHypothesis: platformRefusalHypothesis}
	for _, tc := range []struct {
		cause   domain.WakeCause
		attempt []domain.Attempt // what one earlier failure leaves
		final   int
		who     string
	}{
		{domain.WakeAcceptanceFailure, counted, 3, "l2"},
		{domain.WakeReviewBlock, counted, 3, "l2"},
		{domain.WakeCombinedFailure, nil, 3, "owner"},
		{domain.WakeEnvironment, broken, 3, "owner"},
		{domain.WakeNoSession, noSession, 5, "owner"},
	} {
		// Older goal revisions and conflicts, also previously charged ones, leave the budgets intact.
		item, runs := d, []domain.Run{{Role: domain.RunWorker, IntentRev: 1, Provenance: &rework}, {Role: domain.RunWorker, IntentRev: 2},
			{Role: domain.RunWorker, IntentRev: 2, Provenance: &rework, Cause: domain.RunCauseConflict}}
		item.Attempts = []domain.Attempt{{IntentRev: 1, CountsAgainstBudget: true}}
		if tc.cause == domain.WakeAcceptanceFailure || tc.cause == domain.WakeReviewBlock {
			item.Attempts = append(item.Attempts, domain.Attempt{IntentRev: 2, CountsAgainstBudget: true,
				DecidedBy:         domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel},
				LearnedHypothesis: `The delivery conflicts with main again: Git reports conflicts in "file.go"`})
		}
		for n := 1; n <= tc.final; n++ {
			if got, final := Failures(tc.cause, item, runs); got != n || final != (n == tc.final) {
				t.Errorf("%s: failure %d counted as %d, final %v", tc.cause, n, got, final)
			}
			item.Attempts = append(item.Attempts, tc.attempt...)
			runs = append(runs, domain.Run{Role: domain.RunWorker, IntentRev: 2, Provenance: &rework})
		}
		if who := domain.WakeRules[tc.cause].Who; who != tc.who {
			t.Errorf("%s tells %q, want %q", tc.cause, who, tc.who)
		}
	}
	d.Attempts = append(append(broken, refused), broken...)
	if n, _ := Failures(domain.WakeEnvironment, d, nil); n != 3 {
		t.Errorf("a platform refusal must neither count nor end the row: %d", n)
	}
	for _, cause := range []domain.WakeCause{domain.WakeCheckFailed, domain.WakePostMergeFailure, domain.WakeReviewUnfinished} {
		if cause.Final(1) || !cause.Final(2) {
			t.Errorf("%s must be repeated exactly once", cause)
		}
	}
}

func TestWakeRulesDescribeRetryEscalation(t *testing.T) {
	design := domain.WakeRules[domain.WakeReviewUnfinished]
	if design.Who != "owner" || !strings.Contains(design.Wakes, "goal revision") {
		t.Errorf("unfinished review rule omits the design escalation: %+v", design)
	}
	sessionless := domain.WakeRules[domain.WakeNoSession]
	if !strings.Contains(sessionless.Rule, "lease") || !strings.Contains(sessionless.Wakes, "no eligible") {
		t.Errorf("sessionless rule omits the lease loss circuit breaker: %+v", sessionless)
	}
}
