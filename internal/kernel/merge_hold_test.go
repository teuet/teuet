package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// A goal steer ends the hold of a stopped merge (SPEC §4.5), so the L3 that followed the text
// goes on. A question keeps its hold.
func TestGoalRevisionReleasesMergeRetryHold(t *testing.T) {
	failures := []string{"scratch disk unavailable", "worktree metadata unavailable"}
	aliceL3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}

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
	scope := "mint merge credentials: credential scope rejected: repository and action are required"
	for _, tt := range []struct {
		name, class, reason string
		messages            []string
	}{
		{"merge retry limit", "environment", dispatch.MergeRetryLimit, failures},
		{"merge scope", "auth", dispatch.MergeScopeRejected, []string{scope}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ff, d := failMerges(t, tt.messages, tt.class)
			equal(t, "told once", len(openNotices(t, ff.fixture, tt.reason)), 1)
			equal(t, "item is held", ff.dossier(d.ID).WaitingOn, domain.WaitL3)

			revise(t, ff, d)

			// Right after the steer, before any Sweep: the wait is already gone.
			equal(t, "item still held", ff.dossier(d.ID).WaitingOn == domain.WaitL3, false)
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
