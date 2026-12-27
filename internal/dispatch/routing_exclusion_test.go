package dispatch

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestExcludedRuntimeGetsNoModelRun(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	_, d, node, codex := seedBasicFixture(now)
	claude := codex
	claude.ID, claude.Runtime = "pool-b", "claude"
	claude.Models = []string{"claude-mid"}
	claude.ModelCapabilities = []domain.ModelCapability{{Name: "claude-mid", Tier: domain.TierMid}}
	nodes, pools := []domain.Node{node}, []domain.PoolSnapshot{codex, claude}

	runtimes := func(role domain.RunRole, caps ...string) (got []string, out filterOutcome) {
		d.RequiredCapabilities = caps
		out = filterArms(nodes, pools, &d, role, tierFacts{}, "", nil, now, nil, nil)
		for _, arm := range out.survivors {
			got = append(got, arm.pool.Runtime+"/"+modelName(arm.model))
		}
		return got, out
	}
	// Worker, reviewer and auditor runs stay off an excluded runtime.
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunAuditor} {
		got, _ := runtimes(role, "not:codex")
		if len(got) != 1 || got[0] != "claude/claude-mid" {
			t.Fatalf("%s with not:codex: survivors %v", role, got)
		}
	}
	// A pinned model restricts the worker only; not: with a model removes just that model.
	if got, _ := runtimes(domain.RunWorker, "codex/codex-mid"); len(got) != 1 || got[0] != "codex/codex-mid" {
		t.Fatalf("pinned worker survivors = %v", got)
	}
	if got, _ := runtimes(domain.RunReviewer, "codex/codex-mid"); !slices.Contains(got, "claude/claude-mid") || !slices.Contains(got, "codex/codex-high") {
		t.Fatalf("a worker pin must not restrict the reviewer: %v", got)
	}
	got, _ := runtimes(domain.RunWorker, "not:codex/codex-mid")
	for _, g := range got {
		if g == "codex/codex-mid" {
			t.Fatalf("excluded model survived: %v", got)
		}
	}
	if len(got) == 0 {
		t.Fatal("other models must survive a model exclusion")
	}
	// Verifier and merge runs use no model and are not affected.
	for _, role := range []domain.RunRole{domain.RunVerifier, domain.RunMerge} {
		if got, _ := runtimes(role, "not:codex", "not:claude"); len(got) != 1 || got[0] != "/" {
			t.Fatalf("%s must ignore exclusions: %v", role, got)
		}
	}
	// Review fallback: with no other vendor left, the same runtime still reviews.
	if got, _ := runtimes(domain.RunReviewer, "not:claude"); len(got) == 0 || slices.Contains(got, "claude/claude-mid") {
		t.Fatalf("fallback survivors = %v", got)
	}
	// Rules that leave no pool wait with the capability reason.
	if got, out := runtimes(domain.RunWorker, "not:codex", "not:claude"); len(got) != 0 || out.rejection != RejectCapabilities {
		t.Fatalf("no pool: survivors %v, rejection %q", got, out.rejection)
	}
	// An unlisted model runs on any eligible pool of its runtime, with empty tier and cost.
	if got, out := runtimes(domain.RunWorker, "codex/other-model"); len(got) != 1 || got[0] != "codex/other-model" || out.survivors[0].tier != "" || out.survivors[0].cost != nil {
		t.Fatalf("unlisted pinned model: survivors %v, tier=%q cost=%v", got, out.survivors[0].tier, out.survivors[0].cost)
	}
	// The wait reason comes from the first filter that fails. With codex out of quota, claude
	// excluded by model has no model left at stage 3, so the item waits for quota.
	retry := now.Add(time.Hour)
	blocked := codex
	blocked.Circuit, blocked.RetryAt = domain.CircuitOpen, &retry
	pools = []domain.PoolSnapshot{blocked, claude}
	if got, out := runtimes(domain.RunWorker, "not:claude/claude-mid"); len(got) != 0 || out.rejection != RejectQuota || out.waitReason != domain.WaitQuota {
		t.Fatalf("excluded model, other pool out of quota: survivors %v, rejection %q, wait %q", got, out.rejection, out.waitReason)
	}
	// An unlisted model on an out-of-quota runtime waits on quota, not capabilities.
	if got, out := runtimes(domain.RunWorker, "codex/unknown-model"); len(got) != 0 || out.rejection != RejectQuota || out.waitReason != domain.WaitQuota {
		t.Fatalf("unlisted pinned model, pool out of quota: survivors %v, rejection %q, wait %q", got, out.rejection, out.waitReason)
	}
}

func TestCoordinatorAvoidsRuntimeExcludedByItsItems(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	// leaseRuntime queues one coordinator run for the shard, whose pack was built from
	// triggers on items with the given required capabilities, and returns the leased runtime.
	leaseRuntime := func(t *testing.T, waiting domain.WaitingOn, items ...[]string) (string, bool) {
		tx, base, node, codex := seedBasicFixture(now)
		claude := codex
		claude.ID, claude.Runtime = "pool-b", "claude"
		tx.pools[claude.ID] = claude
		run := domain.Run{ID: "run-coord", Role: domain.RunCoordinator, ShardKey: "KR:kr-1", QueuedAt: now}
		tx.runs[run.ID] = run
		for i, caps := range items {
			d := base
			d.ID = domain.ID("item-" + string(rune('a'+i)))
			d.RequiredCapabilities = caps
			d.WaitingOn = waiting
			tx.dossiers[d.ID] = d
			tx.triggers = append(tx.triggers, domain.WakeTrigger{
				ID: domain.ID("trig-" + string(d.ID)), ShardKey: "KR:kr-1", DossierID: d.ID, ConsumedByRunID: &run.ID,
			})
		}
		got, err := New(&seqIDs{prefix: "coord"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(time.Second)})
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
		if !got.Leased {
			return "", false
		}
		return got.Run.Runtime, true
	}

	if rt, ok := leaseRuntime(t, "", []string{"not:codex"}, nil); !ok || rt != "claude" {
		t.Fatalf("one excluding item: leased=%v runtime=%q, want claude", ok, rt)
	}
	if _, ok := leaseRuntime(t, "", nil, []string{"go"}); !ok {
		t.Fatal("a shard without an excluding item must lease")
	}
	if rt, ok := leaseRuntime(t, "", []string{"not:codex"}, []string{"not:claude"}); ok {
		t.Fatalf("the union leaves no pool, but the run leased on %q", rt)
	}
	// An item that started waiting on a human after the pack was built still counts.
	if rt, ok := leaseRuntime(t, domain.WaitHuman, []string{"not:codex"}); !ok || rt != "claude" {
		t.Fatalf("item waiting on a human: leased=%v runtime=%q, want claude", ok, rt)
	}
}
