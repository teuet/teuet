package dispatch

import (
	"context"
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
			StartedAt: now.Add(-2 * time.Minute), EndedAt: &ended, Outcome: &succeeded,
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
			name: "combined failure rework carries delivery",
			req: func(id domain.ID, pool domain.PoolSnapshot) EnqueueRequest {
				return EnqueueRequest{
					DossierID: id, Role: domain.RunWorker, Provenance: domain.RunFromRework,
					Pools: []domain.PoolSnapshot{pool}, Now: now,
					BriefOverride: "Combined failure rework.",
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
