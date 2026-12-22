package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestDeclaredModelTiersSetRoutingFloors(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	t.Run("unclassified name with declared strong tier serves coordinator and strong worker", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		pool.Models = []string{"gpt-5-mid", "gpt-6.3-astra"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "gpt-6.3-astra", Tier: domain.TierStrong, Efforts: []domain.EffortProfile{{Name: "medium", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}, {Name: "xhigh", Tier: domain.TierStrong}}},
		}
		tx.pools[pool.ID] = pool

		if !CoordinatorPoolConfigured([]domain.Node{node}, []domain.PoolSnapshot{pool}) {
			t.Fatal("CoordinatorPoolConfigured = false, want true for declared strong model")
		}

		// An undeclared mid-tier model also serves the coordinator without the declaration.
		plainPool := pool
		plainPool.ModelCapabilities = nil
		if !CoordinatorPoolConfigured([]domain.Node{node}, []domain.PoolSnapshot{plainPool}) {
			t.Fatal("CoordinatorPoolConfigured = false for mid-tier model")
		}

		d.MinModelTier = tierPtr(domain.TierStrong)
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || res.Run == nil {
			t.Fatalf("expected queued run, got %+v", res)
		}
		if modelName(res.Run.Model) != "gpt-6.3-astra" {
			t.Fatalf("model = %q, want %q", modelName(res.Run.Model), "gpt-6.3-astra")
		}
		if res.Run.ModelTier == nil || *res.Run.ModelTier != string(domain.TierStrong) {
			t.Fatalf("model_tier = %v, want strong", res.Run.ModelTier)
		}
	})

	t.Run("declared tier controls the model floor", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pool.Models = []string{"custom-mini-alpha", "legacy-opus"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "custom-mini-alpha", Tier: domain.TierStrong},
			{Name: "legacy-opus", Tier: domain.TierLow},
		}
		tx.pools[pool.ID] = pool

		d.MinModelTier = tierPtr(domain.TierStrong)
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || res.Run == nil {
			t.Fatalf("expected queued run, got %+v", res)
		}
		if modelName(res.Run.Model) != "custom-mini-alpha" {
			t.Fatalf("model = %q, want %q (declared strong overrides 'mini' token)", modelName(res.Run.Model), "custom-mini-alpha")
		}
		if res.Run.ModelTier == nil || *res.Run.ModelTier != string(domain.TierStrong) {
			t.Fatalf("model_tier = %v, want strong", res.Run.ModelTier)
		}
	})

	t.Run("plain model names use the default mid tier", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pool.Runtime = "claude"
		pool.Models = []string{"claude-haiku", "claude-sonnet", "claude-opus"}
		pool.ModelCapabilities = nil
		tx.pools[pool.ID] = pool

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || modelName(res.Run.Model) != "claude-haiku" || res.Run.Effort != "" {
			t.Fatalf("got model=%q effort=%q, want claude-haiku with empty effort", modelName(res.Run.Model), res.Run.Effort)
		}
	})
}

func TestTaggedModelPreferredForMatchingDossier(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	t.Run("dossier tag prefers matching model across pools", func(t *testing.T) {
		tx, d, _, poolA := seedBasicFixture(now)
		poolA.Models = []string{"model-alpha"}
		poolA.ModelCapabilities = []domain.ModelCapability{
			{Name: "model-alpha", Tier: domain.TierMid, Tags: []string{"code"}},
		}
		poolB := poolA
		poolB.ID = "pool-b"
		poolB.Runtime = "claude"
		poolB.Models = []string{"model-beta"}
		poolB.ModelCapabilities = []domain.ModelCapability{
			{Name: "model-beta", Tier: domain.TierMid, Tags: []string{"design"}},
		}
		tx.pools[poolA.ID] = poolA
		tx.pools[poolB.ID] = poolB

		d.Tags = []string{"design"}
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || res.Run == nil {
			t.Fatalf("expected queued run, got %+v", res)
		}
		if modelName(res.Run.Model) != "model-beta" {
			t.Fatalf("model = %q, want %q (tagged design)", modelName(res.Run.Model), "model-beta")
		}
	})

	t.Run("dossier tag prefers matching model within same pool", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pool.Models = []string{"alpha-mid", "beta-mid"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "alpha-mid", Tier: domain.TierMid, Tags: []string{"code"}},
			{Name: "beta-mid", Tier: domain.TierMid, Tags: []string{"design"}},
		}
		tx.pools[pool.ID] = pool

		d.Tags = []string{"design"}
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || modelName(res.Run.Model) != "beta-mid" {
			t.Fatalf("model = %q, want %q", modelName(res.Run.Model), "beta-mid")
		}
	})

	t.Run("tagged model with no matching work tag falls back to an untagged model", func(t *testing.T) {
		// Suitability (SPEC §4.3 requirement 2): a model that declares tags is eligible only
		// for work whose tags intersect them, so model-alpha (tagged "code") never takes this
		// dossier's "security-audit" work; the untagged model-generic stays eligible for
		// anything and wins.
		tx, d, _, pool := seedBasicFixture(now)
		pool.Models = []string{"model-alpha", "model-generic"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "model-alpha", Tier: domain.TierMid, Tags: []string{"code"}},
			{Name: "model-generic", Tier: domain.TierMid},
		}
		tx.pools[pool.ID] = pool

		d.Tags = []string{"security-audit"}
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || modelName(res.Run.Model) != "model-generic" {
			t.Fatalf("expected the untagged fallback model-generic, got queued=%v model=%q cause=%q", res.Queued, modelName(res.Run.Model), res.Cause)
		}
	})

	t.Run("reviewer role prefers model tagged review", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pool.Runtime = "claude"
		pool.Models = []string{"model-general", "model-reviewer"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "model-general", Tier: domain.TierMid, Tags: []string{"code"}},
			{Name: "model-reviewer", Tier: domain.TierMid, Tags: []string{"review"}},
		}
		tx.pools[pool.ID] = pool

		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("delivery"), IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunReviewer, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || modelName(res.Run.Model) != "model-reviewer" {
			t.Fatalf("model = %q, want %q", modelName(res.Run.Model), "model-reviewer")
		}
	})

	t.Run("lowest effort request picks the model's cheapest declared effort", func(t *testing.T) {
		caps := []domain.ModelCapability{
			{Name: "gpt-6.3-astra", Tier: domain.TierMid, Efforts: []domain.EffortProfile{{Name: "low"}, {Name: "medium", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}},
		}

		tx, d, _, pool := seedBasicFixture(now)
		pool.Models = []string{"gpt-6.3-astra"}
		pool.ModelCapabilities = caps
		tx.pools[pool.ID] = pool

		sched := New(&seqIDs{})
		plain, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		// RunWorker's base tier floor is TierMid, so the default effort is the lowest one
		// that meets it ("medium"), not the model's own lowest declared effort ("low").
		if !plain.Queued || plain.Run.Effort != "medium" {
			t.Fatalf("default effort = %q, want %q (role's tier floor)", plain.Run.Effort, "medium")
		}

		tx2, d2, _, pool2 := seedBasicFixture(now)
		pool2.Models = []string{"gpt-6.3-astra"}
		pool2.ModelCapabilities = caps
		tx2.pools[pool2.ID] = pool2

		low, err := sched.Enqueue(context.Background(), tx2, EnqueueRequest{
			DossierID: d2.ID, Role: domain.RunWorker, Now: now, LowestEffort: true,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !low.Queued || low.Run.Effort != "low" {
			t.Fatalf("lowest effort = %q, want %q (model's own lowest declared effort)", low.Run.Effort, "low")
		}
		if !low.Run.LowestEffort {
			t.Fatal("queued run must record that it asked for the lowest declared effort")
		}
		if low.Run.ModelTier == nil || *low.Run.ModelTier != string(domain.TierLow) {
			t.Fatalf("lowest effort must report low, got %v", low.Run.ModelTier)
		}
	})
}

func TestRetryAcceptsUntriedHigherProfile(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	failure := domain.FailureCapability
	for _, tc := range []struct {
		name string
		caps []domain.ModelCapability
		want []string
	}{
		{
			name: "untried high and fallback",
			caps: []domain.ModelCapability{
				{Name: "alice", Tier: domain.TierMid, Cost: costPtr(1), Efforts: []domain.EffortProfile{{Name: "medium", Tier: domain.TierMid}}},
				{Name: "bob", Tier: domain.TierHigh, Cost: costPtr(2), Efforts: []domain.EffortProfile{{Name: "high", Tier: domain.TierHigh}}},
			},
			want: []string{"alice@medium", "bob@high", "bob@high"},
		},
		{
			name: "GPT profiles",
			caps: []domain.ModelCapability{
				{Name: "sol", Tier: domain.TierHigh, Efforts: []domain.EffortProfile{
					{Name: "medium", Tier: domain.TierMid, Cost: costPtr(1)},
					{Name: "xhigh", Tier: domain.TierHigh, Cost: costPtr(2)},
				}},
				{Name: "astra", Tier: domain.TierStrong, Cost: costPtr(3), Efforts: []domain.EffortProfile{{Name: "high", Tier: domain.TierStrong}}},
			},
			want: []string{"sol@medium", "sol@xhigh", "astra@high", "astra@high"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for failures, want := range tc.want {
				tx, d, first, pool := seedBasicFixture(now)
				second := first
				second.ID = "node-2"
				tx.nodes[second.ID] = second
				pool.Models, pool.ModelCapabilities = nil, tc.caps[:1]
				tx.pools[pool.ID] = pool
				pool.ID, pool.NodeID, pool.ModelCapabilities = "pool-b", second.ID, tc.caps[1:]
				tx.pools[pool.ID] = pool
				for range failures {
					d.Attempts = append(d.Attempts, domain.Attempt{IntentRev: d.Intent.Rev, FailureClass: &failure})
				}
				tx.dossiers[d.ID] = d
				sched := New(&seqIDs{})
				res, err := sched.Enqueue(t.Context(), tx, EnqueueRequest{
					DossierID: d.ID, Role: domain.RunWorker, Now: now,
				})
				if err != nil || !res.Queued || res.Run == nil {
					t.Fatalf("%d failures: enqueue = %+v, %v", failures, res, err)
				}
				if got := modelName(res.Run.Model) + "@" + res.Run.Effort; got != want {
					t.Errorf("%d failures: picked %s, want %s", failures, got, want)
				}
				pickedNode := tx.pools[res.Run.PoolID].NodeID
				if pickedNode == second.ID && failures > 0 {
					lease, err := sched.Pull(t.Context(), tx, PullRequest{NodeID: first.ID, Now: now})
					if err != nil || lease.Leased {
						t.Fatalf("%d failures: weaker node pull = %+v, %v", failures, lease, err)
					}
				}
				lease, err := sched.Pull(t.Context(), tx, PullRequest{NodeID: pickedNode, Now: now})
				if err != nil || !lease.Leased || modelName(lease.Run.Model)+"@"+lease.Run.Effort != want {
					t.Fatalf("%d failures: eligible node pull = %+v, %v", failures, lease, err)
				}
			}
		})
	}
}
