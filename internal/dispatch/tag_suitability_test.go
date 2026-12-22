package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestUnmatchedTagsStillRoute(t *testing.T) {
	now := time.Unix(0, 0).UTC()
	alice := domain.ModelCapability{Name: "alice", Tier: domain.TierMid, Tags: []string{"ui"}, Cost: new(1.0)}
	bob := domain.ModelCapability{Name: "bob", Tier: domain.TierMid, Tags: []string{"code"}, Cost: new(2.0)}
	low := bob
	low.Tier = domain.TierLow
	rebase := bob
	rebase.Tags = []string{"rebase"}
	for _, tc := range []struct {
		name string
		caps []domain.ModelCapability
		want string
	}{
		{"unmatched model", []domain.ModelCapability{alice}, "alice"},
		{"task type matches", []domain.ModelCapability{alice, bob}, "bob"},
		{"match below required tier", []domain.ModelCapability{alice, low}, "alice"},
		{"rebase model reserved", []domain.ModelCapability{alice, rebase}, "alice"},
		{"only rebase model", []domain.ModelCapability{rebase}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, _, pool := seedBasicFixture(now)
			d.Tags, d.TaskType = []string{"go", "rebase"}, "code"
			tx.dossiers[d.ID] = d
			pool.Models, pool.ModelCapabilities = nil, tc.caps
			tx.pools[pool.ID] = pool

			res, err := New(&seqIDs{}).Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if res.Queued || res.WaitReason != domain.WaitNode {
					t.Fatalf("expected a node wait, got %+v", res)
				}
			} else if !res.Queued || res.Run == nil || modelName(res.Run.Model) != tc.want {
				t.Fatalf("expected model %q, got %+v", tc.want, res)
			}
		})
	}
}

func TestModelTierRejectionNamesOfferedModels(t *testing.T) {
	now := time.Unix(0, 0).UTC()
	tx, d, node, pool := seedBasicFixture(now)
	d.MinModelTier = new(domain.TierHigh)
	tx.dossiers[d.ID] = d
	pool.Models = []string{"bob", "alice"}
	pool.ModelCapabilities = []domain.ModelCapability{
		{Name: "alice", Tier: domain.TierLow, Efforts: []domain.EffortProfile{{Name: "medium", Tier: domain.TierMid}}},
	}
	tx.pools[pool.ID] = pool
	if got := WorkerEligibility(d, []domain.Node{node}, []domain.PoolSnapshot{pool}, BudgetFacts{}, now); got != RejectModelTier {
		t.Fatalf("rejection = %q, want %q", got, RejectModelTier)
	}
	res, err := New(&seqIDs{}).Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	const cause = "filter_model_tier: required tier high, offered models: alice (mid), bob (mid)"
	if res.Queued || res.WaitReason != domain.WaitNode || res.Cause != cause {
		t.Fatalf("expected node wait with cause %q, got %+v", cause, res)
	}
}
