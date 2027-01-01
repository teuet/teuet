package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestRetiredNodeIsNeverQueuedFor(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	for _, role := range []domain.RunRole{domain.RunVerifier, domain.RunMerge, domain.RunWorker} {
		t.Run(string(role), func(t *testing.T) {
			tx, d, node, _ := seedBasicFixture(now)
			if role != domain.RunWorker {
				d.State = domain.DossierDelivered
				d = tx.smallDelivery(d, now)
				tx.dossiers[d.ID] = d
			}
			tx.beats = []domain.NodeHeartbeat{{NodeID: node.ID, LastSeenAt: now, Capacity: &domain.NodeCapacity{More: 1}}}
			tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventNodeRetired, EntityID: node.ID, At: now})
			result, err := New(&seqIDs{}).Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: role, Now: now})
			if err != nil || result.Queued {
				t.Fatalf("enqueue with only a retired node: queued=%v err=%v", result.Queued, err)
			}
			if role == domain.RunWorker {
				return
			}
			node.ID = "replacement"
			tx.nodes[node.ID] = node
			result, err = New(&seqIDs{}).Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: role, Now: now})
			if err != nil || !result.Queued {
				t.Fatalf("retired capacity hid the replacement: queued=%v err=%v", result.Queued, err)
			}
		})
	}
}

func TestReapIgnoresRetiredPool(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)
	s := New(&seqIDs{})
	result, err := s.Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
	if err != nil || !result.Queued {
		t.Fatalf("enqueue before retirement: queued=%v err=%v", result.Queued, err)
	}
	tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventNodeRetired, EntityID: node.ID, At: now})
	stuck, err := s.ReapUnleasableQueuedRuns(t.Context(), tx, nil, now)
	if err != nil || len(stuck) != 0 {
		t.Fatalf("no remaining pool: stuck=%v err=%v", stuck, err)
	}
	node.ID, node.Repos = "other", []domain.ID{"repo-2"}
	tx.nodes[node.ID] = node
	pool.ID, pool.NodeID, pool.AllowedRepos = "pool-b", node.ID, node.Repos
	tx.pools[pool.ID] = pool
	stuck, err = s.ReapUnleasableQueuedRuns(t.Context(), tx, nil, now)
	if err != nil || len(stuck) != 1 || stuck[0].Run.ID != result.Run.ID {
		t.Fatalf("only an incompatible pool remains: stuck=%v err=%v", stuck, err)
	}
}

// sessionlessAttempts builds n synthetic prior attempts carrying the sessionless-worker-
// failure marker, as HeartbeatExpiry would have recorded them one lease loss at a time.
func sessionlessAttempts(n int) []domain.Attempt {
	fc := domain.FailureEnvironment
	out := make([]domain.Attempt, n)
	for i := range out {
		out[i] = domain.Attempt{
			AttemptNo:         i + 1,
			FailureClass:      &fc,
			LearnedHypothesis: sessionlessWorkerFailureHypothesis,
		}
	}
	return out
}

// TestSessionlessWorkerFailuresBackOffAndPark reproduces a live incident
// (2026-12-16: ~270 worker runs over 9 hours, re-leased about every 2 minutes, each
// ending failed or lease_lost with no session and no token usage ever recorded) and
// proves the fix: none of these attempts count against merge/rework budgets, a retry
// backs off exponentially (capped at 30 minutes) once it is clearly repeating, and the
// 5th consecutive sessionless worker failure parks the dossier with an environment
// reason (through the existing environment backoff/alert path) instead of leasing yet
// another doomed worker (SPEC §4.5-§4.6, §8.4).
func TestSessionlessWorkerFailuresBackOffAndPark(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 13, 42, 0, 0, time.UTC)

	t.Run("backoff is free through the existing breaker's window, then doubles, capped at 30m", func(t *testing.T) {
		cases := []struct {
			n    int
			want time.Duration
		}{
			{0, 0}, {1, 0}, {2, 0},
			{3, 2 * time.Minute},
			{4, 4 * time.Minute},
			{5, 8 * time.Minute},
			{6, 16 * time.Minute},
			{7, 30 * time.Minute},
			{20, 30 * time.Minute},
		}
		for _, tc := range cases {
			if got := sessionlessBackoff(tc.n); got != tc.want {
				t.Fatalf("sessionlessBackoff(%d) = %s, want %s", tc.n, got, tc.want)
			}
		}
	})

	t.Run("first sessionless lease loss retries immediately and never counts against budget", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		pools := []domain.PoolSnapshot{pool}
		s := New(&seqIDs{prefix: "slw1"})

		run := domain.Run{ID: "w-1", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, PoolID: pool.ID, IntentRev: d.Intent.Rev}
		expires := now.Add(2 * time.Minute)
		run.LeaseEpoch, run.LeaseExpiresAt, run.QueuedAt = 1, &expires, now
		tx.runs[run.ID] = run

		results, err := s.HeartbeatExpiry(ctx, tx, pools, expires, nil)
		if err != nil {
			t.Fatalf("HeartbeatExpiry error: %v", err)
		}
		if len(results) != 1 {
			t.Fatalf("results = %+v, want exactly one", results)
		}
		res := results[0]
		if res.Attempt.FailureClass == nil || *res.Attempt.FailureClass != domain.FailureEnvironment {
			t.Fatalf("FailureClass = %v, want environment", res.Attempt.FailureClass)
		}
		if res.Attempt.CountsAgainstBudget {
			t.Fatalf("sessionless failure must not count against merge/rework budgets")
		}
		if res.Attempt.LearnedHypothesis != sessionlessWorkerFailureHypothesis {
			t.Fatalf("LearnedHypothesis = %q, want the sessionless marker", res.Attempt.LearnedHypothesis)
		}
		if res.LeaseLossStop != "" {
			t.Fatalf("parked on the very first failure: %q", res.LeaseLossStop)
		}
		if res.RequeuedRun == nil {
			t.Fatalf("expected an immediate requeue on the first sessionless failure")
		}
	})

	t.Run("a repeating sessionless retry holds until its backoff elapses", func(t *testing.T) {
		tx, d, _, pool := seedBasicFixture(now)
		pools := []domain.PoolSnapshot{pool}
		s := New(&seqIDs{prefix: "slw2"})

		// Three prior sessionless failures (still inside the existing breaker's own
		// reroute window, SPEC §4.5) whose last run ended at `now`.
		d.Attempts = sessionlessAttempts(3)
		d.Attempts[2].RunIDs = []domain.ID{"w-3"}
		tx.dossiers[d.ID] = d
		failed := domain.RunFailed
		tx.runs["w-3"] = domain.Run{ID: "w-3", DossierID: &d.ID, Role: domain.RunWorker, EndedAt: &now, Outcome: &failed}

		tooSoon, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Pools: pools, Now: now.Add(90 * time.Second)})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if tooSoon.Queued {
			t.Fatalf("retried before its exponential backoff (2m after the 3rd) elapsed")
		}

		later := now.Add(2*time.Minute + time.Second)
		retried, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Pools: pools, Now: later})
		if err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}
		if !retried.Queued {
			t.Fatalf("retry = %+v, want queued once the backoff elapsed", retried)
		}
	})

	t.Run("5th consecutive sessionless failure parks the dossier through the environment path", func(t *testing.T) {
		tx, d, node, pool := seedBasicFixture(now)
		pools := []domain.PoolSnapshot{pool}
		s := New(&seqIDs{prefix: "slw3"})

		// Four prior consecutive sessionless failures already recorded.
		d.Attempts = sessionlessAttempts(4)
		tx.dossiers[d.ID] = d

		run := domain.Run{ID: "w-5", DossierID: &d.ID, Role: domain.RunWorker, NodeID: node.ID, PoolID: pool.ID, IntentRev: d.Intent.Rev}
		expires := now.Add(2 * time.Minute)
		run.LeaseEpoch, run.LeaseExpiresAt, run.QueuedAt = 1, &expires, now
		tx.runs[run.ID] = run

		results, err := s.HeartbeatExpiry(ctx, tx, pools, expires, nil)
		if err != nil {
			t.Fatalf("HeartbeatExpiry error: %v", err)
		}
		if len(results) != 1 {
			t.Fatalf("results = %+v, want exactly one", results)
		}
		res := results[0]
		if res.Attempt.CountsAgainstBudget {
			t.Fatalf("sessionless failure must not count against merge/rework budgets")
		}
		if res.RequeuedRun != nil {
			t.Fatalf("a parked dossier must not re-enqueue, got %+v", res.RequeuedRun)
		}
		if res.LeaseLossStop == "" {
			t.Fatalf("5th consecutive sessionless failure must park the dossier")
		}
	})
}

// TestEnqueueAppliesLeaseEligibility: enqueue applies the same eligibility as a lease (tag
// suitability, tier floor, quota circuit with in-flight runs). pool-a's only unit is already leased and
// pool-b's "rebase"-tagged model does not suit code work: only pool-b's generalist qualifies.
func TestEnqueueAppliesLeaseEligibility(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	tx, d, node, poolA := seedBasicFixture(now)
	d.Tags = []string{"code"}
	tx.dossiers[d.ID] = d
	poolA.Models, poolA.RemainingUnits = []string{"codex-mid"}, intReading(1)
	tx.pools[poolA.ID] = poolA
	poolB := poolA
	poolB.ID, poolB.Runtime, poolB.Models = "pool-b", "claude", nil
	poolB.ModelCapabilities = []domain.ModelCapability{
		{Name: "claude-rebase", Tier: domain.TierMid, Tags: []string{"rebase"}},
		{Name: "claude-mid", Tier: domain.TierMid},
	}
	tx.pools[poolB.ID] = poolB
	tx.runs["run-busy"] = domain.Run{ID: "run-busy", Role: domain.RunWorker, Runtime: "codex", PoolID: poolA.ID, NodeID: node.ID, LeaseEpoch: 1, QueuedAt: now}

	sched := New(&seqIDs{})
	res, err := enqueueRouted(t, sched, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if !res.Queued || res.Run.PoolID != poolB.ID || modelName(res.Run.Model) != "claude-mid" {
		t.Fatalf("enqueue counts an arm a lease rejects: queued=%v cause=%q run=%+v", res.Queued, res.Cause, res.Run)
	}
	lease, err := sched.Pull(context.Background(), tx, PullRequest{NodeID: node.ID, Now: now})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if !lease.Leased || lease.Run.ID != res.Run.ID || lease.Run.PoolID != poolB.ID || modelName(lease.Run.Model) != "claude-mid" {
		t.Fatalf("lease did not take the eligible arm: %+v", lease.Run)
	}
}
