package dispatch

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// A mechanical rebase rework (dossier goal: route it to the fleet's cheapest declared
// model, not just the cheapest effort of whichever model already meets the role's usual
// tier floor) must prefer a node that declares the lowest tier over the role's normal
// mid-tier default, even when that model has no per-model effort ladder of its own.
func TestRebaseReworkPrefersLowestTierModel(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, _, _ := seedBasicFixture(now)

	sched := New(&seqIDs{})
	res, err := enqueueRouted(t, sched, tx, EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Now: now, LowestEffort: true,
	})
	if err != nil {
		t.Fatalf("Enqueue error: %v", err)
	}
	if !res.Queued || res.Run == nil {
		t.Fatalf("expected queued run, got %+v", res)
	}
	if modelName(res.Run.Model) != "codex-low" {
		t.Fatalf("model = %q, want %q (fleet's lowest declared tier)", modelName(res.Run.Model), "codex-low")
	}
	if res.Run.ModelTier == nil || *res.Run.ModelTier != string(domain.TierLow) {
		t.Fatalf("model_tier = %v, want low", res.Run.ModelTier)
	}
	if !res.Run.LowestEffort {
		t.Fatal("queued run must record that it asked for the lowest declared effort")
	}
}

// When no low-tier model is routable at all (none declared in the fleet, so none ever
// reaches the candidate pool), a rebase rework must fall back to the next cheapest tier
// that is actually available while respecting the dossier minimum.
func TestRebaseReworkFallsBackWhenNoLowTier(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, _, pool := seedBasicFixture(now)
	// No low-tier model exists, and the dossier minimum permits mid-tier models.
	pool.Models = pool.Models[1:]
	pool.ModelCapabilities = pool.ModelCapabilities[1:]
	tx.pools[pool.ID] = pool
	d.MinModelTier = tierPtr(domain.TierMid)
	tx.dossiers[d.ID] = d

	sched := New(&seqIDs{})
	res, err := enqueueRouted(t, sched, tx, EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Now: now, LowestEffort: true,
	})
	if err != nil {
		t.Fatalf("Enqueue error: %v", err)
	}
	if !res.Queued || res.Run == nil {
		t.Fatalf("expected queued run, got %+v", res)
	}
	if modelName(res.Run.Model) != "codex-mid" {
		t.Fatalf("model = %q, want %q (lowest tier actually routable)", modelName(res.Run.Model), "codex-mid")
	}
	if res.Run.ModelTier == nil || *res.Run.ModelTier != string(domain.TierMid) {
		t.Fatalf("model_tier = %v, want mid", res.Run.ModelTier)
	}
}

func costPtr(c float64) *float64 { return &c }

// tierPreferScorer scores a mid-tier arm above a low-tier one and never marks either
// explored, isolating the cost order from the exploration tiebreak.
type tierPreferScorer struct{}

func (tierPreferScorer) ScoreArms(_ context.Context, _ store.Reader, req genome.ScoreRequest) ([]genome.ScoredArm, error) {
	arms := make([]genome.ScoredArm, 0, len(req.Candidates))
	for _, arm := range req.Candidates {
		score := 1.0
		if arm.Tier == domain.TierMid {
			score = 2.0
		}
		arms = append(arms, genome.ScoredArm{Candidate: arm, Score: score})
	}
	return arms, nil
}

func (tierPreferScorer) BriefContext(context.Context, store.Reader, string, domain.RunRole, []string) (genome.BriefContext, error) {
	return genome.BriefContext{}, nil
}

// Under a measured router, a below-floor arm must not win on cost: the KR goal is cost
// order "among models meeting the tier floor," and the measured score already reflects
// that preference once the routing bucket has enough runs.
func TestMeasuredRouterRespectsTierFloorOverCost(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, _, pool := seedBasicFixture(now)
	pool.Models = []string{"codex-low", "codex-mid"}
	pool.ModelCapabilities = []domain.ModelCapability{
		{Name: "codex-low", Tier: domain.TierLow, Cost: costPtr(1)},
		{Name: "codex-mid", Tier: domain.TierMid, Cost: costPtr(2)},
	}
	tx.pools[pool.ID] = pool

	res, err := enqueueRouted(t, NewWithGenome(&seqIDs{}, tierPreferScorer{}), tx, EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Now: now,
	})
	if err != nil || !res.Queued || res.Run == nil {
		t.Fatalf("enqueue: %+v, %v", res, err)
	}
	if got := modelName(res.Run.Model); got != "codex-mid" {
		t.Fatalf("model = %s, want codex-mid (measured score over a below-floor cost)", got)
	}
}

func TestCostOrder(t *testing.T) {
	arm := func(id domain.ID, tier domain.ModelTier, cost *float64, mutate ...func(*armCandidate)) armCandidate {
		c := armCandidate{node: domain.Node{ID: "node-1"}, pool: domain.PoolSnapshot{ID: id}, model: new(string(id)), tier: tier, cost: cost}
		for _, m := range mutate {
			m(&c)
		}
		return c
	}
	for _, tc := range []struct {
		name string
		want domain.ID
		arms []armCandidate
	}{
		{"cheapest above the floor", "b", []armCandidate{arm("a", domain.TierMid, costPtr(0.5)), arm("b", domain.TierHigh, costPtr(0.1))}},
		{"equal cost takes the stronger", "b", []armCandidate{arm("a", domain.TierMid, costPtr(0.2)), arm("b", domain.TierHigh, costPtr(0.2))}},
		{"nearest tier when one has no cost", "a", []armCandidate{arm("a", domain.TierMid, nil), arm("b", domain.TierHigh, costPtr(0.1))}},
		{"cheaper pool of one tier", "b", []armCandidate{arm("a", domain.TierMid, costPtr(2)), arm("b", domain.TierMid, costPtr(1))}},
		{"pool ID when one of a tier has no cost", "a", []armCandidate{arm("a", domain.TierMid, costPtr(2)), arm("b", domain.TierMid, nil)}},
		{"missing cost of a weaker band does not count", "b", []armCandidate{
			arm("a", domain.TierHigh, costPtr(2), func(c *armCandidate) { c.band = 2 }),
			arm("b", domain.TierHigh, costPtr(1), func(c *armCandidate) { c.band = 2 }),
			arm("c", domain.TierMid, nil, func(c *armCandidate) { c.band = 1 }),
		}},
		{"failed pool comes after a dearer one", "a", []armCandidate{
			arm("a", domain.TierMid, costPtr(2), func(c *armCandidate) { c.failed = 1 }),
			arm("b", domain.TierMid, costPtr(1), func(c *armCandidate) { c.failed = 2 }),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rankArms(tc.arms, true)[0].pool.ID; got != tc.want {
				t.Fatalf("first arm = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestUndeclaredModelIsMid(t *testing.T) {
	for _, name := range []string{"alice-mini", "bob-opus", "alice"} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
			tx, d, _, pool := seedBasicFixture(now)
			pool.Models, pool.ModelCapabilities = []string{name}, nil
			tx.pools[pool.ID] = pool
			s := New(&seqIDs{})
			res, err := enqueueRouted(t, s, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
			if err != nil || !res.Queued || modelName(res.Run.Model) != name ||
				res.Run.ModelTier == nil || *res.Run.ModelTier != string(domain.TierMid) {
				t.Fatalf("mid run = %+v, %v", res, err)
			}
			d.MinModelTier = tierPtr(domain.TierHigh)
			tx.dossiers[d.ID] = d
			if got := WorkerEligibility(d, []domain.Node{tx.nodes[pool.NodeID]}, []domain.PoolSnapshot{pool}, BudgetFacts{}, now); got != RejectModelTier {
				t.Errorf("high-floor eligibility rejection = %q, want %q", got, RejectModelTier)
			}
		})
	}
}

func TestRunRecordsPickedEffortTier(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)
	pool.Models = []string{"alice"}
	pool.ModelCapabilities = []domain.ModelCapability{{Name: "alice", Tier: domain.TierHigh, Efforts: []domain.EffortProfile{
		{Name: "medium", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh},
	}}}
	tx.pools[pool.ID] = pool
	s := New(&seqIDs{})
	res, err := enqueueRouted(t, s, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
	if err != nil || !res.Queued {
		t.Fatalf("enqueue = %+v, %v", res, err)
	}
	lease, err := s.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Now: now})
	if err != nil || !lease.Leased {
		t.Fatalf("pull = %+v, %v", lease, err)
	}
	for _, run := range []*domain.Run{res.Run, lease.Run} {
		if run.Effort != "medium" || run.ModelTier == nil || *run.ModelTier != string(domain.TierMid) {
			t.Errorf("run = %+v, want medium at mid tier", run)
		}
	}
}

func TestRequiredRuntimeRestrictsWorkers(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	setup := func(caps []string, nodeCaps []string, bobUnits int) (*fakeTx, domain.Dossier) {
		tx, d, node, alicePool := seedBasicFixture(now)
		node.Runtimes = []string{"alice-rt", "bob-rt"}
		node.Capabilities = nodeCaps
		tx.nodes[node.ID] = node

		alicePool.ID = "pool-alice"
		alicePool.Runtime = "alice-rt"
		alicePool.Models = []string{"alice-mid"}
		alicePool.ModelCapabilities = []domain.ModelCapability{
			{Name: "alice-mid", Tier: domain.TierMid, Cost: costPtr(0.1)},
		}
		alicePool.RemainingUnits = intReading(5)

		bobPool := alicePool
		bobPool.ID = "pool-bob"
		bobPool.Runtime = "bob-rt"
		bobPool.Models = []string{"bob-mid"}
		bobPool.ModelCapabilities = []domain.ModelCapability{
			{Name: "bob-mid", Tier: domain.TierMid, Cost: costPtr(0.5)},
		}
		bobPool.RemainingUnits = intReading(bobUnits)

		tx.pools = map[domain.ID]domain.PoolSnapshot{
			alicePool.ID: alicePool,
			bobPool.ID:   bobPool,
		}
		d.RequiredCapabilities = caps
		tx.dossiers[d.ID] = d
		return tx, d
	}

	t.Run("named runtime chosen over cheaper", func(t *testing.T) {
		tx, d := setup([]string{"bob-rt"}, []string{"gpu"}, 5)
		res, err := enqueueRouted(t, New(&seqIDs{}), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil || !res.Queued || res.Run == nil {
			t.Fatalf("worker enqueue = %+v, err = %v", res, err)
		}
		if res.Run.Runtime != "bob-rt" || res.Run.PoolID != "pool-bob" {
			t.Fatalf("worker run = %s/%s, want bob-rt/pool-bob", res.Run.Runtime, res.Run.PoolID)
		}
	})

	t.Run("waits on quota without moving to other runtime", func(t *testing.T) {
		tx, d := setup([]string{"bob-rt"}, []string{"gpu"}, 0)
		res, err := enqueueRouted(t, New(&seqIDs{}), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("worker enqueue error = %v", err)
		}
		if res.Queued {
			t.Fatalf("worker unexpectedly moved to %s/%s", res.Run.Runtime, res.Run.PoolID)
		}
		if res.WaitReason != domain.WaitQuota || res.Cause != "waiting for quota of pool-bob (bob-rt)" {
			t.Fatalf("wait = %s, cause = %s, want quota/%s", res.WaitReason, res.Cause, RejectQuota)
		}
	})

	t.Run("reviewer may use other runtime", func(t *testing.T) {
		tx, d := setup([]string{"bob-rt"}, []string{"gpu"}, 0)
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("delivery-1"), IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.dossiers[d.ID] = d
		res, err := enqueueRouted(t, New(&seqIDs{}), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunReviewer, Now: now,
		})
		if err != nil || !res.Queued || res.Run == nil {
			t.Fatalf("reviewer enqueue = %+v, err = %v", res, err)
		}
		if res.Run.Runtime != "alice-rt" || res.Run.PoolID != "pool-alice" {
			t.Fatalf("reviewer run = %s/%s, want alice-rt/pool-alice", res.Run.Runtime, res.Run.PoolID)
		}
	})

	t.Run("node capability still enforced for worker and reviewer", func(t *testing.T) {
		tx, d := setup([]string{"bob-rt", "gpu"}, []string{"gpu"}, 5)
		res, err := enqueueRouted(t, New(&seqIDs{}), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil || !res.Queued || res.Run.Runtime != "bob-rt" {
			t.Fatalf("worker with gpu = %+v, err = %v", res, err)
		}

		txMissing, dMissing := setup([]string{"bob-rt", "gpu"}, nil, 5)
		workerRes, err := enqueueRouted(t, New(&seqIDs{}), txMissing, EnqueueRequest{
			DossierID: dMissing.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil || workerRes.Queued || workerRes.Cause != string(RejectCapabilities) || workerRes.WaitReason != domain.WaitNode {
			t.Fatalf("worker missing gpu = %+v, err = %v", workerRes, err)
		}

		dMissing.State = domain.DossierDelivered
		dMissing.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("delivery-1"), IntentRev: dMissing.Intent.Rev, DeliveredAt: now}
		txMissing.dossiers[dMissing.ID] = dMissing
		revRes, err := enqueueRouted(t, New(&seqIDs{}), txMissing, EnqueueRequest{
			DossierID: dMissing.ID, Role: domain.RunReviewer, Now: now,
		})
		if err != nil || revRes.Queued || revRes.Cause != string(RejectCapabilities) || revRes.WaitReason != domain.WaitNode {
			t.Fatalf("reviewer missing gpu = %+v, err = %v", revRes, err)
		}
	})

	t.Run("node capability matching runtime does not admit other runtime", func(t *testing.T) {
		tx, d := setup([]string{"bob-rt"}, []string{"gpu", "bob-rt"}, 0)
		res, err := enqueueRouted(t, New(&seqIDs{}), tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Now: now,
		})
		if err != nil {
			t.Fatalf("worker enqueue error = %v", err)
		}
		if res.Queued {
			t.Fatalf("worker unexpectedly moved to %s/%s", res.Run.Runtime, res.Run.PoolID)
		}
		if res.WaitReason != domain.WaitQuota || res.Cause != "waiting for quota of pool-bob (bob-rt)" {
			t.Fatalf("wait = %s, cause = %s, want quota/%s", res.WaitReason, res.Cause, RejectQuota)
		}
	})

	t.Run("reviewer leases on alice-rt when remote node declares bob-rt without pool", func(t *testing.T) {
		tx, d, aliceNode, alicePool := seedBasicFixture(now)
		aliceNode.Runtimes = []string{"alice-rt"}
		aliceNode.Capabilities = []string{"gpu"}
		tx.nodes[aliceNode.ID] = aliceNode

		bobNode := aliceNode
		bobNode.ID = "node-bob"
		bobNode.Runtimes = []string{"bob-rt"}
		bobNode.Capabilities = nil
		tx.nodes[bobNode.ID] = bobNode

		alicePool.ID = "pool-alice"
		alicePool.NodeID = aliceNode.ID
		alicePool.Runtime = "alice-rt"
		alicePool.Models = []string{"alice-mid"}
		alicePool.ModelCapabilities = []domain.ModelCapability{
			{Name: "alice-mid", Tier: domain.TierMid, Cost: costPtr(0.1)},
		}
		alicePool.RemainingUnits = intReading(5)
		tx.pools = map[domain.ID]domain.PoolSnapshot{alicePool.ID: alicePool}

		delivery := hashHex("delivery-1")
		d.RequiredCapabilities = []string{"bob-rt"}
		d.State = domain.DossierDelivered
		d.Intent.Acceptance = nil
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivery, IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.dossiers[d.ID] = d
		tx.artifacts[delivery] = domain.Artifact{SHA256: delivery, Type: domain.ArtifactCommit}
		tx.repos["repo-1"] = domain.Repository{ID: "repo-1"}

		sched := New(&seqIDs{})
		enq, err := enqueueRouted(t, sched, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunReviewer, Now: now,
		})
		if err != nil || !enq.Queued || enq.Run == nil {
			t.Fatalf("reviewer enqueue = %+v, err = %v", enq, err)
		}
		if enq.Run.Runtime != "alice-rt" || enq.Run.PoolID != "pool-alice" {
			t.Fatalf("reviewer queued = %s/%s, want alice-rt/pool-alice", enq.Run.Runtime, enq.Run.PoolID)
		}

		pull, err := sched.Pull(t.Context(), tx, PullRequest{
			NodeID: aliceNode.ID, Now: now,
		})
		if err != nil || !pull.Leased || pull.Run == nil {
			t.Fatalf("reviewer pull = %+v, err = %v", pull, err)
		}
		if pull.Run.Runtime != "alice-rt" || pull.Run.PoolID != "pool-alice" {
			t.Fatalf("reviewer leased = %s/%s, want alice-rt/pool-alice", pull.Run.Runtime, pull.Run.PoolID)
		}
	})
}

func TestWindowsCapabilityRoutesOnlyWorkVerifyAndMerge(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	_, d, linux, linuxPool := seedBasicFixture(now)
	linux.Capabilities = []string{"git", "gpu"}
	windows, windowsPool := linux, linuxPool
	windows.ID, windows.Capabilities = "node-win", []string{"git", "windows"}
	windowsPool.ID, windowsPool.NodeID = "pool-win", windows.ID
	nodes, pools := []domain.Node{linux, windows}, []domain.PoolSnapshot{linuxPool, windowsPool}
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunVerifier, domain.RunMerge, domain.RunReviewer, domain.RunAuditor} {
		t.Run(string(role), func(t *testing.T) {
			for _, tc := range []struct {
				caps       []string
				work, read []domain.ID
			}{
				{nil, []domain.ID{linux.ID}, []domain.ID{linux.ID, windows.ID}},
				{[]string{"git", "windows"}, []domain.ID{windows.ID}, []domain.ID{linux.ID, windows.ID}},
				{[]string{"gpu"}, []domain.ID{linux.ID}, []domain.ID{linux.ID}},
			} {
				d.RequiredCapabilities = tc.caps
				result := filterArms(nodes, pools, &d, role, tierFacts{}, "", nil, now, nil, nil)
				var got []domain.ID
				for _, arm := range result.survivors {
					got = append(got, arm.node.ID)
				}
				want := tc.work
				if role == domain.RunReviewer || role == domain.RunAuditor {
					want = tc.read
				}
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(slices.Compact(got), want) {
					t.Errorf("capabilities %v allow %v, want %v", tc.caps, got, want)
				}
				for _, node := range nodes {
					run := domain.Run{Role: role, NodeID: node.ID, LeaseEpoch: 1}
					if !slices.Contains(tc.caps, "gpu") && RunForbidden(d, run, nodes, pools) == slices.Contains(want, node.ID) {
						t.Errorf("capabilities %v disagree on whether a lease on %s is allowed", tc.caps, node.ID)
					}
				}
			}
		})
	}
}

func TestRoutingBlocksIgnoreTemporaryAvailability(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)
	node.LostAt = &now
	pool.Circuit = domain.CircuitOpen
	pool.RemainingUnits = domain.Measured(0, now)
	pool.Unavailable = domain.PoolUnavailableAwaitingProbe
	nodes, pools := []domain.Node{node}, []domain.PoolSnapshot{pool}
	blocks, err := RoutingBlocks(t.Context(), tx, d, nodes, pools, now)
	if err != nil || len(blocks) != 0 {
		t.Fatalf("offline and out of quota still counts as possible, got %v, %v", blocks, err)
	}

	d.RequiredCapabilities = []string{"not:codex", "not:claude", "gpu"}
	blocks, err = RoutingBlocks(t.Context(), tx, d, nodes, pools, now)
	if err != nil {
		t.Fatal(err)
	}
	if why := blocks[domain.RunVerifier]; !strings.Contains(why, "candidate to check because routing rules gpu exclude node-1") ||
		strings.Contains(why, "not:") || !strings.Contains(why, "--capability none") {
		t.Fatalf("check block = %q", why)
	}
}
