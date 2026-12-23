package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// openFixForwardAsk finds the one open "no new test" Ask of the item, if any.
func openFixForwardAsk(ff *fleetFixture, id domain.ID) *domain.Ask {
	ff.t.Helper()
	var open []domain.Ask
	for _, a := range unwrap(ff.db.tx.Asks(ff.t.Context(), &id))(ff.t) {
		if a.State == domain.AskOpen && strings.HasPrefix(a.RootCauseKey, domain.FixForwardNoNewTestAskPrefix) {
			open = append(open, a)
		}
	}
	if len(open) == 0 {
		return nil
	}
	equal(ff.t, "open fix-forward Asks", len(open), 1)
	return &open[0]
}

// TestFixForwardWithoutNewTestRaisesFinding: a reject or goal steer on a merged delivery that adds
// no required check cannot be proven by another rework, so the item stays delivered and is held
// on L3 behind one Ask. Only a new check sends it back to rework.
func TestFixForwardWithoutNewTestRaisesFinding(t *testing.T) {
	reject := func(ff *fleetFixture, id domain.ID) { unwrap(ff.decide(ff.dossier(id), "reject"))(ff.t) }
	steerGoal := func(added ...domain.Check) func(*fleetFixture, domain.ID) {
		return func(ff *fleetFixture, id domain.ID) {
			d := ff.dossier(id)
			intent := domain.IntentDraft{Goal: d.Intent.Goal + " (reworded)", Acceptance: append(slices.Clone(d.Intent.Acceptance), added...)}
			ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &intent})
		}
	}
	newCheck := domain.Check{ID: "chk-2", Kind: domain.CheckProbe, Spec: "go test ./internal/newfix -run TestNew", Required: true}
	for _, tc := range []struct {
		name          string
		steps         []func(*fleetFixture, domain.ID)
		held, approve bool // the item is held, and its Ask offers an approval
	}{
		{"reject", []func(*fleetFixture, domain.ID){reject}, true, true},
		{"goal steer with the same checks", []func(*fleetFixture, domain.ID){steerGoal()}, true, false},
		{"second goal steer with the same checks", []func(*fleetFixture, domain.ID){steerGoal(), steerGoal()}, true, false},
		{"reject, then goal steer with the same checks", []func(*fleetFixture, domain.ID){reject, steerGoal()}, true, false},
		{"goal steer with a new check", []func(*fleetFixture, domain.ID){steerGoal(newCheck)}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, _ := postMergeFixture(t)
			for _, step := range tc.steps {
				step(ff, d.ID)
			}
			after := ff.dossier(d.ID)
			ask := openFixForwardAsk(ff, d.ID)
			if !tc.held {
				equal(t, "state", after.State, domain.DossierRunning)
				equal(t, "no Ask", ask == nil, true)
				return
			}
			equal(t, "state", after.State, domain.DossierDelivered)
			equal(t, "waiting on", after.WaitingOn, domain.WaitL3)
			equal(t, "addressee", ask.Addressee, owner.ID)
			equal(t, "names the finding", strings.Contains(ask.Question, "fix-forward has no new failing test"), true)
			equal(t, "offers an approval", strings.Contains(ask.Question, "approve to accept"), tc.approve)

			unwrap(ff.svc.AnswerAsk(t.Context(), owner, AskAnswer{AskID: ask.ID, Option: "acknowledge"}))(t)
			after = ff.dossier(d.ID)
			equal(t, "state after acknowledging", after.State, domain.DossierDelivered)
			equal(t, "waiting on after acknowledging", after.WaitingOn, domain.WaitNone)
		})
	}
}
