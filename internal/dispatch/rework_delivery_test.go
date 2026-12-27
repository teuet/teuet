package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkerLeaseNamesUnmergedDelivery(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("unmerged delivery on current goal", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		delivered := hashHex("delivery-1")
		d.State = domain.DossierRunning
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivered, IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.dossiers[d.ID] = d
		tx.artifacts[delivered] = domain.Artifact{SHA256: delivered, Type: domain.ArtifactCommit}

		s := New(&seqIDs{prefix: "unmerged"})
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework, Pools: []domain.PoolSnapshot{pool}, Now: now,
		}); err != nil || !res.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
		}
		if pull.ReviewArtifact != delivered {
			t.Fatalf("ReviewArtifact = %q, want %q", pull.ReviewArtifact, delivered)
		}
	})

	t.Run("merged delivery is omitted", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		tx.repos["repo-1"] = domain.Repository{ID: "repo-1"}
		delivered := hashHex("delivery-merged")
		d.State = domain.DossierRunning
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivered, IntentRev: d.Intent.Rev, DeliveredAt: now}
		tx.dossiers[d.ID] = d
		tx.artifacts[delivered] = domain.Artifact{SHA256: delivered, Type: domain.ArtifactCommit}

		mergeRunID := domain.ID("merge-1")
		ended := now.Add(-time.Minute)
		succeeded := domain.RunSucceeded
		tx.runs[mergeRunID] = domain.Run{
			ID: mergeRunID, DossierID: &d.ID, Role: domain.RunMerge, Runtime: "codex",
			NodeID: node.ID, PoolID: pool.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			QueuedAt: now.Add(-2 * time.Minute), EndedAt: &ended, Outcome: &succeeded,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
		}
		tx.audit = append(tx.audit,
			domain.AuditRow{
				EventID: "ev-deliv", Kind: domain.EventDossierStateChanged, EntityKind: domain.EntityDossier,
				EntityID: d.ID, DossierID: &d.ID, At: now.Add(-3 * time.Minute),
				Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{delivered}},
			},
			domain.AuditRow{
				EventID: "ev-lease", Kind: domain.EventRunLeased, EntityKind: domain.EntityRun,
				EntityID: mergeRunID, DossierID: &d.ID, At: now.Add(-2 * time.Minute),
				Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{delivered}},
			},
		)
		opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
		tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: mergeRunID, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, State: domain.SideEffectCommitted, ResultRef: strings.Repeat("b", 40),
		})

		s := New(&seqIDs{prefix: "merged"})
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework, Pools: []domain.PoolSnapshot{pool}, Now: now,
		}); err != nil || !res.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
		}
		if pull.ReviewArtifact != "" {
			t.Fatalf("ReviewArtifact = %q, want empty for merged delivery", pull.ReviewArtifact)
		}
	})

	t.Run("changed goal is omitted", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		delivered := hashHex("delivery-old-goal")
		d.State = domain.DossierRunning
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivered, IntentRev: d.Intent.Rev, DeliveredAt: now}
		d.Intent.Rev++
		tx.dossiers[d.ID] = d
		tx.artifacts[delivered] = domain.Artifact{SHA256: delivered, Type: domain.ArtifactCommit}

		s := New(&seqIDs{prefix: "goal"})
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromSteer, Pools: []domain.PoolSnapshot{pool}, Now: now,
		}); err != nil || !res.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
		}
		if pull.ReviewArtifact != "" {
			t.Fatalf("ReviewArtifact = %q, want empty when goal changed", pull.ReviewArtifact)
		}
	})

	for _, tc := range []struct {
		name string
		req  func(domain.ID, domain.PoolSnapshot) EnqueueRequest
	}{
		{
			name: "approach steer carries delivery",
			req: func(id domain.ID, pool domain.PoolSnapshot) EnqueueRequest {
				return EnqueueRequest{
					DossierID: id, Role: domain.RunWorker, Provenance: domain.RunFromSteer,
					Pools: []domain.PoolSnapshot{pool}, Now: now,
				}
			},
		},
		{
			name: "external rejection rework carries delivery",
			req: func(id domain.ID, pool domain.PoolSnapshot) EnqueueRequest {
				return EnqueueRequest{
					DossierID: id, Role: domain.RunWorker, Provenance: domain.RunFromRework,
					Pools: []domain.PoolSnapshot{pool}, Now: now,
					BriefOverride: "External rejection rework.",
				}
			},
		},
		{
			name: "merge conflict rework carries delivery",
			req: func(id domain.ID, pool domain.PoolSnapshot) EnqueueRequest {
				return EnqueueRequest{
					DossierID: id, Role: domain.RunWorker, Provenance: domain.RunFromRework,
					Pools: []domain.PoolSnapshot{pool}, Now: now, LowestEffort: true,
					BriefOverride: "Rebase-only rework, not a new attempt.",
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, d, node, pool := seedBasicFixture(now)
			delivered := hashHex("delivery-" + tc.name)
			d.State = domain.DossierRunning
			d.Delivery = &domain.Delivery{ArtifactSHA256: delivered, IntentRev: d.Intent.Rev, DeliveredAt: now}
			tx.dossiers[d.ID] = d
			tx.artifacts[delivered] = domain.Artifact{SHA256: delivered, Type: domain.ArtifactCommit}

			s := New(&seqIDs{prefix: "carry"})
			if res, err := s.Enqueue(ctx, tx, tc.req(d.ID, pool)); err != nil || !res.Queued {
				t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
			}
			pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil || !pull.Leased {
				t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
			}
			if pull.ReviewArtifact != delivered {
				t.Fatalf("ReviewArtifact = %q, want %q", pull.ReviewArtifact, delivered)
			}
		})
	}
}

func TestWorkerLeaseNamesStoppedCommit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	seedStopped := func(tx *fakeTx, d domain.Dossier, nodeID domain.ID, runID domain.ID, ended time.Time, commit domain.Hash) {
		failed := domain.RunFailed
		tx.runs[runID] = domain.Run{
			ID: runID, DossierID: &d.ID, Role: domain.RunWorker, Runtime: "codex",
			NodeID: nodeID, PoolID: "pool-" + nodeID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			QueuedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &failed,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
		}
		tx.artifacts[commit] = domain.Artifact{SHA256: commit, Type: domain.ArtifactCommit}
		tx.links = append(tx.links, domain.ArtifactLink{
			ID: domain.ID("link-" + runID), ArtifactSHA256: commit, DossierID: d.ID,
			IntentRev: d.Intent.Rev, RunID: &runID, LinkedAt: ended,
		})
	}

	t.Run("stopped commit without delivery is named on another node", func(t *testing.T) {
		tx, d, alice, pool := seedBasicFixture(now)
		bob := alice
		bob.ID = "bob"
		tx.nodes[bob.ID] = bob
		bobPool := pool
		bobPool.ID = "pool-bob"
		bobPool.NodeID = bob.ID
		tx.pools[bobPool.ID] = bobPool

		d.State = domain.DossierRunning
		tx.dossiers[d.ID] = d
		stopped := hashHex("stopped-1")
		seedStopped(tx, d, alice.ID, "run-stopped", now.Add(-time.Minute), stopped)

		s := New(&seqIDs{prefix: "stopped"})
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled,
			Pools: []domain.PoolSnapshot{pool, bobPool}, Now: now,
		}); err != nil || !res.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: bob.ID, Pools: []domain.PoolSnapshot{bobPool}, Now: now})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
		}
		if pull.ReviewArtifact != stopped {
			t.Fatalf("ReviewArtifact = %q, want %q", pull.ReviewArtifact, stopped)
		}
	})

	t.Run("stopped commit newer than earlier delivery wins", func(t *testing.T) {
		tx, d, alice, pool := seedBasicFixture(now)
		delivered := hashHex("delivery-1")
		stopped := hashHex("stopped-2")
		d.State = domain.DossierRunning
		d.Delivery = &domain.Delivery{ArtifactSHA256: delivered, IntentRev: d.Intent.Rev, DeliveredAt: now.Add(-2 * time.Minute)}
		tx.dossiers[d.ID] = d
		tx.artifacts[delivered] = domain.Artifact{SHA256: delivered, Type: domain.ArtifactCommit}
		seedStopped(tx, d, alice.ID, "run-stopped-2", now.Add(-time.Minute), stopped)

		s := New(&seqIDs{prefix: "newer"})
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled,
			Pools: []domain.PoolSnapshot{pool}, Now: now,
		}); err != nil || !res.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: alice.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
		}
		if pull.ReviewArtifact != stopped {
			t.Fatalf("ReviewArtifact = %q, want %q", pull.ReviewArtifact, stopped)
		}
	})

	t.Run("goal change omits stopped commit", func(t *testing.T) {
		tx, d, alice, pool := seedBasicFixture(now)
		d.State = domain.DossierRunning
		tx.dossiers[d.ID] = d
		seedStopped(tx, d, alice.ID, "run-stopped-old", now.Add(-time.Minute), hashHex("stopped-old"))
		d.Intent.Rev++
		tx.dossiers[d.ID] = d

		s := New(&seqIDs{prefix: "goal"})
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromSteer,
			Pools: []domain.PoolSnapshot{pool}, Now: now,
		}); err != nil || !res.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: alice.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
		}
		if pull.ReviewArtifact != "" {
			t.Fatalf("ReviewArtifact = %q, want empty after goal change", pull.ReviewArtifact)
		}
	})

	t.Run("multi-repo stopped commit is named in DeliverySHA256s with CommitBundles", func(t *testing.T) {
		tx, d, alice, pool := seedBasicFixture(now)
		d.State = domain.DossierRunning
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}
		repo2 := tx.repos["repo-1"]
		repo2.ID = "repo-2"
		repo2.Root = "/tmp/repo-2"
		tx.repos["repo-2"] = repo2
		alice.Repos = []domain.ID{"repo-1", "repo-2"}
		tx.nodes[alice.ID] = alice
		pool.AllowedRepos = []domain.ID{"repo-1", "repo-2"}
		tx.pools[pool.ID] = pool
		tx.dossiers[d.ID] = d

		c1 := hashHex("stopped-repo1")
		c2 := hashHex("stopped-repo2")
		bundle := hashHex("stopped-bundle")
		failed := domain.RunFailed
		ended := now.Add(-time.Minute)
		runID := domain.ID("run-stopped-multi")
		tx.runs[runID] = domain.Run{
			ID: runID, DossierID: &d.ID, Role: domain.RunWorker, Runtime: "codex",
			NodeID: alice.ID, PoolID: pool.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			QueuedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &failed,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
		}
		tx.artifacts[c1] = domain.Artifact{SHA256: c1, Type: domain.ArtifactCommit}
		tx.artifacts[c2] = domain.Artifact{SHA256: c2, Type: domain.ArtifactCommit}
		tx.artifacts[bundle] = domain.Artifact{SHA256: bundle, Type: domain.ArtifactOther}
		tx.links = append(tx.links,
			domain.ArtifactLink{ID: "link-c1", ArtifactSHA256: c1, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: &runID, LinkedAt: ended},
			domain.ArtifactLink{ID: "link-c2", ArtifactSHA256: c2, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: &runID, LinkedAt: ended},
			domain.ArtifactLink{ID: "link-b", ArtifactSHA256: bundle, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: &runID, LinkedAt: ended},
		)
		rawRepos, _ := json.Marshal([]domain.RepositoryDelivery{
			{RepoID: "repo-1", CommitSHA256: c1},
			{RepoID: "repo-2", CommitSHA256: c2},
		})
		tx.audit = append(tx.audit, domain.AuditRow{
			EventID: "ev-multi", Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun, EntityID: runID,
			DossierID: &d.ID, At: ended, Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: RepoDeliveriesField, After: rawRepos}}},
		})

		s := New(&seqIDs{prefix: "multi"})
		if res, err := s.Enqueue(ctx, tx, EnqueueRequest{
			DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled,
			Pools: []domain.PoolSnapshot{pool}, Now: now,
		}); err != nil || !res.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, res)
		}
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: alice.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased {
			t.Fatalf("Pull failed: err=%v pull=%+v", err, pull)
		}
		if pull.DeliverySHA256s["repo-1"] != c1 || pull.DeliverySHA256s["repo-2"] != c2 {
			t.Fatalf("DeliverySHA256s = %+v, want repo-1=%s repo-2=%s", pull.DeliverySHA256s, c1, c2)
		}
		if len(pull.CommitBundles) != 1 || pull.CommitBundles[0] != bundle {
			t.Fatalf("CommitBundles = %+v, want [%s]", pull.CommitBundles, bundle)
		}
	})
}
