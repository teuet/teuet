package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A machine that joined with the defaults takes no item of another member, in any role that
// belongs to an item. A coordinator run names its items only through its triggers.
func TestDefaultNodeLeasesOnlyItemsOfItsOwner(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	lease := func(t *testing.T, role domain.RunRole, serve bool, owners ...domain.ID) bool {
		t.Helper()
		var tx *fakeTx
		var item domain.Dossier
		var node domain.Node
		run := domain.Run{ID: "run-1", Role: role, IntentRev: 1, QueuedAt: now}
		switch role {
		case domain.RunWorker, domain.RunCoordinator:
			tx, item, node, _ = seedBasicFixture(now)
		default:
			tx, item, node, _, run = queueDeliveredRun(t, now, role)
		}
		node.AcceptFrom, node.QuotaSharing = []domain.ID{node.Owner}, domain.QuotaOwnOnly
		if serve {
			node.AcceptFrom, node.QuotaSharing = []domain.ID{"team"}, domain.QuotaTeamPool
		}
		tx.nodes[node.ID] = node
		if role == domain.RunCoordinator {
			run.ShardKey = "KR:" + string(item.KRID)
			for _, owner := range owners {
				d := item
				d.ID, d.Owner = "item-of-"+owner, owner
				tx.dossiers[d.ID] = d
				tx.triggers = append(tx.triggers, domain.WakeTrigger{
					ID: "wake-" + d.ID, ShardKey: run.ShardKey, DossierID: d.ID, ConsumedByRunID: &run.ID,
				})
			}
		} else {
			item.Owner = owners[0]
			tx.dossiers[item.ID] = item
			run.DossierID = &item.ID
		}
		tx.runs[run.ID] = run.Classified()
		got, err := New(&seqIDs{prefix: "lease"}).Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Now: now.Add(time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		return got.Leased && got.Run.Role == role
	}
	const owner, teammate = "alice", "bob"
	for _, role := range []domain.RunRole{
		domain.RunWorker, domain.RunReviewer, domain.RunVerifier, domain.RunCoordinator, domain.RunAuditor, domain.RunMerge,
	} {
		t.Run(string(role), func(t *testing.T) {
			if !lease(t, role, false, owner) {
				t.Error("the owner's own item was refused")
			}
			if lease(t, role, false, teammate) {
				t.Error("a default machine leased an item of a teammate")
			}
			if !lease(t, role, true, teammate) {
				t.Error("a machine that serves the team refused an item of a teammate")
			}
		})
	}
	if lease(t, domain.RunCoordinator, false, owner, teammate) {
		t.Error("a default machine leased a coordinator run that also covers an item of a teammate")
	}
}

// "team" and "*" mean everybody, also on the machine of a member with that name.
func TestServesOthers(t *testing.T) {
	for _, tc := range []struct {
		owner, accept domain.ID
		sharing       domain.QuotaSharing
		want          bool
	}{
		{"alice", "team", domain.QuotaTeamPool, true},
		{"alice", "alice", domain.QuotaTeamPool, false},
		{"team", "team", domain.QuotaTeamPool, true},
		{"team", "team", domain.QuotaOwnOnly, false},
	} {
		if got := ServesOthers(tc.owner, tc.sharing, []domain.ID{tc.accept}); got != tc.want {
			t.Errorf("machine of %s, accept_from %s, %s: serves others = %v, want %v", tc.owner, tc.accept, tc.sharing, got, tc.want)
		}
	}
}
