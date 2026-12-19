package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestTaggedModelOnlyTakesMatchingWork verifies evaluation requirement 2: a model that
// declares tags is eligible only for work whose tags intersect them -- the dossier's own
// example, a vision/computer-use model tagged "ui" never taking work tagged "code" -- while an
// untagged model stays eligible for everything.
func TestTaggedModelOnlyTakesMatchingWork(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	t.Run("a ui-tagged model never takes code-tagged work", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pool.Models = []string{"vision-ui", "coder-general"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "vision-ui", Tier: domain.TierMid, Tags: []string{"ui"}},
			{Name: "coder-general", Tier: domain.TierMid, Tags: []string{"code"}},
		}
		tx.pools[pool.ID] = pool

		d.Tags = []string{"code"}
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || modelName(res.Run.Model) != "coder-general" {
			t.Fatalf("expected the code-tagged model, got queued=%v model=%q cause=%q", res.Queued, modelName(res.Run.Model), res.Cause)
		}
	})

	t.Run("a tagged model with no eligible untagged fallback leaves the work waiting on budget", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pool.Models = []string{"vision-ui"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "vision-ui", Tier: domain.TierMid, Tags: []string{"ui"}},
		}
		tx.pools[pool.ID] = pool

		d.Tags = []string{"code"}
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if res.Queued {
			t.Fatalf("expected the ui-tagged model to be ineligible for code-tagged work, got queued model=%q", modelName(res.Run.Model))
		}
	})

	t.Run("an untagged model stays eligible for everything", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pool.Models = []string{"vision-ui", "generalist"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "vision-ui", Tier: domain.TierMid, Tags: []string{"ui"}},
			{Name: "generalist", Tier: domain.TierMid},
		}
		tx.pools[pool.ID] = pool

		d.Tags = []string{"code"}
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{})
		res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !res.Queued || modelName(res.Run.Model) != "generalist" {
			t.Fatalf("expected the untagged model to remain eligible, got queued=%v model=%q cause=%q", res.Queued, modelName(res.Run.Model), res.Cause)
		}
	})
}

// TestSuitabilityIncludesTaskType: a dossier tagged only by language ("go") with task type
// "code" must stay routable to models whose declared specialty is "code" (live 12-19: every
// such dossier stalled as waiting_on budget once tag suitability shipped).
func TestSuitabilityIncludesTaskType(t *testing.T) {
	d := &domain.Dossier{Tags: []string{"go"}, TaskType: "code"}
	if !tagsIntersect([]string{"code", "docs"}, suitabilityTags(d)) {
		t.Fatalf("model tagged code/docs ineligible for a go-tagged code dossier: suitability tags = %v", suitabilityTags(d))
	}
	if tagsIntersect([]string{"ui"}, suitabilityTags(d)) {
		t.Fatal("a ui-only model became eligible for code work")
	}
}
