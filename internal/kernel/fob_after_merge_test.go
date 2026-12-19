package kernel

import (
	"encoding/json"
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

// fixForwardFixture delivers one dossier with a single required probe check and records a
// committed merge side effect for that delivery, reproducing the dossier goal's live incident:
// "the first delivery merged (d0b58e7) with its named tests".
func fixForwardFixture(t *testing.T, acceptance []domain.Check) (*fixture, domain.Dossier) {
	t.Helper()
	f := newFixture(t)
	draft := domain.DossierDraft{KRID: f.kr.ID, Owner: owner.ID,
		Intent: domain.IntentDraft{Goal: "Ship the fix", Acceptance: acceptance}}
	d := unwrap(f.svc.CreateDossier(f.t.Context(), owner, draft))(t)
	d = f.deliver(d)

	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	put(&f.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: d.ID, RunID: "merge-run", IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted,
		ResultRef: strings.Repeat("c", 40),
	})
	return f, f.dossier(d.ID)
}

// openFixForwardAsk finds the fix-forward-no-new-test Ask for id among f's open asks, if any.
func openFixForwardAsk(f *fixture, id domain.ID) *domain.Ask {
	for _, a := range f.db.tx.asks {
		if a.State != domain.AskOpen || !strings.HasPrefix(a.RootCauseKey, fixForwardNoNewTestAskPrefix) {
			continue
		}
		for _, did := range a.DossierIDs {
			if did == id {
				found := a
				return &found
			}
		}
	}
	return nil
}

// TestFixForwardWithoutNewTestRaisesFinding covers the live incident where an L3
// reject on an already-merged delivery, whose acceptance
// still names only the checks already proved against that merged commit, looped the item into
// l2 then l3 with nothing wrong in the change -- because the rework's fail_on_base probe could
// only ever find those named tests already passing on main. A reject that adds no new required
// check must instead hold the dossier on WaitL3 behind a "fix-forward has no new failing test"
// finding, never send it back into a rework the probe cannot meaningfully fail.
func TestFixForwardWithoutNewTestRaisesFinding(t *testing.T) {
	landed := domain.Check{ID: "chk-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}

	t.Run("plain reject on a merged delivery", func(t *testing.T) {
		f, d := fixForwardFixture(t, []domain.Check{landed})

		unwrap(f.svc.RecordVerdict(f.t.Context(), owner, verdict(d, "reject-1", domain.DecisionReject)))(t)

		after := f.dossier(d.ID)
		equal(t, "merge stands; dossier stays delivered", after.State, domain.DossierDelivered)
		equal(t, "held on L3 instead of reworked", after.WaitingOn, domain.WaitL3)

		ask := openFixForwardAsk(f, d.ID)
		if ask == nil {
			t.Fatal("expected an open fix-forward-no-new-test Ask")
		}
		equal(t, "ask addressee", ask.Addressee, owner.ID)
		if !strings.Contains(ask.Question, "fix-forward has no new failing test") {
			t.Fatalf("ask question = %q, want it to name the finding", ask.Question)
		}
	})

	t.Run("goal_acceptance steer that repeats the same check holds instead of reworking", func(t *testing.T) {
		f, d := fixForwardFixture(t, []domain.Check{landed})

		// The goal text changes (so the steer is not a no-op reaffirm) but the acceptance
		// check does not: still just the one already proved against the merged commit.
		intent := domain.IntentDraft{Goal: d.Intent.Goal + " (reworded)", Acceptance: []domain.Check{landed}}
		f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &intent})

		after := f.dossier(d.ID)
		equal(t, "merge stands; dossier stays delivered", after.State, domain.DossierDelivered)
		equal(t, "held on L3 instead of reworked", after.WaitingOn, domain.WaitL3)
		if openFixForwardAsk(f, d.ID) == nil {
			t.Fatal("expected an open fix-forward-no-new-test Ask after the steer")
		}
	})

	t.Run("goal_acceptance steer that adds a genuinely new check reworks as usual", func(t *testing.T) {
		f, d := fixForwardFixture(t, []domain.Check{landed})

		newCheck := domain.Check{ID: "chk-2", Kind: domain.CheckProbe, Spec: "go test ./internal/newfix -run TestNew", Required: true}
		intent := domain.IntentDraft{Goal: d.Intent.Goal, Acceptance: []domain.Check{landed, newCheck}}
		f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &intent})

		after := f.dossier(d.ID)
		equal(t, "sent back to rework", after.State, domain.DossierRunning)
		if openFixForwardAsk(f, d.ID) != nil {
			t.Fatal("expected no fix-forward finding: the steer added a genuinely new check")
		}
	})

	t.Run("acknowledging the finding clears the L3 hold without rescheduling work", func(t *testing.T) {
		f, d := fixForwardFixture(t, []domain.Check{landed})

		unwrap(f.svc.RecordVerdict(f.t.Context(), owner, verdict(d, "reject-2", domain.DecisionReject)))(t)
		ask := openFixForwardAsk(f, d.ID)
		if ask == nil {
			t.Fatal("expected an open fix-forward-no-new-test Ask")
		}

		unwrap(f.svc.AnswerAsk(f.t.Context(), owner, AskAnswer{AskID: ask.ID, Option: "acknowledge"}))(t)

		after := f.dossier(d.ID)
		equal(t, "hold cleared", after.WaitingOn, domain.WaitNone)
		equal(t, "still delivered; nothing rescheduled", after.State, domain.DossierDelivered)
	})
}
