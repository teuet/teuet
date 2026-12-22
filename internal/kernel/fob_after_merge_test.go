package kernel

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// recordCommittedMergeBase appends the audit row a committed merge side effect carries once it
// records the pre-publish target tip it was built on (dispatch.MergeBaseOIDField): the base a
// fail_on_base verifier must compare against (SPEC §3.4, K7).
func recordCommittedMergeBase(tx *testTx, dossierID domain.ID, base string) {
	raw, _ := json.Marshal(base)
	tx.events = append(tx.events, domain.AuditRow{
		Kind: domain.EventSideEffectCommitted, EntityKind: domain.EntitySideEffect, EntityID: "merge-op",
		DossierID: &dossierID,
		Detail:    domain.EventDetail{Changes: []domain.FieldChange{{Field: dispatch.MergeBaseOIDField, After: raw}}},
	})
}

// TestFailOnBaseAfterEarlierMergeUsesFirstMergeBase covers the scenario where
// the first delivery merged with its named tests; an L3 reject sent it back
// for fix-forward. A second, later merge for that same dossier records its own base — the
// protected ref's tip just before *that* merge, which already sits on or past the dossier's
// first publish. A fail_on_base probe comparing the fix-forward delivery against that most
// recent base would find its named checks already passing there (they landed with the first
// merge) and could never prove the fix-forward's own change. dispatch.MergeBaseOID, which
// scheduler.renderLeaseBrief sends the verifier as base_ref, must therefore resolve to the
// earliest recorded base — the tip before the dossier's first publish — not the most recent
// one, so the whole changeset still proves it adds the behaviour.
func TestFailOnBaseAfterEarlierMergeUsesFirstMergeBase(t *testing.T) {
	dossierID := domain.ID("dos-fix-forward")
	firstMergeBase := strings.Repeat("a", 40)
	secondMergeBase := strings.Repeat("b", 40) // on or past the first merge; must lose

	tx := &testTx{}
	recordCommittedMergeBase(tx, dossierID, firstMergeBase)
	recordCommittedMergeBase(tx, dossierID, secondMergeBase)

	got, err := dispatch.MergeBaseOID(t.Context(), tx, dossierID)
	check(t, err)
	if got != firstMergeBase {
		t.Fatalf("MergeBaseOID = %q, want the first merge's base %q (not the most recent %q, which is "+
			"already on or past the first merge and would let the probe pass trivially on it)",
			got, firstMergeBase, secondMergeBase)
	}

	// A dossier with no committed merge yet has no recorded base to prefer: callers (e.g.
	// renderLeaseBrief's pre-merge leg) fall back to the protected ref, never a guess here.
	empty, err := dispatch.MergeBaseOID(t.Context(), &testTx{}, dossierID)
	check(t, err)
	if empty != "" {
		t.Fatalf("MergeBaseOID with no committed merge = %q, want empty", empty)
	}
}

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
