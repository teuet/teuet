package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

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
		run.LeaseEpoch, run.LeaseExpiresAt, run.StartedAt = 1, &expires, now
		tx.runs[run.ID] = run

		results, err := s.HeartbeatExpiry(ctx, tx, pools, expires)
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
		run.LeaseEpoch, run.LeaseExpiresAt, run.StartedAt = 1, &expires, now
		tx.runs[run.ID] = run

		results, err := s.HeartbeatExpiry(ctx, tx, pools, expires)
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

// TestEnqueueAppliesLeaseEligibility: enqueue pins a run to an arm with the same eligibility a
// lease applies (tag suitability, tier floor, quota circuit with in-flight runs), so the
// queued arm is exactly the one Pull leases. pool-a's only unit is already leased and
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
	tx.runs["run-busy"] = domain.Run{ID: "run-busy", Role: domain.RunWorker, Runtime: "codex", PoolID: poolA.ID, NodeID: node.ID, LeaseEpoch: 1, StartedAt: now}

	sched := New(&seqIDs{})
	res, err := sched.Enqueue(context.Background(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if !res.Queued || res.Run.PoolID != poolB.ID || modelName(res.Run.Model) != "claude-mid" {
		t.Fatalf("enqueue pinned an arm a lease rejects: queued=%v cause=%q run=%+v", res.Queued, res.Cause, res.Run)
	}
	lease, err := sched.Pull(context.Background(), tx, PullRequest{NodeID: node.ID, Now: now})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if !lease.Leased || lease.Run.ID != res.Run.ID || lease.Run.PoolID != poolB.ID || modelName(lease.Run.Model) != "claude-mid" {
		t.Fatalf("lease did not take the queued arm: %+v", lease.Run)
	}
}

func TestCoordinatorRunsAreNotStarved(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	seedItem := func(tx *fakeTx, base domain.Dossier, id, krID, owner string, at time.Time) domain.Run {
		d := base
		d.ID = domain.ID(id)
		d.KRID = domain.ID(krID)
		d.Owner = domain.ID(owner)
		tx.dossiers[d.ID] = d
		r := domain.Run{
			ID:        domain.ID("run-" + id),
			DossierID: &d.ID,
			Role:      domain.RunWorker,
			IntentRev: d.Intent.Rev,
			StartedAt: at,
		}
		tx.runs[r.ID] = r
		return r
	}

	seedFixture := func() (*fakeTx, domain.Dossier, domain.Node) {
		tx, d, node, _ := seedBasicFixture(now)
		node.AcceptFrom = []domain.ID{"alice", "bob"}
		node.QuotaSharing = domain.QuotaTeamPool
		tx.nodes[node.ID] = node
		return tx, d, node
	}

	t.Run("coordinator run is leased on the next pull even while item runs keep arriving", func(t *testing.T) {
		tx, d, node := seedFixture()
		s := New(&seqIDs{prefix: "starve"})

		w1 := seedItem(tx, d, "dos-a", "kr-1", "alice", now)
		seedItem(tx, d, "dos-b", "kr-1", "alice", now.Add(time.Second))

		first, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(2 * time.Second)})
		if err != nil {
			t.Fatalf("first Pull: %v", err)
		}
		if !first.Leased || first.Run.ID != w1.ID {
			t.Fatalf("first Pull = %+v, want %s", first.Run, w1.ID)
		}

		// Refill the queue with another item run and enqueue a coordinator run after it.
		seedItem(tx, d, "dos-c", "kr-1", "bob", now.Add(3*time.Second))
		coordRun := domain.Run{
			ID:        "run-coord-1",
			Role:      domain.RunCoordinator,
			ShardKey:  "KR:kr-1",
			StartedAt: now.Add(4 * time.Second),
		}
		tx.runs[coordRun.ID] = coordRun

		next, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(5 * time.Second)})
		if err != nil {
			t.Fatalf("next Pull: %v", err)
		}
		if !next.Leased || next.Run.ID != coordRun.ID {
			t.Fatalf("next Pull = %+v, want coordinator run %s", next.Run, coordRun.ID)
		}
	})

	t.Run("higher objective priority wins over lower-priority coordinator run", func(t *testing.T) {
		tx, d, node := seedFixture()
		s := New(&seqIDs{prefix: "prio"})

		human := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
		tx.objectives["obj-0"] = domain.Objective{ID: "obj-0", Title: "Urgent", Priority: 0, CreatedBy: human, CreatedAt: now}
		tx.krs["kr-0"] = domain.KeyResult{ID: "kr-0", ObjectiveID: "obj-0", Title: "Top KR", CreatedBy: human, CreatedAt: now}

		highItem := seedItem(tx, d, "dos-high", "kr-0", "bob", now.Add(2*time.Second))
		coordRun := domain.Run{
			ID:        "run-coord-low",
			Role:      domain.RunCoordinator,
			ShardKey:  "KR:kr-1",
			StartedAt: now,
		}
		tx.runs[coordRun.ID] = coordRun
		seedItem(tx, d, "dos-low", "kr-1", "alice", now.Add(time.Second))

		first, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(3 * time.Second)})
		if err != nil {
			t.Fatalf("first Pull: %v", err)
		}
		if !first.Leased || first.Run.ID != highItem.ID {
			t.Fatalf("first Pull = %+v, want higher-priority item %s", first.Run, highItem.ID)
		}

		second, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(4 * time.Second)})
		if err != nil {
			t.Fatalf("second Pull: %v", err)
		}
		if !second.Leased || second.Run.ID != coordRun.ID {
			t.Fatalf("second Pull = %+v, want coordinator run %s", second.Run, coordRun.ID)
		}
	})

	t.Run("audit and proposal runs stay behind item work", func(t *testing.T) {
		tx, d, node := seedFixture()
		s := New(&seqIDs{prefix: "meta"})

		auditRun := domain.Run{
			ID:        "run-audit",
			Role:      domain.RunAuditor,
			ShardKey:  "KR:kr-1",
			StartedAt: now,
		}
		proposalRun := domain.Run{
			ID:        "run-proposal",
			Role:      domain.RunProposer,
			ShardKey:  "KR:kr-1",
			StartedAt: now.Add(time.Second),
		}
		tx.runs[auditRun.ID] = auditRun
		tx.runs[proposalRun.ID] = proposalRun
		itemRun := seedItem(tx, d, "dos-item", "kr-1", "alice", now.Add(2*time.Second))

		first, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(3 * time.Second)})
		if err != nil {
			t.Fatalf("first Pull: %v", err)
		}
		if !first.Leased || first.Run.ID != itemRun.ID {
			t.Fatalf("first Pull = %+v, want item run %s", first.Run, itemRun.ID)
		}

		second, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(4 * time.Second)})
		if err != nil {
			t.Fatalf("second Pull: %v", err)
		}
		if !second.Leased || second.Run.ID != auditRun.ID {
			t.Fatalf("second Pull = %+v, want audit run %s", second.Run, auditRun.ID)
		}

		third, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Now: now.Add(5 * time.Second)})
		if err != nil {
			t.Fatalf("third Pull: %v", err)
		}
		if !third.Leased || third.Run.ID != proposalRun.ID {
			t.Fatalf("third Pull = %+v, want proposal run %s", third.Run, proposalRun.ID)
		}
	})
}
