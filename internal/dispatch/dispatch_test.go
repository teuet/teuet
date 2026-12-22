package dispatch

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestHardFilterOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		mutate     func(tx *fakeTx, d *domain.Dossier, n *domain.Node, p *domain.PoolSnapshot)
		wantQueued bool
		wantWait   domain.WaitingOn
		wantCause  string
	}{
		{
			name:       "all filters pass",
			mutate:     func(*fakeTx, *domain.Dossier, *domain.Node, *domain.PoolSnapshot) {},
			wantQueued: true,
			wantWait:   domain.WaitNone,
		},
		{
			name: "filter 1 data policy fails before filter 4 quota",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.AllowedRepos = []domain.ID{"other-repo"}
				p.Circuit = domain.CircuitOpen // would fail filter 4, must stop at filter 1
			},
			wantQueued: false,
			wantWait:   domain.WaitNode,
			wantCause:  "filter_data_policy",
		},
		{
			name: "filter 1 empty allowed repos fails closed",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.AllowedRepos = nil
			},
			wantQueued: false,
			wantWait:   domain.WaitNode,
			wantCause:  "filter_data_policy",
		},
		{
			name: "filter 2 node own_only rejects other owner even if listed in accept_from",
			mutate: func(_ *fakeTx, d *domain.Dossier, n *domain.Node, p *domain.PoolSnapshot) {
				d.Owner = "bob"
				n.AcceptFrom = []domain.ID{"alice", "bob"}
				n.QuotaSharing = domain.QuotaOwnOnly
				p.Circuit = domain.CircuitOpen // must fail at filter 2 before filter 4
			},
			wantQueued: false,
			wantWait:   domain.WaitNode,
			wantCause:  "filter_node_declaration",
		},
		{
			name: "filter 2 team_pool allows accepted teammate",
			mutate: func(_ *fakeTx, d *domain.Dossier, n *domain.Node, _ *domain.PoolSnapshot) {
				d.Owner = "bob"
				n.AcceptFrom = []domain.ID{"team"}
				n.QuotaSharing = domain.QuotaTeamPool
			},
			wantQueued: true,
			wantWait:   domain.WaitNone,
		},
		{
			name: "filter 2 runtime not declared on node",
			mutate: func(_ *fakeTx, _ *domain.Dossier, n *domain.Node, _ *domain.PoolSnapshot) {
				n.Runtimes = []string{"claude"}
			},
			wantQueued: false,
			wantWait:   domain.WaitNode,
			wantCause:  "filter_node_declaration",
		},
		{
			name: "filter 2 repo not declared on node",
			mutate: func(_ *fakeTx, _ *domain.Dossier, n *domain.Node, _ *domain.PoolSnapshot) {
				n.Repos = []domain.ID{"other-repo"}
			},
			wantQueued: false,
			wantWait:   domain.WaitNode,
			wantCause:  "filter_node_declaration",
		},
		{
			name: "filter 3 missing required capability fails before filter 4 quota",
			mutate: func(_ *fakeTx, d *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				d.RequiredCapabilities = []string{"gpu"}
				p.Circuit = domain.CircuitOpen // must fail at filter 3 before filter 4
			},
			wantQueued: false,
			wantWait:   domain.WaitNode,
			wantCause:  "filter_required_capabilities",
		},
		{
			name: "filter 4 open circuit before retry_at waits on quota",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.Circuit = domain.CircuitOpen
				retry := now.Add(5 * time.Minute)
				p.RetryAt = &retry
			},
			wantQueued: false,
			wantWait:   domain.WaitQuota,
			wantCause:  "filter_quota_circuit",
		},
		{
			name: "filter 4 open circuit after retry_at passes",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.Circuit = domain.CircuitOpen
				retry := now.Add(-time.Second)
				p.RetryAt = &retry
			},
			wantQueued: true,
			wantWait:   domain.WaitNone,
		},
		{
			name: "filter 4 zero remaining units waits on quota",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.RemainingUnits = intReading(0)
			},
			wantQueued: false,
			wantWait:   domain.WaitQuota,
			wantCause:  "filter_quota_circuit",
		},
		{
			name: "filter 4 unavailable remaining units does not block (K7)",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.RemainingUnits = unavailIntReading("provider_does_not_report")
			},
			wantQueued: true,
			wantWait:   domain.WaitNone,
		},
		{
			name: "filter 4 failed probe without retry_at blocks",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.ProbeOK = boolPtr(false)
			},
			wantQueued: false,
			wantWait:   domain.WaitQuota,
			wantCause:  "filter_quota_circuit",
		},
		{
			name: "filter 5 holds a dossier whose token cap is spent",
			mutate: func(_ *fakeTx, d *domain.Dossier, _ *domain.Node, _ *domain.PoolSnapshot) {
				d.Budget.TokensCap = new(int64(0))
			},
			wantQueued: false,
			wantWait:   domain.WaitBudget,
			wantCause:  "dossier token cap reached",
		},
		{
			name: "filter 5 model tier rejects pool without a model at the requested tier",
			mutate: func(_ *fakeTx, _ *domain.Dossier, _ *domain.Node, p *domain.PoolSnapshot) {
				p.Models, p.ModelCapabilities = p.Models[:1], p.ModelCapabilities[:1]
			},
			wantQueued: false,
			wantWait:   domain.WaitBudget,
			wantCause:  "filter_budget_tier",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, n, p := seedBasicFixture(now)
			tc.mutate(tx, &d, &n, &p)
			tx.dossiers[d.ID] = d
			tx.nodes[n.ID] = n
			tx.pools[p.ID] = p

			s := New(&seqIDs{prefix: "t"})
			res, err := s.Enqueue(ctx, tx, EnqueueRequest{
				DossierID: d.ID,
				Role:      domain.RunWorker,
				Pools:     []domain.PoolSnapshot{p},
				Now:       now,
			})
			if err != nil {
				t.Fatalf("Enqueue error: %v", err)
			}
			if res.Queued != tc.wantQueued {
				t.Fatalf("Queued = %v, want %v (wait=%s cause=%q)", res.Queued, tc.wantQueued, res.WaitReason, res.Cause)
			}
			if res.WaitReason != tc.wantWait {
				t.Fatalf("WaitReason = %q, want %q", res.WaitReason, tc.wantWait)
			}
			if tc.wantCause != "" && res.Cause != tc.wantCause {
				t.Fatalf("Cause = %q, want %q", res.Cause, tc.wantCause)
			}
		})
	}
}

func TestStaticRoutingAndCapabilityEscalation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	capFC := domain.FailureCapability
	envFC := domain.FailureEnvironment

	tests := []struct {
		name          string
		attempts      []domain.Attempt
		minTier       *domain.ModelTier
		policyPackVer string
		role          domain.RunRole
		models        []string
		caps          []domain.ModelCapability
		state         domain.DossierState
		wantTier      string
		wantModel     string
		wantPolicyVer string
		wantNilModel  bool
	}{
		{
			name:          "default mid tier on phase1-static",
			policyPackVer: PolicyPackVer,
			role:          domain.RunWorker,
			state:         domain.DossierOpen,
			wantTier:      string(domain.TierMid),
			wantModel:     "codex-mid",
			wantPolicyVer: PolicyPackVer,
		},
		{
			name: "model name tokens leave tier at mid",
			role: domain.RunWorker, state: domain.DossierOpen,
			models:   []string{"base-high.mid", "  base:SONNET/pro  "},
			wantTier: string(domain.TierMid), wantModel: "base-high.mid", wantPolicyVer: PolicyPackVer,
		},
		{
			name: "closest higher tier wins without an exact match",
			role: domain.RunWorker, state: domain.DossierOpen,
			caps:     []domain.ModelCapability{{Name: "base-strong", Tier: domain.TierStrong}, {Name: "base-high", Tier: domain.TierHigh}},
			wantTier: string(domain.TierHigh), wantModel: "base-high", wantPolicyVer: PolicyPackVer,
		},
		{
			name: "generic pool uses its first nonblank model",
			role: domain.RunWorker, state: domain.DossierOpen,
			models:   []string{" ", "first", "second"},
			wantTier: string(domain.TierMid), wantModel: "first", wantPolicyVer: PolicyPackVer,
		},
		{
			name:          "existing phase0 dossier preserves phase0-v1",
			policyPackVer: "phase0-v1",
			role:          domain.RunWorker,
			state:         domain.DossierOpen,
			wantTier:      string(domain.TierMid),
			wantModel:     "codex-mid",
			wantPolicyVer: "phase0-v1",
		},
		{
			name: "one capability attempt escalates mid to high",
			attempts: []domain.Attempt{
				{AttemptNo: 1, IntentRev: 1, FailureClass: &capFC, CountsAgainstBudget: true},
			},
			policyPackVer: PolicyPackVer,
			role:          domain.RunWorker,
			state:         domain.DossierRunning,
			wantTier:      string(domain.TierHigh),
			wantModel:     "codex-high",
			wantPolicyVer: PolicyPackVer,
		},
		{
			name:          "legacy revision-zero capability attempt escalates",
			attempts:      []domain.Attempt{{AttemptNo: 1, FailureClass: &capFC, CountsAgainstBudget: true}},
			role:          domain.RunWorker,
			state:         domain.DossierRunning,
			wantTier:      string(domain.TierHigh),
			wantModel:     "codex-high",
			wantPolicyVer: PolicyPackVer,
		},
		{
			name:          "capability escalation respects a strong floor and ceiling",
			attempts:      []domain.Attempt{{AttemptNo: 1, IntentRev: 1, FailureClass: &capFC, CountsAgainstBudget: true}},
			minTier:       tierPtr(domain.TierStrong),
			role:          domain.RunWorker,
			state:         domain.DossierRunning,
			wantTier:      string(domain.TierStrong),
			wantModel:     "codex-strong",
			wantPolicyVer: PolicyPackVer,
		},
		{
			name: "two capability attempts escalate to strong",
			attempts: []domain.Attempt{
				{AttemptNo: 1, IntentRev: 1, FailureClass: &capFC, CountsAgainstBudget: true},
				{AttemptNo: 2, IntentRev: 1, FailureClass: &capFC, CountsAgainstBudget: true},
			},
			policyPackVer: PolicyPackVer,
			role:          domain.RunWorker,
			state:         domain.DossierRunning,
			wantTier:      string(domain.TierStrong),
			wantModel:     "codex-strong",
			wantPolicyVer: PolicyPackVer,
		},
		{
			name: "environment attempt does not escalate tier",
			attempts: []domain.Attempt{
				{AttemptNo: 1, IntentRev: 1, FailureClass: &envFC, CountsAgainstBudget: false},
			},
			policyPackVer: PolicyPackVer,
			role:          domain.RunWorker,
			state:         domain.DossierRunning,
			wantTier:      string(domain.TierMid),
			wantModel:     "codex-mid",
			wantPolicyVer: PolicyPackVer,
		},
		{
			name:          "min_model_tier high raises starting tier",
			minTier:       tierPtr(domain.TierHigh),
			policyPackVer: PolicyPackVer,
			role:          domain.RunWorker,
			state:         domain.DossierOpen,
			wantTier:      string(domain.TierHigh),
			wantModel:     "codex-high",
			wantPolicyVer: PolicyPackVer,
		},
		{
			name:          "deterministic verifier has nil model and zero reserved cost",
			policyPackVer: PolicyPackVer,
			role:          domain.RunVerifier,
			state:         domain.DossierDelivered,
			wantPolicyVer: PolicyPackVer,
			wantNilModel:  true,
		},
		{
			name:          "deterministic merge has nil model and zero reserved cost",
			policyPackVer: PolicyPackVer,
			role:          domain.RunMerge,
			state:         domain.DossierDelivered,
			wantPolicyVer: PolicyPackVer,
			wantNilModel:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, _, p := seedBasicFixture(now)
			d.Attempts = tc.attempts
			d.MinModelTier = tc.minTier
			d.PolicyPackVer = tc.policyPackVer
			d.State = tc.state
			if tc.role == domain.RunMerge {
				d.Weight = domain.WeightLight
				d.Delivery = &domain.Delivery{IntentRev: d.Intent.Rev, ArtifactSHA256: hashHex("delivery")}
			}
			tx.dossiers[d.ID] = d
			if tc.models != nil || tc.caps != nil {
				p.Models, p.ModelCapabilities = tc.models, tc.caps
			}

			s := New(&seqIDs{prefix: "r"})
			res, err := s.Enqueue(ctx, tx, EnqueueRequest{
				DossierID: d.ID,
				Role:      tc.role,
				Pools:     []domain.PoolSnapshot{p},
				Now:       now,
			})
			if err != nil {
				t.Fatalf("Enqueue error: %v", err)
			}
			if !res.Queued || res.Run == nil {
				t.Fatalf("expected queued run, got wait=%s cause=%q", res.WaitReason, res.Cause)
			}
			if res.Run.RouterStateVer != RouterStateVer {
				t.Fatalf("RouterStateVer = %q, want %q", res.Run.RouterStateVer, RouterStateVer)
			}
			if res.Run.PolicyPackVer != tc.wantPolicyVer {
				t.Fatalf("PolicyPackVer = %q, want %q", res.Run.PolicyPackVer, tc.wantPolicyVer)
			}
			if res.Run.LeaseEpoch != 0 || res.Run.NodeID != "" {
				t.Fatalf("queued run must be unleased: epoch=%d node=%q", res.Run.LeaseEpoch, res.Run.NodeID)
			}
			if tc.wantNilModel {
				if res.Run.Model != nil || res.Run.ModelTier != nil || res.Run.ReservedCost != 0 {
					t.Fatalf("deterministic role should have nil model/tier and 0 reserved cost: model=%v tier=%v cost=%v",
						res.Run.Model, res.Run.ModelTier, res.Run.ReservedCost)
				}
				return
			}
			if res.Run.ModelTier == nil || *res.Run.ModelTier != tc.wantTier {
				t.Fatalf("ModelTier = %v, want %q", res.Run.ModelTier, tc.wantTier)
			}
			if res.Run.Model == nil || *res.Run.Model != tc.wantModel {
				t.Fatalf("Model = %v, want %q", res.Run.Model, tc.wantModel)
			}
		})
	}
}

func TestDispatchOrderByObjectivePriorityThenDossierID(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, baseDossier, node, pool := seedBasicFixture(now)
	human := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}

	// Objective 2 has higher priority (rank 1) than Objective 1 (rank 2).
	tx.objectives["obj-1"] = domain.Objective{ID: "obj-1", Title: "Lower", Priority: 2, CreatedBy: human, CreatedAt: now}
	tx.objectives["obj-2"] = domain.Objective{ID: "obj-2", Title: "Higher", Priority: 1, CreatedBy: human, CreatedAt: now}
	tx.krs["kr-2"] = domain.KeyResult{ID: "kr-2", ObjectiveID: "obj-2", Title: "Top KR", CreatedBy: human, CreatedAt: now}

	dA := baseDossier
	dA.ID = "dos-a"
	dA.KRID = "kr-1"
	dA.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a"}}}

	dC := baseDossier
	dC.ID = "dos-c"
	dC.KRID = "kr-2"
	dC.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/c"}}}

	dB := baseDossier
	dB.ID = "dos-b"
	dB.KRID = "kr-2"
	dB.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/b"}}}

	delete(tx.dossiers, "dos-1")
	tx.dossiers[dA.ID] = dA
	tx.dossiers[dC.ID] = dC
	tx.dossiers[dB.ID] = dB

	s := New(&seqIDs{prefix: "ord"})
	for _, id := range []domain.ID{"dos-a", "dos-c", "dos-b"} {
		res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: id, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res.Queued {
			t.Fatalf("Enqueue(%s) failed: err=%v res=%+v", id, err, res)
		}
	}

	wantOrder := []domain.ID{"dos-b", "dos-c", "dos-a"}
	for i, wantDossier := range wantOrder {
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil {
			t.Fatalf("Pull #%d error: %v", i, err)
		}
		if !pull.Leased || pull.Run == nil || pull.Run.DossierID == nil {
			t.Fatalf("Pull #%d did not lease", i)
		}
		if *pull.Run.DossierID != wantDossier {
			t.Fatalf("Pull #%d got dossier %s, want %s", i, *pull.Run.DossierID, wantDossier)
		}
	}
}

// Path claims only ever order merge runs (SPEC §4.9): this exercises the overlap rules (identical
// paths, parent/child, sibling prefixes that must not false-overlap, whole-repo and glob hints)
// against a queued merge run, which is still skipped while another run holds an overlapping active
// claim. See TestPullLeasesWorkerWhoseHintOverlapsActiveWorkerClaim and
// TestMergeStillWaitsOnOverlappingActiveMerge in path_claim_scope_test.go for the worker/merge
// split this guards.
func TestPathOverlapRulesBlockMergeRuns(t *testing.T) {
	overlapCases := []struct {
		name string
		a, b []string
		want bool
	}{
		{"identical file", []string{"internal/dispatch/a.go"}, []string{"internal/dispatch/a.go"}, true},
		{"disjoint files", []string{"internal/dispatch/a.go"}, []string{"internal/dispatch/b.go"}, false},
		{"parent dir and child file", []string{"internal/dispatch/"}, []string{"internal/dispatch/a.go"}, true},
		{"sibling prefix must not false-overlap", []string{"internal/dis"}, []string{"internal/dispatch/a.go"}, false},
		{"empty hint claims whole repo (left)", nil, []string{"internal/dispatch/a.go"}, true},
		{"both empty hints overlap", []string{}, []string{}, true},
		{"dot hint claims whole repo", []string{"."}, []string{"a/b.go"}, true},
		{"glob matches file", []string{"internal/dispatch/*.go"}, []string{"internal/dispatch/cost.go"}, true},
		{"glob disjoint dir", []string{"internal/broker/*.go"}, []string{"internal/dispatch/cost.go"}, false},
	}
	for _, tc := range overlapCases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			tx, d, node, pool, _ := queueDeliveredRun(t, now, domain.RunMerge)
			d.RepoTargets[0].PathsHint = tc.a
			tx.dossiers[d.ID] = d
			// Only another ACTIVE MERGE run's claim can block a queued merge (SPEC §4.9).
			tx.runs["other-run"] = domain.Run{
				ID: "other-run", DossierID: new(domain.ID("other")), Role: domain.RunMerge,
				IntentRev: 0, StartedAt: now.Add(-time.Minute),
			}
			tx.claims["held"] = domain.PathClaim{
				ID: "held", RepoID: "repo-1", DossierID: "other", RunID: "other-run",
				Paths: tc.b, ClaimedAt: now,
			}
			s := New(&seqIDs{prefix: "overlap"})
			lease, err := s.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil || lease.Leased == tc.want {
				t.Fatalf("Pull = %+v, %v, want leased = %v", lease, err, !tc.want)
			}
		})
	}
}

func TestPullLeaseBriefAndCapacityPacedFailover(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, d1, node, poolA := seedBasicFixture(now)
	fc := domain.FailureWrongApproach
	d1.Approach = "use deterministic slice sorting"
	d1.Attempts = []domain.Attempt{
		{
			AttemptNo:         1,
			IntentRev:         1,
			FailureClass:      &fc,
			Verification:      domain.Verification{Result: domain.VerificationFail},
			LearnedHypothesis: "prior attempt iterated a Go map directly",
		},
	}
	d2 := d1
	d2.ID = "dos-2"
	d2.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/broker"}}}
	d3 := d2
	d3.ID = "dos-3"
	d3.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/store"}}}
	tx.dossiers[d1.ID] = d1
	tx.dossiers[d2.ID] = d2
	tx.dossiers[d3.ID] = d3
	s := New(&seqIDs{prefix: "fo"})
	queued := make(map[domain.ID]domain.ID)
	for _, id := range []domain.ID{d1.ID, d2.ID, d3.ID} {
		res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: id, Role: domain.RunWorker, Now: now})
		if err != nil || !res.Queued || res.Run.PoolID != poolA.ID {
			t.Fatalf("Enqueue(%s) on pool A: %+v, %v", id, res, err)
		}
		queued[id] = res.Run.ID
	}

	poolB := domain.PoolSnapshot{
		ID:             "pool-b",
		NodeID:         node.ID,
		Runtime:        "claude",
		Models:         []string{"claude-sonnet"},
		AllowedRepos:   []domain.ID{"repo-1"},
		Circuit:        domain.CircuitClosed,
		RemainingUnits: intReading(1), // only 1 remaining unit on fallback pool B!
		LastProbeAt:    &now,
		ProbeOK:        boolPtr(true),
		UpdatedAt:      now,
	}
	tx.pools[poolB.ID] = poolB

	// The runs were queued before pool A opened its circuit.
	retryAt := now.Add(5 * time.Minute)
	poolAOpen := poolA
	poolAOpen.Circuit = domain.CircuitOpen
	poolAOpen.RetryAt = &retryAt
	poolAOpen.LastProbeAt = new(now.Add(-5 * time.Minute))
	tx.pools[poolA.ID] = poolAOpen

	poolC := poolB
	poolC.ID = "pool-c"
	poolC.AllowedRepos = []domain.ID{"other-repo"}
	poolC.RemainingUnits = intReading(10)
	pools := []domain.PoolSnapshot{poolAOpen, poolB, poolC}

	// Pull 1 admits 1 run onto pool B and renders deterministic default brief.
	p1, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now})
	if err != nil || !p1.Leased {
		t.Fatalf("Pull 1: err=%v res=%+v", err, p1)
	}
	if p1.Run.ID != queued[d1.ID] || p1.Run.PoolID != poolB.ID {
		t.Fatalf("Pull 1 did not reroute the queued run to pool B: %+v", p1.Run)
	}
	if !slices.ContainsFunc(tx.audit, func(row domain.AuditRow) bool {
		return row.EntityID == p1.Run.ID && row.Kind == domain.EventRunLeased &&
			row.Detail.ReasonCode == string(RejectQuota) && slices.Equal(row.Detail.RelatedIDs, []domain.ID{poolB.ID, poolA.ID})
	}) {
		t.Fatal("missing audit evidence for the quota-driven reroute")
	}
	if p1.Run.LeaseEpoch != 1 {
		t.Fatalf("LeaseEpoch = %d, want 1", p1.Run.LeaseEpoch)
	}
	if p1.Run.LeaseExpiresAt == nil || !p1.Run.LeaseExpiresAt.Equal(now.Add(LeaseTTL)) {
		t.Fatalf("LeaseExpiresAt = %v, want %v", p1.Run.LeaseExpiresAt, now.Add(LeaseTTL))
	}
	wantBrief := `Policy: phase1-v1 | Router: phase1-static | Role: worker
Dossier: dos-1 (intent rev 1, weight standard)
Goal: Implement fast-path scheduler
Approach: use deterministic slice sorting
Repo targets:
- repo-1: internal/dispatch
Acceptance checks:
- [required] chk-1 (probe): go test ./internal/dispatch
Prior attempts (hypotheses, not rules):
- #1 (intent rev 1, class=wrong_approach, verification=fail): prior attempt iterated a Go map directly
Stay lean: read docs/SPEC.md and docs/DESIGN.md by grepping for the sections you need, never load either whole. Run the named tests first with -run, then the full suite once. Pipe long command output through tail.
If you judge that a requirement or design note is needed before coding, write it and attach it as a ` + "`plan`" + ` or ` + "`design`" + ` artifact; otherwise go straight to the work.
Commit your work to the current branch of the given worktree. Verify the commit with git log -1 before finishing.
Finish with a section headed "Approach:" containing four one-sentence lines:
Changed: <user-visible effect>
Decision: <key choice and alternative rejected, if any>
Evidence: <named tests or probes that prove it>
Risk: <remaining risk, or "none">
`
	if !slices.Equal(p1.RepoIDs, []domain.ID{"repo-1"}) {
		t.Fatalf("RepoIDs = %v, want [repo-1]", p1.RepoIDs)
	}
	if p1.Brief != wantBrief {
		t.Fatalf("brief = %q, want %q", p1.Brief, wantBrief)
	}
	reviewerBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d1, domain.Run{Role: domain.RunReviewer}, nil, nil, nil)
	if err != nil || strings.Contains(reviewerBrief, "Commit your work") || strings.Contains(reviewerBrief, "git log -1") {
		t.Fatalf("reviewer brief = %q, err = %v", reviewerBrief, err)
	}

	// Pull 2 leaves 2nd run queued because pool B has 1 remaining unit and 1 in-flight!
	p2, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: now.Add(time.Second)})
	if err != nil || p2.Leased {
		t.Fatalf("Pull 2 should be paced by pool B remaining units=1: err=%v res=%+v", err, p2)
	}

	// Once pool A's retry_at passes, Pull 3 admits the 2nd run onto pool A!
	p3, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: retryAt})
	if err != nil || !p3.Leased {
		t.Fatalf("Pull 3 should admit after pool A retry_at passes: err=%v res=%+v", err, p3)
	}
	if p3.Run.ID != queued[d2.ID] || p3.Run.PoolID != poolA.ID {
		t.Fatalf("Pull 3 did not admit the second run to pool A: %+v", p3.Run)
	}
	p4, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: pools, Now: retryAt})
	if err != nil || p4.Leased {
		t.Fatalf("Pull 4 should wait while both pools are at capacity: %+v, %v", p4, err)
	}
}

func TestWorkerBriefOffersPlanAndDesignArtifacts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const offer = "If you judge that a requirement or design note is needed before coding, write it and attach it as a `plan` or `design` artifact; otherwise go straight to the work."

	tx, d, _, _ := seedBasicFixture(now)
	workerBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &d, domain.Run{Role: domain.RunWorker}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief: %v", err)
	}
	if !strings.Contains(workerBrief, offer) {
		t.Fatalf("worker brief = %q, want it to contain %q", workerBrief, offer)
	}

	reqDossier := d
	reqDossier.TaskType = "requirement"
	reqBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &reqDossier, domain.Run{Role: domain.RunWorker}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief(requirement): %v", err)
	}
	const wantRequirement = "This item's deliverable is a requirement note: write it and attach it as a `plan` artifact, then commit it where the repository keeps such notes."
	if !strings.Contains(reqBrief, wantRequirement) {
		t.Fatalf("requirement worker brief = %q, want it to contain %q", reqBrief, wantRequirement)
	}
	if !strings.Contains(reqBrief, offer) {
		t.Fatalf("requirement worker brief = %q, want it to still contain the offer line", reqBrief)
	}

	designDossier := d
	designDossier.TaskType = "design"
	designBrief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &designDossier, domain.Run{Role: domain.RunWorker}, nil, nil, nil)
	if err != nil {
		t.Fatalf("renderLeaseBrief(design): %v", err)
	}
	const wantDesign = "This item's deliverable is a design note: write it and attach it as a `design` artifact, then commit it where the repository keeps such notes."
	if !strings.Contains(designBrief, wantDesign) {
		t.Fatalf("design worker brief = %q, want it to contain %q", designBrief, wantDesign)
	}
	if !strings.Contains(designBrief, offer) {
		t.Fatalf("design worker brief = %q, want it to still contain the offer line", designBrief)
	}

	for _, role := range []domain.RunRole{domain.RunVerifier, domain.RunReviewer} {
		brief, err := (&scheduler{}).renderLeaseBrief(ctx, tx, &reqDossier, domain.Run{Role: role}, nil, nil, nil)
		if err != nil {
			t.Fatalf("renderLeaseBrief(%s): %v", role, err)
		}
		if strings.Contains(brief, offer) || strings.Contains(brief, wantRequirement) || strings.Contains(brief, wantDesign) {
			t.Fatalf("%s brief = %q, should not mention requirement/design artifacts", role, brief)
		}
	}
}

func TestClassifyKernelFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("merge failures stop even with different diagnostics", func(t *testing.T) {
		tx, d, node, _ := seedBasicFixture(now)
		node.Capabilities = append(node.Capabilities, "git")
		tx.nodes[node.ID] = node
		d.State, d.Weight = domain.DossierDelivered, domain.WeightLight
		d.Delivery = &domain.Delivery{IntentRev: d.Intent.Rev, ArtifactSHA256: hashHex("delivery")}
		tx.dossiers[d.ID] = d
		s := New(&seqIDs{prefix: "merge"})
		failed := domain.RunFailed
		first := domain.Run{ID: "first-merge", DossierID: &d.ID, NodeID: node.ID, Role: domain.RunMerge, IntentRev: d.Intent.Rev, EndedAt: &now, Outcome: &failed}
		tx.runs[first.ID] = first
		tx.audit = append(tx.audit,
			domain.AuditRow{Kind: domain.EventDossierStateChanged, DossierID: &d.ID, Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256}}},
			domain.AuditRow{Kind: domain.EventRunLeased, EntityID: first.ID, DossierID: &d.ID},
		)
		req := KernelFailureRequest{Run: first, Dossier: d, ErrorClass: "environment", Reason: "scratch disk unavailable", Now: now}
		res, err := s.ClassifyKernelFailure(ctx, tx, req)
		if err != nil || res.RequeuedRun == nil {
			t.Fatalf("first merge environment retry = %+v, %v", res, err)
		}
		req.Run = *res.RequeuedRun
		req.Run.NodeID = node.ID
		req.Run.EndedAt, req.Run.Outcome = &now, first.Outcome
		tx.runs[req.Run.ID] = req.Run
		req.Reason = "worktree metadata unavailable"
		req.Dossier.Attempts = append(req.Dossier.Attempts, res.Attempt)
		res, err = s.ClassifyKernelFailure(ctx, tx, req)
		if err != nil || res.RequeuedRun != nil || res.MergeRetryStop != MergeRetryLimit || res.Attempt.CountsAgainstBudget {
			t.Fatalf("repeat merge environment failure = %+v, %v", res, err)
		}
	})

	t.Run("consecutive environment failures trip the circuit breaker", func(t *testing.T) {
		tx, d, node, _ := seedBasicFixture(now)
		envFC := domain.FailureEnvironment
		d.Attempts = []domain.Attempt{{AttemptNo: 1, FailureClass: &envFC}, {AttemptNo: 2, FailureClass: &envFC}}
		tx.dossiers[d.ID] = d
		s := New(&seqIDs{prefix: "envcb"})
		failed := domain.RunFailed
		tokens := int64(500)
		// A session and token usage mean this worker made real progress before the
		// environment broke again: the generic 3-strike breaker, not the more lenient
		// sessionless-failure threshold (TestSessionlessWorkerFailuresBackOffAndPark).
		run := domain.Run{ID: "w3", DossierID: &d.ID, NodeID: node.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev, EndedAt: &now, Outcome: &failed, SessionID: "sess-w3", Tokens: &tokens}
		tx.runs[run.ID] = run
		req := KernelFailureRequest{Run: run, Dossier: d, ErrorClass: "environment", Reason: "presigned CAS PUT request failed", Now: now}
		res, err := s.ClassifyKernelFailure(ctx, tx, req)
		if err != nil {
			t.Fatal(err)
		}
		if res.EnvironmentStop == "" {
			t.Fatalf("3rd consecutive environment failure must trip the circuit breaker, got %+v", res)
		}
		if res.RequeuedRun != nil {
			t.Fatalf("a tripped circuit breaker must not re-enqueue, got %+v", res.RequeuedRun)
		}
	})

	t.Run("environment failures below the threshold do not trip the breaker", func(t *testing.T) {
		tx, d, node, _ := seedBasicFixture(now)
		envFC := domain.FailureEnvironment
		d.Attempts = []domain.Attempt{{AttemptNo: 1, FailureClass: &envFC}}
		tx.dossiers[d.ID] = d
		s := New(&seqIDs{prefix: "envok"})
		failed := domain.RunFailed
		tokens := int64(500)
		run := domain.Run{ID: "w2", DossierID: &d.ID, NodeID: node.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev, EndedAt: &now, Outcome: &failed, SessionID: "sess-w2", Tokens: &tokens}
		tx.runs[run.ID] = run
		req := KernelFailureRequest{Run: run, Dossier: d, ErrorClass: "environment", Reason: "transient", Now: now}
		res, err := s.ClassifyKernelFailure(ctx, tx, req)
		if err != nil {
			t.Fatal(err)
		}
		if res.EnvironmentStop != "" {
			t.Fatalf("2nd consecutive environment failure must not trip the breaker, got %q", res.EnvironmentStop)
		}
	})

	t.Run("environment re-dispatches without opening pool circuit", func(t *testing.T) {
		tx, d, node1, pool1 := seedBasicFixture(now)
		node2 := node1
		node2.ID = "node-2"
		node2.TokenHash = hashHex("node-2-token")
		tx.nodes[node2.ID] = node2
		pool2 := pool1
		pool2.ID = "pool-2"
		pool2.NodeID = node2.ID
		tx.pools[pool2.ID] = pool2

		s := New(&seqIDs{prefix: "ef"})
		pools := []domain.PoolSnapshot{pool1, pool2}
		_, _ = s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Pools: pools, Now: now})
		pull, _ := s.Pull(ctx, tx, PullRequest{NodeID: node1.ID, Pools: pools, Now: now})

		res, err := s.ClassifyKernelFailure(ctx, tx, KernelFailureRequest{
			Run:        *pull.Run,
			Dossier:    d,
			ErrorClass: "environment",
			Reason:     "sandbox disk error",
			Pools:      pools,
			Now:        now.Add(5 * time.Second),
		})
		if err != nil {
			t.Fatalf("ClassifyKernelFailure error: %v", err)
		}
		if res.OpenPoolID != nil {
			t.Fatalf("environment failure must not open pool circuit, got %v", *res.OpenPoolID)
		}
		if res.Attempt.FailureClass == nil || *res.Attempt.FailureClass != domain.FailureEnvironment {
			t.Fatalf("FailureClass = %v, want environment", res.Attempt.FailureClass)
		}
		if res.Attempt.CountsAgainstBudget {
			t.Fatalf("environment failure must not consume rework budget")
		}
		if res.RequeuedRun == nil || res.RequeuedRun.PoolID != pool2.ID {
			t.Fatalf("expected environment re-dispatch to prefer other pool/node %s, got %+v", pool2.ID, res.RequeuedRun)
		}
	})

	// Only a run leased before cost became observe-only can still report cost_cap (SPEC
	// §10.1). It lands on the fixed taxonomy's catch-all (§4.6, §6.10 forbids a ninth
	// class), never opens the pool circuit, and is retried without a run cap.
	t.Run("legacy cost_cap re-dispatches without a cap or opening the pool circuit", func(t *testing.T) {
		tx, d, node1, pool1 := seedBasicFixture(now)
		s := New(&seqIDs{prefix: "cc"})
		pools := []domain.PoolSnapshot{pool1}
		_, _ = s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Pools: pools, Now: now})
		pull, _ := s.Pull(ctx, tx, PullRequest{NodeID: node1.ID, Pools: pools, Now: now})

		res, err := s.ClassifyKernelFailure(ctx, tx, KernelFailureRequest{
			Run:        *pull.Run,
			Dossier:    d,
			ErrorClass: "cost_cap",
			Reason:     "run cost crossed the run cap",
			Pools:      pools,
			Now:        now.Add(5 * time.Second),
		})
		if err != nil {
			t.Fatalf("ClassifyKernelFailure error: %v", err)
		}
		if res.OpenPoolID != nil {
			t.Fatalf("cost_cap failure must not open pool circuit, got %v", *res.OpenPoolID)
		}
		if res.RequeuedRun == nil || res.RequeuedRun.CostCapUSD != nil {
			t.Fatalf("cost_cap replacement = %+v, want one queued without a run cap", res.RequeuedRun)
		}
		if res.Attempt.FailureClass == nil || *res.Attempt.FailureClass != domain.FailureOther {
			t.Fatalf("FailureClass = %v, want other (no ninth class)", res.Attempt.FailureClass)
		}
	})

	t.Run("non-kernel error classes rejected", func(t *testing.T) {
		tx, d, _, _ := seedBasicFixture(now)
		s := New(&seqIDs{prefix: "bad"})
		for _, cls := range []string{"", "failure", "capability", "other"} {
			if _, err := s.ClassifyKernelFailure(ctx, tx, KernelFailureRequest{
				Run:        domain.Run{ID: "run-1", Role: domain.RunWorker},
				Dossier:    d,
				ErrorClass: cls,
				Now:        now,
			}); err == nil {
				t.Fatalf("expected error for non-kernel class %q", cls)
			}
		}
	})

	// A scope rejection used to be labeled auth, mapped to quota, and requeued
	// without a bound. Ninety-six identical receipts must stay one failed attempt.
	t.Run("scope rejection is configuration and does not retry", func(t *testing.T) {
		tx, d, node, _ := seedBasicFixture(now)
		node.Capabilities = append(node.Capabilities, "git")
		tx.nodes[node.ID] = node
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{IntentRev: d.Intent.Rev, ArtifactSHA256: hashHex("delivery")}
		tx.dossiers[d.ID] = d
		s := New(&seqIDs{prefix: "scope"})
		reason := "mint merge credentials: credential scope rejected: repository and action are required"
		req := KernelFailureRequest{
			Run:        domain.Run{ID: "merge-1", DossierID: &d.ID, NodeID: node.ID, PoolID: "pool-a", Role: domain.RunMerge, IntentRev: d.Intent.Rev},
			Dossier:    d,
			ErrorClass: "auth",
			Reason:     reason,
			Now:        now,
		}
		for i := 0; i < 96; i++ {
			res, err := s.ClassifyKernelFailure(ctx, tx, req)
			if err != nil {
				t.Fatalf("attempt %d: %v", i, err)
			}
			if res.RequeuedRun != nil {
				t.Fatalf("attempt %d requeued a merge: %+v", i, res.RequeuedRun)
			}
			if res.OpenPoolID != nil {
				t.Fatalf("attempt %d opened the pool circuit", i)
			}
			if res.Attempt.FailureClass == nil || *res.Attempt.FailureClass != domain.FailureEnvironment {
				t.Fatalf("attempt %d class = %v, want environment", i, res.Attempt.FailureClass)
			}
			if res.Attempt.CountsAgainstBudget {
				t.Fatalf("attempt %d consumed rework budget", i)
			}
			req.Dossier.Attempts = append(req.Dossier.Attempts, res.Attempt)
			req.Run.ID = domain.ID("merge-" + string(rune('a'+i%26)))
		}
	})

	t.Run("every merge failure class stops after one retry", func(t *testing.T) {
		for _, class := range []string{"quota", "auth"} {
			tx, d, node, pool := seedBasicFixture(now)
			node.Capabilities = append(node.Capabilities, "git")
			tx.nodes[node.ID] = node
			// A second pool stays available after the first circuit opens, so a
			// missing retry is the bound and not "nowhere left to run".
			node2 := node
			node2.ID = "node-2"
			node2.TokenHash = hashHex("node-2-" + class)
			tx.nodes[node2.ID] = node2
			pool2 := pool
			pool2.ID = "pool-b"
			pool2.NodeID = node2.ID
			tx.pools[pool2.ID] = pool2
			d.State, d.Weight = domain.DossierDelivered, domain.WeightLight
			d.Delivery = &domain.Delivery{IntentRev: d.Intent.Rev, ArtifactSHA256: hashHex("delivery")}
			tx.dossiers[d.ID] = d
			policy := tx.policies["team"]
			policy.DailyCapUSD = 10000
			tx.policies["team"] = policy
			s := New(&seqIDs{prefix: "bound-" + class})
			req := KernelFailureRequest{
				Run:        domain.Run{ID: "merge-1", DossierID: &d.ID, NodeID: node.ID, PoolID: pool.ID, Role: domain.RunMerge, IntentRev: d.Intent.Rev},
				Dossier:    d,
				ErrorClass: class,
				Reason:     "vendor refused the request",
				Now:        now,
			}
			failed := domain.RunFailed
			req.Run.EndedAt, req.Run.Outcome = &now, &failed
			tx.runs[req.Run.ID] = req.Run
			first, err := s.ClassifyKernelFailure(ctx, tx, req)
			if err != nil || first.RequeuedRun == nil {
				t.Fatalf("%s first merge = %+v, %v", class, first, err)
			}
			if class == "auth" && (first.Attempt.FailureClass == nil || *first.Attempt.FailureClass != domain.FailureQuota) {
				t.Fatalf("auth still maps to quota, got %v", first.Attempt.FailureClass)
			}
			// The first failure opened pool A. Close it again so the second
			// failure still has a pool it could have used.
			pool.Circuit = domain.CircuitClosed
			tx.pools[pool.ID] = pool
			req.Dossier.Attempts = append(req.Dossier.Attempts, first.Attempt)
			req.Run = *first.RequeuedRun
			req.Run.NodeID = node2.ID
			req.Run.EndedAt, req.Run.Outcome = &now, &failed
			tx.runs[req.Run.ID] = req.Run
			second, err := s.ClassifyKernelFailure(ctx, tx, req)
			if err != nil || second.RequeuedRun != nil {
				t.Fatalf("%s second merge = %+v, %v", class, second, err)
			}
		}
	})

}

// H1: deterministic merge/verifier runs legitimately cost $0 and vastly outnumber
// worker/reviewer attempts; counting them would drag the tier median, and with it every
// reservation estimate, toward zero. The median comes only from paid roles (SPEC §10.1).
func TestDeterministicZeroCostRunsNeverPoisonTheTierMedian(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, d, _, pool := seedBasicFixture(now)
	d.ComplexityTier = complexityPtr(domain.ComplexityM)
	tx.dossiers[d.ID] = d
	sample := d
	sample.ID = "dos-hist"
	tx.dossiers[sample.ID] = sample
	for i := range 40 {
		role := domain.RunMerge
		if i%2 == 0 {
			role = domain.RunVerifier
		}
		addMeasuredRun(tx, now, domain.ID("det-"+string(rune('a'+i))), &sample.ID, role, 0.0)
	}
	for i := 1; i <= 10; i++ { // median 5.5
		addMeasuredRun(tx, now, domain.ID("paid-"+string(rune('a'+i))), &sample.ID, domain.RunWorker, float64(i))
	}
	res, err := New(&seqIDs{prefix: "h1"}).Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !res.Queued || res.Run.ReservedCost != 5.5 {
		t.Fatalf("Enqueue = %+v, %v; want a mid-tier reservation of the paid-run median 5.5", res, err)
	}
}

func TestReviewScheduling(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("light dossier schedules no reviewer", func(t *testing.T) {
		tx, d, _, p := seedBasicFixture(now)
		d.Weight = domain.WeightLight
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("commit-1"), IntentRev: 1, DeliveredAt: now}
		tx.dossiers[d.ID] = d

		s := New(&seqIDs{prefix: "rl"})
		res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunReviewer, Pools: []domain.PoolSnapshot{p}, Now: now})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if res.Queued {
			t.Fatalf("light dossier must not schedule reviewer")
		}
	})

	t.Run("standard dossier prefers cross_vendor and enforces max 1 review round", func(t *testing.T) {
		tx, d, node, poolCodex := seedBasicFixture(now)
		poolClaude := domain.PoolSnapshot{
			ID: "pool-claude", NodeID: node.ID, Runtime: "claude",
			Models: []string{"claude-sonnet"}, AllowedRepos: []domain.ID{"repo-1"},
			Circuit: domain.CircuitClosed, RemainingUnits: intReading(10), LastProbeAt: &now, ProbeOK: boolPtr(true), UpdatedAt: now,
		}
		tx.pools[poolClaude.ID] = poolClaude

		// Prior worker ran on codex and succeeded; delivery artifact exists.
		wEnd := now.Add(-time.Minute)
		wOut := domain.RunSucceeded
		tx.runs["worker-1"] = domain.Run{
			ID: "worker-1", DossierID: &d.ID, Role: domain.RunWorker, Runtime: "codex",
			NodeID: node.ID, LeaseEpoch: 1, PoolID: poolCodex.ID,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer, IntentRev: 1,
			StartedAt: now.Add(-5 * time.Minute), EndedAt: &wEnd, Outcome: &wOut,
		}
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("commit-1"), IntentRev: 1, DeliveredAt: wEnd}
		tx.dossiers[d.ID] = d

		s := New(&seqIDs{prefix: "rv"})
		pools := []domain.PoolSnapshot{poolCodex, poolClaude}
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunReviewer, Pools: pools, Now: now})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue reviewer failed: err=%v res=%+v", err, enq)
		}
		if enq.Run.Runtime != "claude" || enq.Run.ReviewerIndependence != domain.ReviewerCrossVendor {
			t.Fatalf("expected cross_vendor on claude, got runtime=%s ind=%s", enq.Run.Runtime, enq.Run.ReviewerIndependence)
		}

		// Complete that review round.
		rRun := *enq.Run
		rEnd := now.Add(time.Minute)
		rOut := domain.RunSucceeded
		rRun.NodeID = node.ID
		rRun.LeaseEpoch = 1
		rRun.EndedAt = &rEnd
		rRun.Outcome = &rOut
		tx.runs[rRun.ID] = rRun

		tx.audit = append(tx.audit,
			domain.AuditRow{Kind: domain.EventDossierStateChanged, DossierID: &d.ID,
				Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256}}},
			domain.AuditRow{Kind: domain.EventRunLeased, DossierID: &d.ID, EntityID: rRun.ID,
				Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256}}},
		)

		// Second review round must NOT be scheduled.
		enq2, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunReviewer, Pools: pools, Now: now.Add(2 * time.Minute)})
		if err != nil {
			t.Fatalf("Enqueue 2nd reviewer error: %v", err)
		}
		if enq2.Queued {
			t.Fatalf("second review round must not be scheduled")
		}
	})

	t.Run("solo runtime falls back to session_only", func(t *testing.T) {
		tx, d, node, poolCodex := seedBasicFixture(now)
		wEnd := now.Add(-time.Minute)
		wOut := domain.RunSucceeded
		tx.runs["worker-1"] = domain.Run{
			ID: "worker-1", DossierID: &d.ID, Role: domain.RunWorker, Runtime: "codex",
			NodeID: node.ID, LeaseEpoch: 1, PoolID: poolCodex.ID,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer, IntentRev: 1,
			StartedAt: now.Add(-5 * time.Minute), EndedAt: &wEnd, Outcome: &wOut,
		}
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("commit-1"), IntentRev: 1, DeliveredAt: wEnd}
		tx.dossiers[d.ID] = d

		s := New(&seqIDs{prefix: "rs"})
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunReviewer, Pools: []domain.PoolSnapshot{poolCodex}, Now: now})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue solo reviewer failed: err=%v res=%+v", err, enq)
		}
		if enq.Run.Runtime != "codex" || enq.Run.ReviewerIndependence != domain.ReviewerSessionOnly {
			t.Fatalf("expected session_only on codex, got runtime=%s ind=%s", enq.Run.Runtime, enq.Run.ReviewerIndependence)
		}
	})

	t.Run("blocking P0/P1 verdict with scenario blocks merge; non-blocking does not", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		d.State, d.Weight = domain.DossierDelivered, domain.WeightLight
		d.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("commit-1"), IntentRev: 1, DeliveredAt: now}
		tx.dossiers[d.ID] = d

		sevP1 := domain.SeverityP1
		// Non-blocking P1 (empty ProductionScenario) should NOT block merge.
		tx.verdicts = append(tx.verdicts, domain.Verdict{
			ID: "v-1", ArtifactSHA256: d.Delivery.ArtifactSHA256, DossierID: d.ID, IntentRev: 1,
			Provenance: domain.VerdictAgent, Decision: domain.DecisionReject, Severity: &sevP1, Reason: "style nit", ProductionScenario: "",
		})
		s := New(&seqIDs{prefix: "mg"})
		res1, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunMerge, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res1.Queued {
			t.Fatalf("non-blocking verdict should not block merge: err=%v res=%+v", err, res1)
		}

		// Now add a real blocking P1 with ProductionScenario on a fresh tx.
		tx2, d2, _, pool2 := seedBasicFixture(now)
		d2.State, d2.Weight = domain.DossierDelivered, domain.WeightLight
		d2.Delivery = &domain.Delivery{ArtifactSHA256: hashHex("commit-2"), IntentRev: 1, DeliveredAt: now}
		tx2.dossiers[d2.ID] = d2
		tx2.verdicts = append(tx2.verdicts, domain.Verdict{
			ID: "v-2", ArtifactSHA256: d2.Delivery.ArtifactSHA256, DossierID: d2.ID, IntentRev: 1,
			Provenance: domain.VerdictAgent, Decision: domain.DecisionReject, Severity: &sevP1, Reason: "race on lease",
			ProductionScenario: "concurrent pull grants duplicate lease epoch",
		})
		res2, err := s.Enqueue(ctx, tx2, EnqueueRequest{DossierID: d2.ID, Role: domain.RunMerge, Pools: []domain.PoolSnapshot{pool2}, Now: now})
		if err != nil {
			t.Fatalf("Enqueue merge error: %v", err)
		}
		if res2.Queued {
			t.Fatalf("blocking P1 with scenario must block merge, got %+v", res2)
		}
	})
}

func queueDeliveredRun(t *testing.T, now time.Time, role domain.RunRole) (*fakeTx, domain.Dossier, domain.Node, domain.PoolSnapshot, domain.Run) {
	t.Helper()
	delivery := hashHex("delivery-commit")
	workerID := domain.ID("worker-1")
	tx, d, node, pool := seedBasicFixture(now)
	d.State = domain.DossierDelivered
	d.Delivery = &domain.Delivery{ArtifactSHA256: delivery, IntentRev: d.Intent.Rev, DeliveredAt: now}
	tx.dossiers[d.ID] = d
	tx.artifacts[delivery] = domain.Artifact{SHA256: delivery, Type: domain.ArtifactCommit}
	tx.repos["repo-1"] = domain.Repository{
		ID: "repo-1", Rev: 1,
		Bindings: []domain.RefBinding{{
			Ref: "refs/heads/release", DossierID: d.ID, IntentRev: d.Intent.Rev, BoundAt: now,
		}},
	}
	tx.observations = []domain.Observation{{
		ID: "obs-1", RepoID: "repo-1", Ref: "refs/heads/release", GitOID: "abc123def", ArtifactSHA256: delivery, ObservedAt: now,
	}}
	succeeded := domain.RunSucceeded
	ended := now
	tx.runs[workerID] = domain.Run{
		ID: workerID, DossierID: &d.ID, Role: domain.RunWorker, Outcome: &succeeded,
		IntentRev: d.Intent.Rev, LeaseEpoch: 1, NodeID: node.ID, StartedAt: now.Add(-time.Minute), EndedAt: &ended,
		RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
	}
	tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventDossierStateChanged, DossierID: &d.ID,
		Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{delivery}}})
	for _, completed := range []domain.RunRole{domain.RunReviewer, domain.RunMerge} {
		id := domain.ID("done-" + string(completed))
		tx.runs[id] = domain.Run{ID: id, DossierID: &d.ID, Role: completed, IntentRev: d.Intent.Rev, LeaseEpoch: 1, Outcome: &succeeded, EndedAt: &ended}
		tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventRunLeased, EntityID: id, DossierID: &d.ID,
			Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{delivery}}})
	}
	tx.verdicts = append(tx.verdicts, domain.Verdict{
		ID: "approval", DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: delivery,
		Decision: domain.DecisionApprove, Provenance: domain.VerdictAgent,
		Principal:      domain.Principal{Kind: domain.PrincipalRun, ID: "done-reviewer"},
		IdempotencyKey: ReviewDispositionKey(tx.runs["done-reviewer"]),
	})
	tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventVerdictRecorded, DossierID: &d.ID, EntityID: "approval",
		Detail: domain.EventDetail{ReasonCode: ReviewDispositionCode, RelatedIDs: []domain.ID{"done-reviewer"},
			ArtifactHashes: []domain.Hash{delivery, hashHex("review transcript")}}})
	tx.probes = []domain.ProbeResult{{ID: "probe-1", DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: delivery,
		CheckID: "chk-1", Result: domain.VerificationPass}}
	tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventProbeRecorded, EntityID: "probe-1", DossierID: &d.ID})
	tx.sideEffects = []domain.SideEffect{{DossierID: d.ID, RunID: "done-merge", IntentRev: d.Intent.Rev,
		OpID:      domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/release"),
		ResultRef: strings.Repeat("a", 40), Action: domain.ActionMerge, State: domain.SideEffectCommitted}}
	run := domain.Run{
		ID: domain.ID("queued-" + string(role)), DossierID: &d.ID, Role: role, IntentRev: d.Intent.Rev,
		LeaseEpoch: 0, StartedAt: now, RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
	}
	tx.runs[run.ID] = run
	return tx, d, node, pool, run
}

func TestPullLeaseBriefsAreStructuredForVerifierAndMerge(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	delivery := hashHex("delivery-commit")

	queue := func(role domain.RunRole) (*fakeTx, domain.Dossier, domain.Node, domain.PoolSnapshot, domain.Run) {
		return queueDeliveredRun(t, now, role)
	}

	t.Run("verifier", func(t *testing.T) {
		tx, _, node, pool, _ := queue(domain.RunVerifier)
		res, err := New(&seqIDs{prefix: "vf"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res.Leased || res.Run.Role != domain.RunVerifier {
			t.Fatalf("Pull verifier: err=%v res=%+v", err, res)
		}
		var payload struct {
			DeliverySHA256 domain.Hash    `json:"delivery_sha256"`
			CommitSHA256   domain.Hash    `json:"commit_sha256"`
			RepoID         domain.ID      `json:"repo_id"`
			Checks         []domain.Check `json:"checks"`
		}
		if err := json.Unmarshal([]byte(res.Brief), &payload); err != nil {
			t.Fatalf("verifier brief is not JSON: %v\n%s", err, res.Brief)
		}
		if payload.DeliverySHA256 != delivery || payload.CommitSHA256 != delivery || payload.RepoID != "repo-1" ||
			len(payload.Checks) != 1 || payload.Checks[0].ID != "chk-1" || payload.Checks[0].Kind != domain.CheckProbe {
			t.Fatalf("verifier brief = %+v", payload)
		}
		if strings.Contains(res.Brief, "Goal:") {
			t.Fatalf("verifier brief fell back to prose:\n%s", res.Brief)
		}
	})

	t.Run("merge", func(t *testing.T) {
		tx, d, node, pool, _ := queue(domain.RunMerge)
		tx.observations = nil // The worker receipt may arrive before the next Git scan.
		res, err := New(&seqIDs{prefix: "mg"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res.Leased || res.Run.Role != domain.RunMerge {
			t.Fatalf("Pull merge: err=%v res=%+v", err, res)
		}
		var batch struct {
			RepoID         domain.ID
			TargetRef      string
			DeliverySHA256 domain.Hash `json:"delivery_sha256"`
			Candidates     []struct {
				DossierID domain.ID
				IntentRev domain.Revision
				RunID     domain.ID
				Branch    string
				CommitOID string
				TargetRef string
			}
		}
		if err := json.Unmarshal([]byte(res.Brief), &batch); err != nil {
			t.Fatalf("merge brief is not JSON: %v\n%s", err, res.Brief)
		}
		if batch.RepoID != "repo-1" || batch.TargetRef != "refs/heads/release" || batch.DeliverySHA256 != delivery || len(batch.Candidates) != 1 {
			t.Fatalf("merge batch = %+v", batch)
		}
		cand := batch.Candidates[0]
		if cand.DossierID != d.ID || cand.RunID != "worker-1" || cand.Branch != "fleet/"+string(d.ID)+"/"+string("worker-1") || cand.TargetRef != batch.TargetRef {
			t.Fatalf("merge candidate = %+v", cand)
		}
	})

	t.Run("worker branch binding is not a protected merge destination", func(t *testing.T) {
		tx, _, node, pool, _ := queue(domain.RunMerge)
		repo := tx.repos["repo-1"]
		repo.Bindings[0].Ref = "refs/heads/fleet/reviewed"
		tx.repos[repo.ID] = repo
		res, err := New(&seqIDs{prefix: "mg"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res.Leased {
			t.Fatalf("pull = %+v, %v", res, err)
		}
		var batch struct{ TargetRef string }
		if err := json.Unmarshal([]byte(res.Brief), &batch); err != nil || batch.TargetRef != "refs/heads/main" {
			t.Fatalf("protected merge target = %q, %v", batch.TargetRef, err)
		}
	})

	// N3 regression: no binding and no observed scan still defaults to main (unchanged).
	t.Run("no binding and unscanned repo still defaults to main", func(t *testing.T) {
		tx, _, node, pool, _ := queue(domain.RunMerge)
		repo := tx.repos["repo-1"]
		repo.Bindings = nil
		tx.repos[repo.ID] = repo
		res, err := New(&seqIDs{prefix: "mg"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res.Leased {
			t.Fatalf("pull = %+v, %v", res, err)
		}
		var batch struct{ TargetRef string }
		if err := json.Unmarshal([]byte(res.Brief), &batch); err != nil || batch.TargetRef != "refs/heads/main" {
			t.Fatalf("protected merge target = %q, %v", batch.TargetRef, err)
		}
	})

	// N2: no binding, a scanned repo with no "main" branch must
	// fail clearly up front instead of letting the pipeline run to a confusing merge-time ask.
	t.Run("no binding and no main branch fails clearly", func(t *testing.T) {
		tx, _, node, pool, _ := queue(domain.RunMerge)
		repo := tx.repos["repo-1"]
		repo.Bindings = nil
		repo.RefTips = []domain.GitTip{
			{Ref: "HEAD", OID: strings.Repeat("a", 40)},
			{Ref: "refs/heads/other", OID: strings.Repeat("b", 40)},
		}
		tx.repos[repo.ID] = repo
		_, err := New(&seqIDs{prefix: "mg"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err == nil || !strings.Contains(err.Error(), "teuet repo bind") {
			t.Fatalf("pull error = %v, want a clear error naming `teuet repo bind`", err)
		}
	})
}

func TestEmergencyObjectiveDispatchesAheadOfHigherRankedWork(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, baseDossier, node, pool := seedBasicFixture(now)
	human := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}

	// obj-1 is rank 2 but emergency; obj-2 is rank 1 and would win without the flag.
	tx.objectives["obj-1"] = domain.Objective{ID: "obj-1", Title: "P0", Priority: 2, Emergency: true, CreatedBy: human, CreatedAt: now}
	tx.objectives["obj-2"] = domain.Objective{ID: "obj-2", Title: "Ranked", Priority: 1, CreatedBy: human, CreatedAt: now}
	tx.krs["kr-2"] = domain.KeyResult{ID: "kr-2", ObjectiveID: "obj-2", Title: "Top KR", CreatedBy: human, CreatedAt: now}

	delete(tx.dossiers, "dos-1")
	for id, kr := range map[domain.ID]domain.ID{"dos-a": "kr-2", "dos-z": "kr-1"} {
		d := baseDossier
		d.ID, d.KRID = id, kr
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/" + string(id)}}}
		tx.dossiers[id] = d
	}

	s := New(&seqIDs{prefix: "em"})
	for _, id := range []domain.ID{"dos-a", "dos-z"} {
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: id, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{pool}, Now: now}); err != nil || !res.Queued {
			t.Fatalf("Enqueue(%s): err=%v res=%+v", id, err, res)
		}
	}
	for i, want := range []domain.ID{"dos-z", "dos-a"} {
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased || *pull.Run.DossierID != want {
			t.Fatalf("Pull #%d: err=%v leased=%v, want dossier %s", i, err, pull.Leased, want)
		}
	}
}

// TestStrandedVerifierRequeuesReviewer: a verifier is queued on a delivered dossier that nothing
// else ever queued a reviewer for (most often a rework the kernel's own queueing missed).
// scheduler.Pull now leases the verifier concurrently with the review it still owes (dossier
// goal: run the reviewer and the pre-merge verifier concurrently, merge waits for both) --
// only a RunMerge would still have to wait -- but it must also queue the missing reviewer
// itself, deterministically, in the same Pull call, instead of leaving the dossier waiting on a
// reviewer no one will ever create (SPEC §4.5).
func TestStrandedVerifierRequeuesReviewer(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)

	rework := hashHex("rework-commit")
	d.State = domain.DossierDelivered
	d.Delivery = &domain.Delivery{ArtifactSHA256: rework, IntentRev: d.Intent.Rev, DeliveredAt: now}
	tx.dossiers[d.ID] = d
	tx.artifacts[rework] = domain.Artifact{SHA256: rework, Type: domain.ArtifactCommit}
	tx.repos["repo-1"] = domain.Repository{ID: "repo-1"}

	// A verifier queued for this delivery, with no reviewer run ever queued alongside it.
	stranded := domain.Run{
		ID: "stale-verifier", DossierID: &d.ID, Role: domain.RunVerifier, IntentRev: d.Intent.Rev,
		LeaseEpoch: 0, StartedAt: now.Add(-time.Minute), RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
	}
	tx.runs[stranded.ID] = stranded

	s := New(&seqIDs{prefix: "sv"})
	// A miss must not trigger the missing-reviewer repair below.
	target := AcceptanceTarget{Role: domain.RunVerifier, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: hashHex("superseded")}
	req := PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now, Target: &target}
	if res, err := s.Pull(ctx, tx, req); err != nil || res.Leased || len(tx.runs) != 1 || len(tx.audit) != 0 || len(tx.claims) != 0 {
		t.Fatalf("stale target changed the queue or claims: leased=%v err=%v", res.Leased, err)
	}

	res, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if !res.Leased || res.Run.Role != domain.RunVerifier {
		t.Fatalf("Pull = %+v, want the queued verifier leased concurrently with review", res)
	}

	var reviewer *domain.Run
	for id, r := range tx.runs {
		if r.Role == domain.RunReviewer {
			run := r
			reviewer = &run
			_ = id
		}
	}
	if reviewer == nil {
		t.Fatalf("Pull did not queue a reviewer for the unreviewed delivery; runs = %+v", tx.runs)
	}
	if reviewer.DossierID == nil || *reviewer.DossierID != d.ID || reviewer.IntentRev != d.Intent.Rev {
		t.Fatalf("queued reviewer = %+v, want dossier %s intent rev %d", reviewer, d.ID, d.Intent.Rev)
	}
	if reviewer.LeaseEpoch != 0 || reviewer.NodeID != "" {
		t.Fatalf("queued reviewer should be queued, not leased: %+v", reviewer)
	}

	// The verifier is now leased, not left queued.
	if still := tx.runs["stale-verifier"]; still.LeaseEpoch == 0 || still.NodeID == "" {
		t.Fatalf("verifier should now be leased, got %+v", still)
	}

	// A second Pull call must not queue a second reviewer: Enqueue's own active-run check
	// makes the safety net idempotent.
	if _, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now}); err != nil {
		t.Fatalf("second Pull: %v", err)
	}
	count := 0
	for _, r := range tx.runs {
		if r.Role == domain.RunReviewer {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("reviewer runs queued = %d, want exactly 1", count)
	}
}

// TestReviewerAndVerifierRunConcurrently covers dossier goal #1: the reviewer and the pre-merge
// verifier are independent checks on the same delivery, so scheduler.Pull leases both without
// either waiting on the other's outcome -- only a RunMerge still waits for both. A delivered,
// unreviewed dossier with both a queued reviewer and a queued verifier must yield the verifier
// on a Pull call made before the reviewer's own receipt is ever recorded.
func TestReviewerAndVerifierRunConcurrently(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)

	delivery := hashHex("concurrent-commit")
	d.State = domain.DossierDelivered
	d.Delivery = &domain.Delivery{ArtifactSHA256: delivery, IntentRev: d.Intent.Rev, DeliveredAt: now}
	tx.dossiers[d.ID] = d
	tx.artifacts[delivery] = domain.Artifact{SHA256: delivery, Type: domain.ArtifactCommit}
	tx.repos["repo-1"] = domain.Repository{ID: "repo-1"}

	reviewer := domain.Run{
		ID: "queued-reviewer", DossierID: &d.ID, Role: domain.RunReviewer, IntentRev: d.Intent.Rev,
		LeaseEpoch: 0, StartedAt: now.Add(-time.Minute), RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
	}
	verifier := domain.Run{
		ID: "queued-verifier", DossierID: &d.ID, Role: domain.RunVerifier, IntentRev: d.Intent.Rev,
		LeaseEpoch: 0, StartedAt: now.Add(-time.Minute), RouterStateVer: RouterStateVer, PolicyPackVer: d.PolicyPackVer,
	}
	tx.runs[reviewer.ID] = reviewer
	tx.runs[verifier.ID] = verifier

	s := New(&seqIDs{prefix: "cc"})

	first, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !first.Leased || first.Run.Role != domain.RunReviewer {
		t.Fatalf("first Pull: err=%v res=%+v, want the reviewer leased first", err, first)
	}

	// Lease the verifier too, in the same cycle, before the reviewer's own receipt is
	// recorded: proves the verifier does not wait on review (the old gate it used to wait on).
	second, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !second.Leased || second.Run.Role != domain.RunVerifier {
		t.Fatalf("second Pull: err=%v res=%+v, want the verifier leased concurrently with the still-unreviewed reviewer", err, second)
	}

	got := tx.runs["queued-verifier"]
	if got.LeaseEpoch == 0 || got.NodeID == "" {
		t.Fatalf("verifier should be leased, got %+v", got)
	}
	if other := tx.runs["queued-reviewer"]; other.Outcome != nil {
		t.Fatalf("reviewer outcome recorded = %+v, want the verifier leased before it", other.Outcome)
	}
}
