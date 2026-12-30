package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkerContinuationRule(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("rejected twice gives three rounds in one worktree", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		pool.Models = []string{"model-a"}
		tx.pools[pool.ID] = pool
		s := New(&seqIDs{prefix: "rej"})
		ctx := t.Context()

		// Round 1: fresh worktree.
		enq1, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !enq1.Queued {
			t.Fatalf("Enqueue r1 = %+v, %v", enq1, err)
		}
		pull1, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now.Add(time.Second)})
		if err != nil || !pull1.Leased {
			t.Fatalf("Pull r1 = %+v, %v", pull1, err)
		}
		r1 := *pull1.Run
		r1.SessionID = "sess-1"
		done := domain.RunSucceeded
		end1 := now.Add(time.Minute)
		r1.Outcome, r1.EndedAt = &done, &end1
		tx.runs[r1.ID] = r1
		tx.verdicts = append(tx.verdicts, domain.Verdict{
			ID: "v-1", DossierID: d.ID, IntentRev: d.Intent.Rev, Decision: domain.DecisionReject, Reason: "bob found gap 1", CreatedAt: end1.Add(time.Second),
		})

		// Round 2: same worktree, keeps runtime/model/effort.
		enq2, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework, Pools: []domain.PoolSnapshot{pool}, Now: end1.Add(2 * time.Second)})
		if err != nil || !enq2.Queued {
			t.Fatalf("Enqueue r2 = %+v, %v", enq2, err)
		}
		if enq2.Run.ResumeRunID != r1.ID || enq2.Run.ResumeNodeID != node.ID || enq2.Run.SessionID != "" {
			t.Fatalf("r2 = %+v, want worktree from %s with new session", enq2.Run, r1.ID)
		}
		pull2, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: end1.Add(3 * time.Second)})
		if err != nil || !pull2.Leased {
			t.Fatalf("Pull r2 = %+v, %v", pull2, err)
		}
		if pull2.Transfer.PriorRuntime != r1.Runtime || pull2.Transfer.PriorModel != "model-a" || len(pull2.Transfer.WorktreeRunIDs) != 1 || pull2.Transfer.WorktreeRunIDs[0] != r1.ID {
			t.Fatalf("r2 transfer = %+v", pull2.Transfer)
		}
		r2 := *pull2.Run
		r2.SessionID = "sess-2"
		end2 := end1.Add(time.Minute)
		r2.Outcome, r2.EndedAt = &done, &end2
		tx.runs[r2.ID] = r2
		tx.verdicts = append(tx.verdicts, domain.Verdict{
			ID: "v-2", DossierID: d.ID, IntentRev: d.Intent.Rev, Decision: domain.DecisionReject, Reason: "bob found gap 2", CreatedAt: end2.Add(time.Second),
		})

		// Round 3: still same worktree chain [r2, r1].
		enq3, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework, Pools: []domain.PoolSnapshot{pool}, Now: end2.Add(2 * time.Second)})
		if err != nil || !enq3.Queued {
			t.Fatalf("Enqueue r3 = %+v, %v", enq3, err)
		}
		if enq3.Run.ResumeRunID != r2.ID || enq3.Run.ResumeNodeID != node.ID || enq3.Run.SessionID != "" {
			t.Fatalf("r3 = %+v, want worktree from %s with new session", enq3.Run, r2.ID)
		}
		pull3, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: end2.Add(3 * time.Second)})
		if err != nil || !pull3.Leased {
			t.Fatalf("Pull r3 = %+v, %v", pull3, err)
		}
		if len(pull3.Transfer.WorktreeRunIDs) != 2 || pull3.Transfer.WorktreeRunIDs[0] != r2.ID || pull3.Transfer.WorktreeRunIDs[1] != r1.ID {
			t.Fatalf("r3 worktree chain = %v, want [%s %s]", pull3.Transfer.WorktreeRunIDs, r2.ID, r1.ID)
		}
	})

	t.Run("fresh worktree after two environment failures in a row", func(t *testing.T) {
		ctx := t.Context()
		tx, d, node, pool := seedBasicFixture(now)
		failed := domain.RunFailed
		t1, t2 := now.Add(time.Minute), now.Add(2*time.Minute)
		tx.runs["w1"] = domain.Run{
			ID: "w1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "s1", QueuedAt: now, EndedAt: &t1, Outcome: &failed,
		}
		tx.runs["w2"] = domain.Run{
			ID: "w2", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "s2", ResumeNodeID: node.ID, ResumeRunID: "w1",
			QueuedAt: t1.Add(time.Second), EndedAt: &t2, Outcome: &failed,
		}
		tx.audit = append(tx.audit,
			domain.AuditRow{Kind: domain.EventRunCompleted, EntityID: "w1", DossierID: &d.ID, At: t1, Detail: domain.EventDetail{ReasonCode: "environment"}},
			domain.AuditRow{Kind: domain.EventRunCompleted, EntityID: "w2", DossierID: &d.ID, At: t2, Detail: domain.EventDetail{ReasonCode: "environment"}},
		)
		enq, err := New(&seqIDs{prefix: "ef"}).Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled, Pools: []domain.PoolSnapshot{pool}, Now: t2.Add(time.Second)})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		if enq.Run.ResumeRunID != "" || enq.Run.ResumeNodeID != "" || enq.Run.SessionID != "" {
			t.Fatalf("after 2 env failures got %+v, want fresh worktree", enq.Run)
		}
	})

	t.Run("same worktree and session after the delivery landed", func(t *testing.T) {
		ctx := t.Context()
		tx, d, node, pool := seedBasicFixture(now)
		done := domain.RunSucceeded
		end := now.Add(time.Minute)
		tx.runs["w1"] = domain.Run{
			ID: "w1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "s1", QueuedAt: now, EndedAt: &end, Outcome: &done,
		}
		tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
			OpID: "se-1", DossierID: d.ID, Action: domain.ActionMerge, State: domain.SideEffectCommitted, UpdatedAt: end.Add(time.Second),
		})
		enq, err := New(&seqIDs{prefix: "ld"}).Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled, Pools: []domain.PoolSnapshot{pool}, Now: end.Add(2 * time.Second)})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		if enq.Run.ResumeRunID != "w1" || enq.Run.ResumeNodeID != node.ID {
			t.Fatalf("after landed delivery got %+v, want predecessor w1 kept", enq.Run)
		}
	})
}
