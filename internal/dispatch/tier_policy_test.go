package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/merge"
)

func TestTierPerRole(t *testing.T) {
	sizeS := domain.ComplexityS
	capFail := domain.FailureCapability
	envFail := domain.FailureEnvironment
	tierHigh := domain.TierHigh
	tierStrong := domain.TierStrong

	allRoles := []domain.RunRole{
		domain.RunWorker,
		domain.RunReviewer,
		domain.RunCoordinator,
		domain.RunAuditor,
		domain.RunProposer,
	}

	t.Run("matrix", func(t *testing.T) {
		cases := []struct {
			name   string
			d      domain.Dossier
			rebase bool
			raise  bool
			want   map[domain.RunRole]domain.ModelTier
		}{
			{
				name: "default mid for every model role",
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierMid,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name: "complexity S lowers worker only",
				d:    domain.Dossier{ComplexityTier: &sizeS},
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierLow,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name:   "mechanical rebase lowers worker only",
				rebase: true,
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierLow,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name:   "min_model_tier high raises worker only including complexity S and rebase",
				d:      domain.Dossier{ComplexityTier: &sizeS, MinModelTier: &tierHigh},
				rebase: true,
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierHigh,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name: "min_model_tier strong raises worker only",
				d:    domain.Dossier{MinModelTier: &tierStrong},
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierStrong,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name: "irreversible task_type raises reviewer only even for complexity S",
				d:    domain.Dossier{ComplexityTier: &sizeS, TaskType: "migration"},
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierLow,
					domain.RunReviewer:    domain.TierHigh,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name:  "ledger raise lifts reviewer only",
				d:     domain.Dossier{ComplexityTier: &sizeS},
				raise: true,
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierLow,
					domain.RunReviewer:    domain.TierHigh,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name: "one capability failure on current intent raises worker only",
				d: domain.Dossier{
					ComplexityTier: &sizeS,
					Intent:         domain.Intent{Rev: 2},
					Attempts: []domain.Attempt{
						{IntentRev: 1, FailureClass: &capFail},
						{IntentRev: 2, FailureClass: &capFail},
					},
				},
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierMid,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name: "multiple capability failures escalate worker up to strong and never other roles",
				d: domain.Dossier{
					Intent: domain.Intent{Rev: 1},
					Attempts: []domain.Attempt{
						{IntentRev: 1, FailureClass: &capFail},
						{IntentRev: 1, FailureClass: &capFail},
						{IntentRev: 1, FailureClass: &capFail},
					},
				},
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierStrong,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
			{
				name: "environment failure raises no role",
				d: domain.Dossier{
					Intent:   domain.Intent{Rev: 1},
					Attempts: []domain.Attempt{{IntentRev: 1, FailureClass: &envFail}},
				},
				want: map[domain.RunRole]domain.ModelTier{
					domain.RunWorker:      domain.TierMid,
					domain.RunReviewer:    domain.TierMid,
					domain.RunCoordinator: domain.TierMid,
					domain.RunAuditor:     domain.TierMid,
					domain.RunProposer:    domain.TierMid,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, role := range allRoles {
					var got domain.ModelTier
					if role == domain.RunReviewer {
						got = genome.RequestedTier(tc.d, role, tc.raise)
					} else {
						got = genome.RequestedTier(tc.d, role, tc.rebase)
					}
					if want := tc.want[role]; got != want {
						t.Errorf("%s: got %s, want %s", role, got, want)
					}
				}
				for _, det := range []domain.RunRole{domain.RunVerifier, domain.RunMerge} {
					if got := genome.RequestedTier(tc.d, det); got != "" {
						t.Errorf("%s: got %q, want empty", det, got)
					}
				}
			})
		}
	})

	t.Run("routing and genome agree across roles", func(t *testing.T) {
		now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
		_, d, node, pool := seedBasicFixture(now)
		d.MinModelTier = &tierStrong
		for _, complexity := range []*domain.ComplexityTier{nil, &sizeS} {
			d.ComplexityTier = complexity
			for _, role := range allRoles {
				want := genome.RequestedTier(d, role)
				result := filterArms([]domain.Node{node}, []domain.PoolSnapshot{pool}, &d, role, false, "", nil, now, nil, nil)
				if len(result.survivors) == 0 {
					t.Fatalf("%s: no routing candidates: %+v", role, result)
				}
				if got := rankArms(result.survivors, true)[0].tier; got != want {
					t.Errorf("%s: picked tier %s, want %s", role, got, want)
				}
			}
		}
	})

	t.Run("run forbidden applies min_model_tier to worker only", func(t *testing.T) {
		mid := string(domain.TierMid)
		d := domain.Dossier{MinModelTier: &tierHigh}
		if !RunForbidden(d, domain.Run{LeaseEpoch: 1, Role: domain.RunWorker, ModelTier: &mid}, nil, nil) {
			t.Error("worker below min_model_tier should be forbidden")
		}
		for _, role := range []domain.RunRole{domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor, domain.RunProposer} {
			if RunForbidden(d, domain.Run{LeaseEpoch: 1, Role: role, ModelTier: &mid}, nil, nil) {
				t.Errorf("%s below min_model_tier should not be forbidden", role)
			}
		}
	})

	t.Run("rebase worker respects min_model_tier", func(t *testing.T) {
		now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
		tx, d, _, _ := seedBasicFixture(now)
		d.MinModelTier = tierPtr(domain.TierHigh)
		tx.dossiers[d.ID] = d
		res, err := enqueueRouted(t, New(&seqIDs{}), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now, LowestEffort: true})
		if err != nil || !res.Queued || res.Run.ModelTier == nil || *res.Run.ModelTier != string(domain.TierHigh) {
			t.Fatalf("result = %+v, error = %v", res, err)
		}
	})

	t.Run("nearest qualifying profile when node has no mid reviewer", func(t *testing.T) {
		now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
		tx, d, node, pool := seedBasicFixture(now)
		delivery := hashHex("delivery")
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivery, IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.artifacts[delivery] = domain.Artifact{SHA256: delivery, Type: domain.ArtifactCommit}
		tx.dossiers[d.ID] = d
		pool.Models = []string{"codex-high", "codex-strong"}
		pool.ModelCapabilities = []domain.ModelCapability{
			{Name: "codex-high", Tier: domain.TierHigh},
			{Name: "codex-strong", Tier: domain.TierStrong},
		}
		tx.pools[pool.ID] = pool

		sched := New(&seqIDs{})
		enq, err := enqueueRouted(t, sched, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunReviewer, Now: now})
		if err != nil || !enq.Queued || enq.Run.ModelTier == nil || *enq.Run.ModelTier != string(domain.TierHigh) {
			t.Fatalf("enqueue = %+v, err = %v", enq, err)
		}
		pulled, err := sched.Pull(context.Background(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pulled.Leased || pulled.Run.ModelTier == nil || *pulled.Run.ModelTier != string(domain.TierHigh) {
			t.Fatalf("pull = %+v, err = %v", pulled, err)
		}
	})
}

func TestReviewerTierAfterMiss(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	sizeS := domain.ComplexityS
	capFail := domain.FailureCapability
	tierStrong := domain.TierStrong
	delivery1 := hashHex("delivery-1")
	delivery2 := hashHex("delivery-2")
	checkReq := domain.ID("req-test")
	checkOpt := domain.ID("opt-test")

	seedReviewable := func() (*fakeTx, domain.Dossier, domain.Node, domain.PoolSnapshot) {
		tx, d, node, pool := seedBasicFixture(now)
		d.Owner = "alice"
		node.Owner = "alice"
		node.AcceptFrom = []domain.ID{"alice"}
		d.State = domain.DossierDelivered
		d.ComplexityTier = &sizeS
		d.MinModelTier = &tierStrong
		d.Intent = domain.Intent{
			Rev: 1,
			IntentDraft: domain.IntentDraft{
				Goal: "Fix router",
				Acceptance: []domain.Check{
					{ID: checkReq, Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
					{ID: checkOpt, Kind: domain.CheckProbe, Spec: "go vet ./...", Required: false},
				},
			},
		}
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivery2, IntentRev: 1, DeliveredAt: now}
		tx.artifacts[delivery1] = domain.Artifact{SHA256: delivery1, Type: domain.ArtifactCommit}
		tx.artifacts[delivery2] = domain.Artifact{SHA256: delivery2, Type: domain.ArtifactCommit}
		d.Attempts = []domain.Attempt{{AttemptNo: 1, IntentRev: 1, FailureClass: &capFail}}
		tx.nodes[node.ID] = node
		tx.dossiers[d.ID] = d
		return tx, d, node, pool
	}

	addApproval := func(tx *fakeTx, d domain.Dossier, runID domain.ID, intentRev domain.Revision, delivery domain.Hash) {
		ended := now.Add(-time.Minute)
		outcome := domain.RunSucceeded
		rRun := domain.Run{
			ID: runID, DossierID: &d.ID, Role: domain.RunReviewer, Runtime: "codex",
			NodeID: "node-1", PoolID: "pool-1", LeaseEpoch: 1, IntentRev: intentRev,
			QueuedAt: now.Add(-2 * time.Minute), EndedAt: &ended, Outcome: &outcome,
		}
		tx.runs[rRun.ID] = rRun
		tx.verdicts = append(tx.verdicts, domain.Verdict{
			ID:             domain.ID("verdict-" + string(runID)),
			ArtifactSHA256: delivery,
			DossierID:      d.ID,
			IntentRev:      intentRev,
			Decision:       domain.DecisionApprove,
			Provenance:     domain.VerdictAgent,
			Principal:      domain.Principal{Kind: domain.PrincipalRun, ID: rRun.ID},
			IdempotencyKey: ReviewDispositionKey(rRun),
			CreatedAt:      ended,
		})
	}

	combinedReason := (&merge.CombinedFailure{Tip: strings.Repeat("b", 40), Failures: []string{"example.invalid/bob: TestRace"}}).Reason()
	addMergeOutcome := func(tx *fakeTx, d domain.Dossier, runID domain.ID, delivery domain.Hash, state domain.SideEffectState, reason string) {
		opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
		ended := now.Add(-30 * time.Second)
		outcome := domain.RunFailed
		kind := domain.EventSideEffectFenceRejected
		if state == domain.SideEffectCommitted {
			outcome = domain.RunSucceeded
			kind = domain.EventSideEffectCommitted
		}
		mRun := domain.Run{
			ID: runID, DossierID: &d.ID, Role: domain.RunMerge,
			NodeID: "node-1", LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			QueuedAt: now.Add(-45 * time.Second), EndedAt: &ended, Outcome: &outcome,
		}
		tx.runs[mRun.ID] = mRun
		tx.audit = append(tx.audit,
			domain.AuditRow{
				EventID: domain.ID("lease-" + string(runID)), Kind: domain.EventRunLeased,
				EntityKind: domain.EntityRun, EntityID: mRun.ID, DossierID: &d.ID,
				Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{delivery}},
			},
			domain.AuditRow{
				EventID: domain.ID("se-" + string(runID)), Kind: kind,
				EntityKind: domain.EntitySideEffect, EntityID: domain.ID(opID), DossierID: &d.ID,
				Detail: domain.EventDetail{RelatedIDs: []domain.ID{mRun.ID}, ReasonCode: reason},
			},
		)
		tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: mRun.ID, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main",
			State: state, Reason: reason,
		})
	}

	enqueueAndPullReviewer := func(t *testing.T, tx *fakeTx, d domain.Dossier, node domain.Node, pool domain.PoolSnapshot) domain.ModelTier {
		t.Helper()
		tx.dossiers[d.ID] = d
		sched := New(&seqIDs{})
		enq, err := enqueueRouted(t, sched, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunReviewer, Now: now})
		if err != nil || !enq.Queued || enq.Run.ModelTier == nil {
			t.Fatalf("enqueue = %+v, err = %v", enq, err)
		}
		pulled, err := sched.Pull(context.Background(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pulled.Leased || pulled.Run.ModelTier == nil {
			t.Fatalf("pull = %+v, err = %v", pulled, err)
		}
		if *enq.Run.ModelTier != *pulled.Run.ModelTier {
			t.Fatalf("enqueue tier %s != pull tier %s", *enq.Run.ModelTier, *pulled.Run.ModelTier)
		}
		return domain.ModelTier(*pulled.Run.ModelTier)
	}

	cases := []struct {
		name  string
		setup func(tx *fakeTx, d *domain.Dossier)
		want  domain.ModelTier
	}{
		{
			name: "baseline mid despite complexity S, min_model_tier strong, and worker capability failure",
			want: domain.TierMid,
		},
		{
			name: "irreversible task type raises reviewer to high",
			setup: func(_ *fakeTx, d *domain.Dossier) {
				d.TaskType = "release"
			},
			want: domain.TierHigh,
		},
		{
			name: "recorded irreversible side effect raises reviewer to high",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
					OpID: hashHex("se-deploy"), DossierID: d.ID, IntentRev: 1,
					Action: domain.ActionDeploy, Target: "prod", State: domain.SideEffectRequested,
				})
			},
			want: domain.TierHigh,
		},
		{
			name: "fence-rejected irreversible side effect does not raise reviewer",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
					OpID: hashHex("se-deploy-rej"), DossierID: d.ID, IntentRev: 1,
					Action: domain.ActionDeploy, Target: "prod", State: domain.SideEffectFenceRejected,
				})
			},
			want: domain.TierMid,
		},
		{
			name: "required check failed on approved delivery raises reviewer to high",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				tx.probes = append(tx.probes, domain.ProbeResult{
					ID: "probe-1", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
					CheckID: checkReq, Result: domain.VerificationFail, RecordedAt: now.Add(-30 * time.Second),
				})
			},
			want: domain.TierHigh,
		},
		{
			name: "scoped check failed on approved delivery raises reviewer to high",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				tx.probes = append(tx.probes, domain.ProbeResult{
					ID: "probe-1", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
					CheckID: domain.ScopedCheckID, Result: domain.VerificationFail, RecordedAt: now.Add(-30 * time.Second),
				})
			},
			want: domain.TierHigh,
		},
		{
			name: "post-merge failure after pre-merge pass on approved delivery raises reviewer to high",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				tx.probes = append(tx.probes,
					domain.ProbeResult{
						ID: "probe-1", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
						CheckID: checkReq, Result: domain.VerificationPass, RecordedAt: now.Add(-40 * time.Second),
					},
					domain.ProbeResult{
						ID: "probe-2", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
						CheckID: checkReq, Result: domain.VerificationFail, RecordedAt: now.Add(-20 * time.Second),
					},
				)
			},
			want: domain.TierHigh,
		},
		{
			name: "combined merge failure after reviewer approval raises reviewer to high",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				addMergeOutcome(tx, *d, "merge-1", delivery1, domain.SideEffectFenceRejected, combinedReason)
			},
			want: domain.TierHigh,
		},
		{
			name: "combined merge failure later passed on same commit keeps reviewer mid",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				addMergeOutcome(tx, *d, "merge-1", delivery1, domain.SideEffectFenceRejected, combinedReason)
				addMergeOutcome(tx, *d, "merge-2", delivery1, domain.SideEffectCommitted, "fast-forward published")
			},
			want: domain.TierMid,
		},
		{
			name: "combined merge failure followed by pass of another commit leaves reviewer high",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				addMergeOutcome(tx, *d, "merge-1", delivery1, domain.SideEffectFenceRejected, combinedReason)
				addMergeOutcome(tx, *d, "merge-2", delivery2, domain.SideEffectCommitted, "fast-forward published")
				// Real stores keep one side-effect row per op_id; keep only the later committed row.
				tx.sideEffects = tx.sideEffects[len(tx.sideEffects)-1:]
			},
			want: domain.TierHigh,
		},
		{
			name: "combined merge failure on unapproved delivery keeps reviewer mid",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				addMergeOutcome(tx, *d, "merge-2", delivery2, domain.SideEffectFenceRejected, combinedReason)
			},
			want: domain.TierMid,
		},
		{
			name: "flaky check that later passed on approved delivery keeps reviewer mid",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				tx.probes = append(tx.probes,
					domain.ProbeResult{
						ID: "probe-1", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
						CheckID: checkReq, Result: domain.VerificationFail, RecordedAt: now.Add(-40 * time.Second),
					},
					domain.ProbeResult{
						ID: "probe-2", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
						CheckID: checkReq, Result: domain.VerificationPass, RecordedAt: now.Add(-20 * time.Second),
					},
				)
			},
			want: domain.TierMid,
		},
		{
			name: "optional check failure on approved delivery keeps reviewer mid",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				tx.probes = append(tx.probes, domain.ProbeResult{
					ID: "probe-1", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
					CheckID: checkOpt, Result: domain.VerificationFail, RecordedAt: now.Add(-30 * time.Second),
				})
			},
			want: domain.TierMid,
		},
		{
			name: "mechanical rebase conflict after approval keeps reviewer mid",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
					OpID: hashHex("se-conflict"), DossierID: d.ID, IntentRev: 1,
					Action: domain.ActionMerge, Target: "refs/heads/main",
					State: domain.SideEffectFenceRejected, Reason: merge.ReasonRebaseConflict,
				})
			},
			want: domain.TierMid,
		},
		{
			name: "required check failure without reviewer approval keeps reviewer mid",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				tx.probes = append(tx.probes, domain.ProbeResult{
					ID: "probe-1", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
					CheckID: checkReq, Result: domain.VerificationFail, RecordedAt: now.Add(-30 * time.Second),
				})
			},
			want: domain.TierMid,
		},
		{
			name: "miss on an earlier goal does not raise reviewer on new intent rev",
			setup: func(tx *fakeTx, d *domain.Dossier) {
				addApproval(tx, *d, "rev-1", 1, delivery1)
				tx.probes = append(tx.probes, domain.ProbeResult{
					ID: "probe-1", DossierID: d.ID, IntentRev: 1, DeliverySHA256: delivery1,
					CheckID: checkReq, Result: domain.VerificationFail, RecordedAt: now.Add(-30 * time.Second),
				})
				d.Intent.Rev = 2
				d.Delivery = &domain.Delivery{ArtifactSHA256: delivery2, IntentRev: 2, DeliveredAt: now}
			},
			want: domain.TierMid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, node, pool := seedReviewable()
			if tc.setup != nil {
				tc.setup(tx, &d)
			}
			if got := enqueueAndPullReviewer(t, tx, d, node, pool); got != tc.want {
				t.Errorf("reviewer tier = %s, want %s", got, tc.want)
			}
		})
	}
}
