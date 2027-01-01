package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestNamedModelNeedsAListingPool(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	pullWorker := func(t *testing.T, runtime string, effortInModel, empty bool, caps []string, minTier *domain.ModelTier) PullResult {
		t.Helper()
		tx, d, node, pool := seedBasicFixture(now)
		lowCost := 0.25
		node.Runtimes = []string{runtime}
		pool.Runtime = runtime
		pool.EffortInModel = effortInModel
		pool.Models = []string{"codex-low", "codex-mid", "gemini-2.5-pro"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "codex-low", Tier: domain.TierLow, Cost: &lowCost, Efforts: []domain.EffortProfile{{Name: "low", Tier: domain.TierLow, Cost: &lowCost}}},
			{Name: "codex-mid", Tier: domain.TierMid},
			{Name: "gemini-2.5-pro", Tier: domain.TierHigh, Cost: &lowCost, Efforts: []domain.EffortProfile{{Name: "high", Tier: domain.TierHigh, Cost: &lowCost}}},
		}
		if empty {
			pool.Models, pool.ModelCapabilities = nil, nil
		}
		d.RequiredCapabilities = caps
		d.MinModelTier = minTier
		tx.nodes[node.ID] = node
		tx.pools[pool.ID] = pool
		tx.dossiers[d.ID] = d

		sched := New(&seqIDs{prefix: "nm"})
		enq, err := sched.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue(%v): %+v err=%v", caps, enq, err)
		}
		pulled, err := sched.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(time.Second)})
		if err != nil || !pulled.Leased {
			t.Fatalf("Pull(%v): leased=%v err=%v", caps, pulled.Leased, err)
		}
		return pulled
	}

	t.Run("only pools declaring the exact name qualify", func(t *testing.T) {
		_, d, node, pool := seedBasicFixture(now)
		d.RequiredCapabilities = []string{"codex/codex-low"}
		other, names, caps := pool, pool, pool
		other.Models, other.ModelCapabilities = []string{"codex-mid"}, nil
		names.ID, names.ModelCapabilities = "names", nil
		caps.ID, caps.Models = "caps", nil
		out := filterArms([]domain.Node{node}, []domain.PoolSnapshot{other, names, caps}, &d, domain.RunWorker, tierFacts{}, "", nil, now, nil, nil)
		if len(out.survivors) != 2 || out.survivors[0].pool.ID != caps.ID || out.survivors[1].pool.ID != names.ID {
			t.Fatalf("eligible pools = %+v", out.survivors)
		}
	})

	t.Run("removal after enqueue prevents a lease", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		d.RequiredCapabilities = []string{"codex/codex-low"}
		tx.dossiers[d.ID] = d
		sched := New(&seqIDs{prefix: "nm"})
		enq, err := sched.Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue: %+v err=%v", enq, err)
		}
		pool.Models, pool.ModelCapabilities = []string{"codex-mid"}, nil
		tx.pools[pool.ID] = pool
		pulled, err := sched.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Now: now.Add(time.Second)})
		if err != nil || pulled.Leased {
			t.Fatalf("Pull after removal: %+v err=%v", pulled, err)
		}
	})

	t.Run("listed model keeps declared tier, effort and cost", func(t *testing.T) {
		pulled := pullWorker(t, "codex", false, false, []string{"codex/codex-low"}, nil)
		run := *pulled.Run
		if !pulled.NamedModel || modelName(run.Model) != "codex-low" || run.ModelTier == nil || *run.ModelTier != string(domain.TierLow) || run.Effort != "low" {
			t.Fatalf("listed run = named:%v model:%q tier:%v effort:%q, want true/codex-low/low/low", pulled.NamedModel, modelName(run.Model), run.ModelTier, run.Effort)
		}
	})

	t.Run("effort-in-model pool records no unapplied effort even under a custom runtime name", func(t *testing.T) {
		pulled := pullWorker(t, "alice-runtime", true, false, []string{"alice-runtime/gemini-2.5-pro"}, nil)
		run := *pulled.Run
		if !pulled.NamedModel || modelName(run.Model) != "gemini-2.5-pro" || run.ModelTier == nil || *run.ModelTier != string(domain.TierHigh) || run.Effort != "" {
			t.Fatalf("custom effort-in-model run = named:%v model:%q tier:%v effort:%q, want true/gemini-2.5-pro/high/empty", pulled.NamedModel, modelName(run.Model), run.ModelTier, run.Effort)
		}
	})

	t.Run("continued session of a named effort-in-model run records no unapplied effort", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		node.Runtimes, pool.Runtime, pool.EffortInModel = []string{"alice-runtime"}, "alice-runtime", true
		pool.Models = []string{"gemini-2.5-pro"}
		pool.ModelCapabilities = []domain.ModelCapability{{Name: "gemini-2.5-pro", Tier: domain.TierHigh, Efforts: []domain.EffortProfile{{Name: "high", Tier: domain.TierHigh}}}}
		d.RequiredCapabilities = []string{"alice-runtime/gemini-2.5-pro"}
		tx.nodes[node.ID], tx.pools[pool.ID], tx.dossiers[d.ID] = node, pool, d
		model, failed := "gemini-2.5-pro", domain.RunFailed
		prior := domain.Run{ID: "prior", DossierID: &d.ID, Role: domain.RunWorker, Runtime: "alice-runtime", Model: &model, Effort: "high", NodeID: node.ID,
			IntentRev: d.Intent.Rev, SessionID: "sess-1", EndedAt: &now, Outcome: &failed}
		next := domain.Run{ID: "next", DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev, QueuedAt: now.Add(-time.Minute),
			RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer, ResumeNodeID: node.ID, ResumeRunID: prior.ID}
		tx.runs[prior.ID], tx.runs[next.ID] = prior, next
		tx.endsWith(prior, 1000)
		pulled, err := New(&seqIDs{prefix: "nm"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(time.Second)})
		if err != nil || !pulled.Leased {
			t.Fatalf("Pull: %+v err=%v", pulled, err)
		}
		if run := *pulled.Run; run.SessionID != "sess-1" || run.Effort != "" {
			t.Fatalf("continued run: session %q effort %q, want sess-1 and no effort", run.SessionID, run.Effort)
		}
	})

	t.Run("pool without declarations accepts a name with empty tier, effort and reserved cost", func(t *testing.T) {
		pulled := pullWorker(t, "codex", false, true, []string{"codex/gpt-99-preview"}, nil)
		run := *pulled.Run
		if !pulled.NamedModel || modelName(run.Model) != "gpt-99-preview" {
			t.Fatalf("named=%v model=%q, want true/gpt-99-preview", pulled.NamedModel, modelName(run.Model))
		}
		if run.ModelTier != nil {
			t.Fatalf("unlisted ModelTier = %q, want nil (never mid)", *run.ModelTier)
		}
		if run.Effort != "" || run.ReservedCost != 0 {
			t.Fatalf("unlisted effort=%q reserved=%v, want empty and 0", run.Effort, run.ReservedCost)
		}
	})

	t.Run("named model wins over stated minimum tier and RunForbidden allows it", func(t *testing.T) {
		high := domain.TierHigh
		run := *pullWorker(t, "codex", false, false, []string{"codex/codex-low"}, &high).Run
		if modelName(run.Model) != "codex-low" || run.ModelTier == nil || *run.ModelTier != string(domain.TierLow) {
			t.Fatalf("named below min tier = model:%q tier:%v, want codex-low/low", modelName(run.Model), run.ModelTier)
		}
		d := domain.Dossier{RequiredCapabilities: []string{"codex/codex-low"}, MinModelTier: &high}
		if RunForbidden(d, run, nil, []domain.PoolSnapshot{{Runtime: "codex"}}) {
			t.Fatal("RunForbidden must allow a named worker model below min_model_tier")
		}
	})
}

func TestQuotaFamilyRule(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	_, d, node, base := seedBasicFixture(now)
	node.Runtimes = []string{"agy-gemini", "agy-claude", "agy"}

	gem := base
	gem.ID, gem.Runtime, gem.Vendor = "pool-gem", "agy-gemini", "google"
	gem.QuotaFamily = "gemini"
	// Mixed declared models (sorted with claude first) must still follow probed QuotaFamily.
	gem.Models = []string{"claude-sonnet-4", "gemini-2.5-pro"}
	gem.ModelCapabilities = []domain.ModelCapability{
		{Name: "claude-sonnet-4", Tier: domain.TierHigh},
		{Name: "gemini-2.5-pro", Tier: domain.TierHigh},
	}

	cl := base
	cl.ID, cl.Runtime, cl.Vendor = "pool-cl", "agy-claude", "anthropic"
	cl.QuotaFamily = "claude/gpt"
	cl.Models = []string{"claude-sonnet-4", "gemini-2.5-pro"}
	cl.ModelCapabilities = []domain.ModelCapability{
		{Name: "claude-sonnet-4", Tier: domain.TierHigh},
		{Name: "gemini-2.5-pro", Tier: domain.TierHigh},
	}

	// Cross-family requests on mixed-list pools are refused in both directions with a working alternative.
	d.RequiredCapabilities = []string{"agy-gemini/claude-opus-5"}
	out := filterArms([]domain.Node{node}, []domain.PoolSnapshot{gem, cl}, &d, domain.RunWorker, tierFacts{}, "", nil, now, nil, nil)
	if out.rejection != RejectCapabilities || !strings.Contains(out.cause, "agy-gemini") ||
		!strings.Contains(out.cause, "claude-opus-5") || !strings.Contains(out.cause, "agy-claude/claude-opus-5") {
		t.Fatalf("cross-family outcome = rejection:%q cause:%q", out.rejection, out.cause)
	}
	d.RequiredCapabilities = []string{"agy-claude/gemini-3-ultra"}
	out = filterArms([]domain.Node{node}, []domain.PoolSnapshot{gem, cl}, &d, domain.RunWorker, tierFacts{}, "", nil, now, nil, nil)
	if out.rejection != RejectCapabilities || !strings.Contains(out.cause, "agy-claude") ||
		!strings.Contains(out.cause, "gemini-3-ultra") || !strings.Contains(out.cause, "agy-gemini/gemini-3-ultra") {
		t.Fatalf("reverse cross-family outcome = rejection:%q cause:%q", out.rejection, out.cause)
	}

	// A runtime whose probe reports no quota family never refuses by family.
	plain := base
	plain.ID, plain.Runtime, plain.Vendor = "pool-plain", "codex", "openai"
	plain.Models, plain.ModelCapabilities = []string{"gemini-3-ultra"}, nil
	node.Runtimes = append(node.Runtimes, "codex")
	d.RequiredCapabilities = []string{"codex/gemini-3-ultra"}
	out = filterArms([]domain.Node{node}, []domain.PoolSnapshot{plain}, &d, domain.RunWorker, tierFacts{}, "", nil, now, nil, nil)
	if len(out.survivors) != 1 || out.survivors[0].pool.ID != plain.ID {
		t.Fatalf("empty QuotaFamily must not refuse, got survivors=%+v rejection=%q", out.survivors, out.rejection)
	}

	// A matching family still needs a declaration.
	d.RequiredCapabilities = []string{"agy-gemini/gemini-3-ultra"}
	out = filterArms([]domain.Node{node}, []domain.PoolSnapshot{gem, cl}, &d, domain.RunWorker, tierFacts{}, "", nil, now, nil, nil)
	if len(out.survivors) != 0 || out.rejection != RejectCapabilities {
		t.Fatalf("same-family unlisted survivors = %+v", out.survivors)
	}

	// Two pools sharing one runtime pick the matching family pool (right quota and vendor).
	gem.Runtime, cl.Runtime = "agy", "agy"
	d.RequiredCapabilities = []string{"agy/claude-sonnet-4"}
	out = filterArms([]domain.Node{node}, []domain.PoolSnapshot{gem, cl}, &d, domain.RunWorker, tierFacts{}, "", nil, now, nil, nil)
	if len(out.survivors) != 1 || out.survivors[0].pool.ID != cl.ID || out.survivors[0].pool.Vendor != "anthropic" {
		t.Fatalf("shared-runtime family survivors = %+v, want pool-cl (anthropic)", out.survivors)
	}
}

func TestPreferredModelNeverReachesAnotherRuntime(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	_, d, node, pool := seedBasicFixture(now)
	node.Runtimes = []string{"agy", "codex"}
	pool.Runtime, pool.Models, pool.ModelCapabilities = "agy", []string{"gemini-2.5-pro"}, nil
	survivors := func(entry string) []armCandidate {
		d.RequiredCapabilities = []string{entry}
		return filterArms([]domain.Node{node}, []domain.PoolSnapshot{pool}, &d, domain.RunWorker, tierFacts{}, "", nil, now, nil, nil).survivors
	}
	if got := survivors("prefer:codex/gpt-99"); len(got) != 1 || got[0].namedModel || modelName(got[0].model) != "gemini-2.5-pro" {
		t.Fatalf("preferred codex model on an agy pool = %+v, want the pool's own model", got)
	}
	if got := survivors("codex/gpt-99"); len(got) != 0 {
		t.Fatalf("named codex model on an agy pool = %+v, want no arm", got)
	}
}

func TestPreferredRuntimeDoesNotHoldForItsFirstCheck(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)
	node.Runtimes = []string{"agy", "claude"}
	pool.Runtime, pool.Models, pool.ModelCapabilities = "agy", []string{"gemini-2.5-pro"}, nil
	d.RequiredCapabilities = []string{"prefer:claude"}
	tx.nodes[node.ID], tx.pools[pool.ID], tx.dossiers[d.ID] = node, pool, d
	sched := New(&seqIDs{prefix: "pc"})
	if enq, err := sched.Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now}); err != nil || !enq.Queued {
		t.Fatalf("Enqueue: %+v err=%v", enq, err)
	}
	res, err := sched.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Now: now,
		Capacity: &domain.NodeCapacity{More: 1, Checking: []string{"claude"}}})
	if err != nil || !res.Leased || res.Run.Runtime != "agy" {
		t.Fatalf("pull during claude's first check = %+v, %v, want agy", res, err)
	}
}

// A pool can still be open from the process before a restart. Its runtime takes no work on the
// node until the first check there ends, and a runtime that passed takes work at once.
func TestUncheckedRuntimeTakesNoWork(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		need, checking []string
		want           string
	}{
		{name: "unchecked", need: []string{"agy"}, checking: []string{"agy"}},
		{name: "checked", need: []string{"agy"}, want: "agy"},
		{name: "other runtime passed", checking: []string{"agy"}, want: "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, node, pool := seedBasicFixture(now)
			node.Runtimes = []string{"agy", "claude"}
			for _, runtime := range node.Runtimes {
				pool.ID, pool.Runtime, pool.ModelCapabilities = domain.ID("pool-"+runtime), runtime, nil
				tx.pools[pool.ID] = pool
			}
			d.RequiredCapabilities = tc.need
			tx.nodes[node.ID], tx.dossiers[d.ID] = node, d
			sched := New(&seqIDs{prefix: "uc"})
			if enq, err := sched.Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now}); err != nil || !enq.Queued {
				t.Fatalf("Enqueue: %+v err=%v", enq, err)
			}
			res, err := sched.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Now: now, Capacity: &domain.NodeCapacity{More: 1, Checking: tc.checking}})
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if res.Leased {
				got = res.Run.Runtime
			}
			if got != tc.want {
				t.Fatalf("leased on %q, want %q", got, tc.want)
			}
		})
	}
}
