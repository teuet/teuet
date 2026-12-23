package dispatch

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWorkerContinuationRule(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("rejected twice gives three rounds in one worktree each with a new session", func(t *testing.T) {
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

		// Round 2: same worktree, new session, keeps runtime/model/effort.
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

		// Round 3: still same worktree chain [r2, r1], new session.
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

	t.Run("interrupted round and failed check continue the session", func(t *testing.T) {
		ctx := t.Context()

		// Lost lease continues session with non-empty delta.
		tx, d, node, pool := seedBasicFixture(now)
		lost := domain.RunLeaseLost
		end := now.Add(time.Minute)
		tx.runs["w1"] = domain.Run{
			ID: "w1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "sess-1", StartedAt: now, EndedAt: &end, Outcome: &lost,
		}
		tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventRunLeaseLost, EntityID: "w1", DossierID: &d.ID, At: end})
		enq, err := New(&seqIDs{prefix: "ll"}).Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled, Pools: []domain.PoolSnapshot{pool}, Now: end.Add(time.Second)})
		if err != nil || !enq.Queued || enq.Run.SessionID != "sess-1" || enq.Run.ResumeRunID != "w1" || strings.TrimSpace(enq.Run.ResumeBriefDelta) == "" {
			t.Fatalf("lost lease enqueue = %+v, %v", enq.Run, err)
		}

		// Failed check on delivery continues session with failing check in delta.
		tx2, d2, node2, pool2 := seedBasicFixture(now)
		done := domain.RunSucceeded
		hash := domain.Hash(strings.Repeat("a", 64))
		d2.Delivery = &domain.Delivery{ArtifactSHA256: hash, IntentRev: d2.Intent.Rev}
		tx2.dossiers[d2.ID] = d2
		tx2.runs["w1"] = domain.Run{
			ID: "w1", DossierID: &d2.ID, Role: domain.RunWorker, NodeID: node2.ID, Runtime: pool2.Runtime,
			IntentRev: d2.Intent.Rev, SessionID: "sess-chk", StartedAt: now, EndedAt: &end, Outcome: &done,
		}
		tx2.probes = append(tx2.probes, domain.ProbeResult{
			DossierID: d2.ID, IntentRev: d2.Intent.Rev, DeliverySHA256: hash, CheckID: "chk-1", Result: domain.VerificationFail,
		})
		enq2, err := New(&seqIDs{prefix: "fc"}).Enqueue(ctx, tx2, EnqueueRequest{DossierID: d2.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework, Pools: []domain.PoolSnapshot{pool2}, Now: end.Add(time.Second)})
		if err != nil || !enq2.Queued || enq2.Run.SessionID != "sess-chk" || !strings.Contains(enq2.Run.ResumeBriefDelta, "chk-1") {
			t.Fatalf("failed check enqueue = %+v, %v", enq2.Run, err)
		}
	})

	t.Run("refused and silent sessions are not continued but worktree is", func(t *testing.T) {
		ctx := t.Context()
		for _, tc := range []struct {
			name   string
			reason string
			msg    string
		}{
			{"refused", "refused", "safety refusal"},
			{"silent", "environment", domain.RunSilentPrefix + ": quiet"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tx, d, node, pool := seedBasicFixture(now)
				pool2 := pool
				pool2.ID, pool2.Runtime, pool2.Vendor = "pool-2", "claude", "anthropic"
				node.Runtimes = []string{pool.Runtime, pool2.Runtime}
				tx.nodes[node.ID] = node
				tx.pools[pool2.ID] = pool2
				pools := []domain.PoolSnapshot{pool, pool2}
				failed := domain.RunFailed
				end := now.Add(time.Minute)
				tx.runs["w1"] = domain.Run{
					ID: "w1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime, PoolID: pool.ID,
					IntentRev: d.Intent.Rev, SessionID: "sess-bad", StartedAt: now, EndedAt: &end, Outcome: &failed,
				}
				rawMsg, _ := json.Marshal(tc.msg)
				tx.audit = append(tx.audit, domain.AuditRow{
					Kind: domain.EventRunCompleted, EntityID: "w1", DossierID: &d.ID, At: end,
					Detail: domain.EventDetail{
						ReasonCode: tc.reason,
						Changes:    []domain.FieldChange{{Field: domain.ReceiptErrorMessageField, After: rawMsg}},
					},
				})
				enq, err := New(&seqIDs{prefix: "rs"}).Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled, Pools: pools, Now: end.Add(time.Second)})
				if err != nil || !enq.Queued {
					t.Fatalf("Enqueue = %+v, %v", enq, err)
				}
				if enq.Run.SessionID != "" || enq.Run.ResumeRunID != "w1" || enq.Run.ResumeNodeID != node.ID {
					t.Fatalf("run = %+v, want worktree kept without session", enq.Run)
				}
			})
		}
	})

	t.Run("fresh worktree after two environment failures in a row", func(t *testing.T) {
		ctx := t.Context()
		tx, d, node, pool := seedBasicFixture(now)
		failed := domain.RunFailed
		t1, t2 := now.Add(time.Minute), now.Add(2*time.Minute)
		tx.runs["w1"] = domain.Run{
			ID: "w1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "s1", StartedAt: now, EndedAt: &t1, Outcome: &failed,
		}
		tx.runs["w2"] = domain.Run{
			ID: "w2", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "s2", ResumeNodeID: node.ID, ResumeRunID: "w1",
			StartedAt: t1.Add(time.Second), EndedAt: &t2, Outcome: &failed,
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

	t.Run("fresh worktree after delivery landed", func(t *testing.T) {
		ctx := t.Context()
		tx, d, node, pool := seedBasicFixture(now)
		done := domain.RunSucceeded
		end := now.Add(time.Minute)
		tx.runs["w1"] = domain.Run{
			ID: "w1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "s1", StartedAt: now, EndedAt: &end, Outcome: &done,
		}
		tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
			OpID: "se-1", DossierID: d.ID, Action: domain.ActionMerge, State: domain.SideEffectCommitted, UpdatedAt: end.Add(time.Second),
		})
		enq, err := New(&seqIDs{prefix: "ld"}).Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled, Pools: []domain.PoolSnapshot{pool}, Now: end.Add(2 * time.Second)})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v", enq, err)
		}
		if enq.Run.ResumeRunID != "" || enq.Run.ResumeNodeID != "" || enq.Run.SessionID != "" {
			t.Fatalf("after landed delivery got %+v, want fresh worktree", enq.Run)
		}
	})

	t.Run("multi-repo partial landing keeps predecessor until all changed repos land", func(t *testing.T) {
		ctx := t.Context()
		tx, d, node, pool := seedBasicFixture(now)
		tx.repos["repo-1"] = domain.Repository{ID: "repo-1"}
		tx.repos["repo-2"] = domain.Repository{ID: "repo-2"}
		node.Repos = []domain.ID{"repo-1", "repo-2"}
		tx.nodes[node.ID] = node
		pool.AllowedRepos = []domain.ID{"repo-1", "repo-2"}
		tx.pools[pool.ID] = pool
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}
		tx.dossiers[d.ID] = d

		done := domain.RunSucceeded
		end := now.Add(time.Minute)
		manifestHash := domain.Hash(strings.Repeat("m", 64))
		rawManifest, _ := json.Marshal([]domain.RepositoryDelivery{
			{RepoID: "repo-1", CommitSHA256: domain.Hash(strings.Repeat("1", 64))},
			{RepoID: "repo-2", CommitSHA256: domain.Hash(strings.Repeat("2", 64))},
		})
		tx.runs["w1"] = domain.Run{
			ID: "w1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, SessionID: "s1", StartedAt: now, EndedAt: &end, Outcome: &done,
		}
		tx.audit = append(tx.audit,
			domain.AuditRow{
				Kind: domain.EventRunCompleted, EntityID: "w1", DossierID: &d.ID, At: end,
				Detail: domain.EventDetail{
					ArtifactHashes: []domain.Hash{manifestHash},
					Changes:        []domain.FieldChange{{Field: RepoDeliveriesField, After: rawManifest}},
				},
			},
			domain.AuditRow{
				Kind: domain.EventRunLeased, EntityID: "m1", DossierID: &d.ID, At: end.Add(time.Second),
				Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{manifestHash}},
			},
		)
		// Repo 1 landed, repo 2 conflicted.
		tx.sideEffects = append(tx.sideEffects,
			domain.SideEffect{OpID: "se-a", DossierID: d.ID, RunID: "m1", IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "repo-1:refs/heads/main", State: domain.SideEffectCommitted, UpdatedAt: end.Add(time.Second)},
			domain.SideEffect{OpID: "se-b", DossierID: d.ID, RunID: "m1", IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "repo-2:refs/heads/main", State: domain.SideEffectFenceRejected, UpdatedAt: end.Add(2 * time.Second)},
		)
		// Even if the item is revised to keep only repo-2, delivery m1's manifest had both repos.
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-2"}}
		tx.dossiers[d.ID] = d
		enqPartial, err := New(&seqIDs{prefix: "mp"}).Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromRework, Pools: []domain.PoolSnapshot{pool}, Now: end.Add(3 * time.Second)})
		if err != nil || !enqPartial.Queued {
			t.Fatalf("partial Enqueue = %+v, %v", enqPartial, err)
		}
		if enqPartial.Run.ResumeRunID != "w1" || enqPartial.Run.ResumeNodeID != node.ID {
			t.Fatalf("after partial landing got %+v, want predecessor w1 kept", enqPartial.Run)
		}

		// Now repo 2 also lands for the same manifest: next round gets a fresh worktree.
		tx.sideEffects[1].State = domain.SideEffectCommitted
		tx.sideEffects[1].UpdatedAt = end.Add(4 * time.Second)
		tx.runs[enqPartial.Run.ID] = domain.Run{
			ID: enqPartial.Run.ID, DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, Runtime: pool.Runtime,
			IntentRev: d.Intent.Rev, StartedAt: end.Add(3 * time.Second), EndedAt: new(end.Add(4 * time.Second)), Outcome: &done,
		}
		enqFull, err := New(&seqIDs{prefix: "mf"}).Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled, Pools: []domain.PoolSnapshot{pool}, Now: end.Add(5 * time.Second)})
		if err != nil || !enqFull.Queued {
			t.Fatalf("full Enqueue = %+v, %v", enqFull, err)
		}
		if enqFull.Run.ResumeRunID != "" || enqFull.Run.ResumeNodeID != "" || enqFull.Run.SessionID != "" {
			t.Fatalf("after full landing got %+v, want fresh worktree", enqFull.Run)
		}
	})
}
