package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// A goal steer ends the merge-stop question of the item it revises (SPEC §4.5), so the L3 that
// followed the text is not left waiting for a person. Other questions keep their hold.
func TestGoalRevisionReleasesMergeRetryHold(t *testing.T) {
	failures := []string{"scratch disk unavailable", "worktree metadata unavailable"}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}

	revise := func(t *testing.T, ff *fleetFixture, d domain.Dossier) {
		t.Helper()
		cur := ff.dossier(d.ID)
		unwrap(ff.svc.IssueToken(t.Context(), owner, IssueTokenRequest{
			Owner: cur.Owner, Principal: aliceL3, TokenHash: domain.SHA256Hex([]byte("merge-hold-l3")),
		}))(t)
		unwrap(ff.svc.ApplySteer(t.Context(), aliceL3, steer.Request{
			DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal for alice"}},
		}))(t)
	}
	asks := func(t *testing.T, ff *fleetFixture, d domain.Dossier) []domain.Ask {
		t.Helper()
		return unwrap(ff.db.tx.Asks(t.Context(), &d.ID))(t)
	}

	scope := "mint merge credentials: credential scope rejected: repository and action are required"
	for _, tt := range []struct {
		name, class string
		messages    []string
	}{
		{"merge retry limit", "environment", failures},
		{"merge scope", "auth", []string{scope}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ff, d := failMerges(t, tt.messages, tt.class)
			before := asks(t, ff, d)
			equal(t, "one merge question", len(before), 1)
			equal(t, "question is open", before[0].State, domain.AskOpen)
			equal(t, "item waits on human", ff.dossier(d.ID).WaitingOn, domain.WaitHuman)

			revise(t, ff, d)

			// Right after the steer, before any Sweep: the wait is already gone.
			equal(t, "stored item waits on nobody", ff.dossier(d.ID).WaitingOn != domain.WaitHuman, true)
			got := asks(t, ff, d)
			equal(t, "still one question", len(got), 1)
			equal(t, "question withdrawn", got[0].State, domain.AskWithdrawn)
			equal(t, "nobody answered it", got[0].AnswerOption == nil, true)
			for _, row := range unwrap(ff.db.tx.Audit(t.Context(), store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventAskWithdrawn}}))(t) {
				equal(t, "L0 withdrew it within the steer", row.Actor.Kind != domain.PrincipalHuman, true)
			}

			check(t, ff.svc.Sweep(t.Context()))
			lease := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if lease.Run == nil || lease.Run.Role != domain.RunWorker {
				t.Fatalf("lease after the revision = %+v, want a worker run", lease.Run)
			}
			equal(t, "revision was the L3's own", ff.dossier(d.ID).Intent.Goal, "Revised goal for alice")
		})
	}

	t.Run("authorization stays", func(t *testing.T) {
		ff, d := failMerges(t, failures, "environment")
		auth := unwrap(ff.svc.OpenAsk(t.Context(), owner, AskRequest{
			Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: "credential:bob", Question: "Does bob authorize the credential?", Options: []string{"approve", "deny"},
		}))(t)

		revise(t, ff, d)

		equal(t, "authorization still blocks", ff.dossier(d.ID).WaitingOn, domain.WaitHuman)
		equal(t, "authorization still open", unwrap(ff.svc.Ask(t.Context(), auth.ID))(t).State, domain.AskOpen)
		check(t, ff.svc.Sweep(t.Context()))
		lease := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "nothing leased while it blocks", lease.Leased, false)
	})
}
