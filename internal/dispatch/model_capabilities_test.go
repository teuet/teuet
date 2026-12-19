package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestDeclaredModelTierOverridesNameInference(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	t.Run("unclassified name with declared strong tier serves coordinator and strong worker", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		pool.Models = []string{"gpt-5-mid", "gpt-6.3-astra"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "gpt-6.3-astra", Tier: domain.TierStrong, Efforts: domain.PlainEfforts("medium", "high", "xhigh")},
		}
		tx.pools[pool.ID] = pool

		if !CoordinatorPoolConfigured([]domain.Node{node}, []domain.PoolSnapshot{pool}) {
			t.Fatal("CoordinatorPoolConfigured = false, want true for declared strong model")
		}

		// The inferred mid-tier model also serves the coordinator without the declaration.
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

	t.Run("declared tier overrides conflicting name token", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		// "mini" would normally infer TierLow, and "opus" would normally infer TierStrong.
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

	t.Run("plain model names keep name-token inference unchanged", func(t *testing.T) {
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
		if !res.Queued || modelName(res.Run.Model) != "claude-sonnet" || res.Run.Effort != "" {
			t.Fatalf("got model=%q effort=%q, want claude-sonnet with empty effort", modelName(res.Run.Model), res.Run.Effort)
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
			{Name: "gpt-6.3-astra", Tier: domain.TierMid, Efforts: domain.PlainEfforts("low", "medium", "high")},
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
		if low.Run.ModelTier == nil || *low.Run.ModelTier != string(domain.TierMid) {
			t.Fatalf("lowest effort must not change the selected model tier, got %v", low.Run.ModelTier)
		}
	})
}

// TestEscalationPicksNextEffortProfile locks the capability-failure step to the next
// declared (model, effort) profile. Cost order across pools must not jump to a higher
// tier whose effort is empty while a model that still meets the floor has a higher
// declared effort left.
func TestEscalationPicksNextEffortProfile(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, _, pool := seedBasicFixture(now)
	fc := domain.FailureCapability
	d.Attempts = []domain.Attempt{{
		AttemptNo: 1, IntentRev: d.Intent.Rev, FailureClass: &fc, CountsAgainstBudget: true,
	}}
	tx.dossiers[d.ID] = d

	pool.ID = "pool-cheap"
	pool.Runtime = "codex"
	pool.Models = []string{"plain-high"}
	pool.ModelCapabilities = []domain.ModelCapability{
		{Name: "plain-high", Tier: domain.TierHigh, Cost: costPtr(0.1)},
	}
	ladder := pool
	ladder.ID = "pool-ladder"
	ladder.Runtime = "claude"
	ladder.Models = []string{"astra-mid", "astra-strong"}
	ladder.ModelCapabilities = []domain.ModelCapability{
		{Name: "astra-mid", Tier: domain.TierMid, Efforts: domain.PlainEfforts("low", "medium", "high"), Cost: costPtr(1)},
		{Name: "astra-strong", Tier: domain.TierStrong, Efforts: domain.PlainEfforts("medium", "high", "xhigh"), Cost: costPtr(2)},
	}
	tx.pools = map[domain.ID]domain.PoolSnapshot{pool.ID: pool, ladder.ID: ladder}

	res, err := New(&seqIDs{}).Enqueue(context.Background(), tx, EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Now: now,
	})
	if err != nil {
		t.Fatalf("Enqueue error: %v", err)
	}
	if !res.Queued || res.Run == nil {
		t.Fatalf("expected queued run, got %+v", res)
	}
	if modelName(res.Run.Model) != "astra-mid" || res.Run.Effort != "high" {
		t.Fatalf("1st capability failure selected model=%s effort=%q, want astra-mid / high", modelName(res.Run.Model), res.Run.Effort)
	}
}
