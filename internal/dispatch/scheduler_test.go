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

func TestItemPriorityOrdersQueuedRuns(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)

	intPtr := func(v int) *int { return &v }

	seedItem := func(tx *fakeTx, base domain.Dossier, id, krID, owner string, prio *int, at time.Time) domain.Run {
		d := base
		d.ID = domain.ID(id)
		d.KRID = domain.ID(krID)
		d.Owner = domain.ID(owner)
		d.Priority = prio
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

	pullNext := func(t *testing.T, s Scheduler, tx *fakeTx, nodeID domain.ID, at time.Time) domain.Run {
		t.Helper()
		res, err := s.Pull(ctx, tx, PullRequest{NodeID: nodeID, Now: at})
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
		if !res.Leased || res.Run == nil {
			t.Fatalf("Pull did not lease: %+v", res)
		}
		return *res.Run
	}

	t.Run("two items of one objective in both directions", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			prioA   int
			prioB   int
			want1st domain.ID
			want2nd domain.ID
		}{
			{name: "a lower number than b", prioA: 1, prioB: 2, want1st: "dos-a", want2nd: "dos-b"},
			{name: "b lower number than a", prioA: 2, prioB: 1, want1st: "dos-b", want2nd: "dos-a"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tx, d, node := seedFixture()
				s := New(&seqIDs{prefix: "dir"})
				seedItem(tx, d, "dos-a", "kr-1", "alice", intPtr(tc.prioA), now)
				seedItem(tx, d, "dos-b", "kr-1", "bob", intPtr(tc.prioB), now.Add(time.Second))

				first := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
				second := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
				if *first.DossierID != tc.want1st || *second.DossierID != tc.want2nd {
					t.Fatalf("pull order = [%s, %s], want [%s, %s]", *first.DossierID, *second.DossierID, tc.want1st, tc.want2nd)
				}
			})
		}
	})

	t.Run("item without priority comes after items that have one", func(t *testing.T) {
		tx, d, node := seedFixture()
		s := New(&seqIDs{prefix: "unset"})
		seedItem(tx, d, "dos-a", "kr-1", "alice", nil, now)
		seedItem(tx, d, "dos-b", "kr-1", "bob", intPtr(5), now.Add(time.Second))

		first := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
		second := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
		if *first.DossierID != "dos-b" || *second.DossierID != "dos-a" {
			t.Fatalf("pull order = [%s, %s], want [dos-b, dos-a]", *first.DossierID, *second.DossierID)
		}
	})

	t.Run("objective boundary is never crossed by item priority", func(t *testing.T) {
		tx, d, node := seedFixture()
		s := New(&seqIDs{prefix: "obj"})
		human := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
		tx.objectives["obj-1"] = domain.Objective{ID: "obj-1", Title: "Higher", Priority: 1, CreatedBy: human, CreatedAt: now}
		tx.objectives["obj-2"] = domain.Objective{ID: "obj-2", Title: "Lower", Priority: 2, CreatedBy: human, CreatedAt: now}
		tx.krs["kr-2"] = domain.KeyResult{ID: "kr-2", ObjectiveID: "obj-2", Title: "Lower KR", CreatedBy: human, CreatedAt: now}

		seedItem(tx, d, "dos-high", "kr-1", "alice", nil, now.Add(time.Second))
		seedItem(tx, d, "dos-low", "kr-2", "bob", intPtr(0), now)

		first := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
		second := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
		if *first.DossierID != "dos-high" || *second.DossierID != "dos-low" {
			t.Fatalf("pull order = [%s, %s], want [dos-high, dos-low]", *first.DossierID, *second.DossierID)
		}
	})

	t.Run("priority change while queued affects next pull and not running work", func(t *testing.T) {
		tx, d, node := seedFixture()
		s := New(&seqIDs{prefix: "chg"})
		running := seedItem(tx, d, "dos-running", "kr-1", "alice", intPtr(0), now)
		seedItem(tx, d, "dos-a", "kr-1", "alice", intPtr(1), now.Add(time.Second))
		seedItem(tx, d, "dos-b", "kr-1", "bob", intPtr(2), now.Add(2*time.Second))

		leasedRunning := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
		if leasedRunning.ID != running.ID {
			t.Fatalf("first Pull = %s, want %s", leasedRunning.ID, running.ID)
		}

		// Lower dos-b's priority number below dos-a while both are queued.
		updated := tx.dossiers["dos-b"]
		updated.Priority = intPtr(0)
		tx.dossiers["dos-b"] = updated

		// Running work is untouched; next pull sees the updated priority.
		if tx.runs[running.ID].EndedAt != nil {
			t.Fatalf("running run %s was unexpectedly ended", running.ID)
		}
		next := pullNext(t, s, tx, node.ID, now.Add(4*time.Second))
		last := pullNext(t, s, tx, node.ID, now.Add(5*time.Second))
		if *next.DossierID != "dos-b" || *last.DossierID != "dos-a" {
			t.Fatalf("pull order after change = [%s, %s], want [dos-b, dos-a]", *next.DossierID, *last.DossierID)
		}
	})

	t.Run("coordinator run still comes first", func(t *testing.T) {
		tx, d, node := seedFixture()
		s := New(&seqIDs{prefix: "coord"})
		seedItem(tx, d, "dos-a", "kr-1", "alice", intPtr(0), now)
		coordRun := domain.Run{
			ID:        "run-coord-1",
			Role:      domain.RunCoordinator,
			ShardKey:  "KR:kr-1",
			StartedAt: now.Add(time.Second),
		}
		tx.runs[coordRun.ID] = coordRun

		first := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
		second := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
		if first.ID != coordRun.ID || *second.DossierID != "dos-a" {
			t.Fatalf("pull order = [%s, %s], want [%s, dos-a]", first.ID, *second.DossierID, coordRun.ID)
		}
	})
}

func TestStartedItemsFinishFirst(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	intPtr := func(v int) *int { return &v }
	pullNext := func(t *testing.T, s Scheduler, tx *fakeTx, nodeID domain.ID, at time.Time) domain.Run {
		t.Helper()
		res, err := s.Pull(ctx, tx, PullRequest{NodeID: nodeID, Now: at})
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
		if !res.Leased || res.Run == nil {
			t.Fatalf("Pull did not lease: %+v", res)
		}
		return *res.Run
	}
	seedFixture := func() (*fakeTx, domain.Dossier, domain.Node) {
		tx, d, node, _ := seedBasicFixture(now)
		node.AcceptFrom = []domain.ID{"alice", "bob"}
		node.QuotaSharing = domain.QuotaTeamPool
		tx.nodes[node.ID] = node
		return tx, d, node
	}
	seedDossier := func(tx *fakeTx, base domain.Dossier, id, owner string, state domain.DossierState, prio *int) domain.Dossier {
		d := base
		d.ID = domain.ID(id)
		d.Owner = domain.ID(owner)
		d.State = state
		d.Priority = prio
		if state == domain.DossierDelivered {
			sha := hashHex("del-" + id)
			tx.artifacts[sha] = domain.Artifact{
				SHA256: sha,
				Type:   domain.ArtifactCommit,
			}
			d.Delivery = &domain.Delivery{
				ArtifactSHA256: sha,
				IntentRev:      d.Intent.Rev,
				DeliveredAt:    now,
			}
		}
		tx.dossiers[d.ID] = d
		return d
	}

	t.Run("continuing work before first worker run and shadow run behind both", func(t *testing.T) {
		tx, base, node := seedFixture()
		s := New(&seqIDs{prefix: "rank"})

		// Lowest item ID has a shadow run (rank 2) and an unleased first worker run? No,
		// give dos-a a shadow run, dos-b a first worker run (and an earlier shadow run that
		// must not count as starting the item), and dos-c a continuing worker run after an
		// earlier leased worker run (even with an older intent revision).
		dosA := seedDossier(tx, base, "dos-a", "alice", domain.DossierOpen, nil)
		dosB := seedDossier(tx, base, "dos-b", "bob", domain.DossierOpen, nil)
		dosC := seedDossier(tx, base, "dos-c", "alice", domain.DossierRunning, nil)
		dosC.Intent.Rev = 2
		tx.dossiers[dosC.ID] = dosC
		dosD := seedDossier(tx, base, "dos-d", "bob", domain.DossierDelivered, nil)
		dosE := seedDossier(tx, base, "dos-e", "alice", domain.DossierDelivered, nil)

		ended := now.Add(-time.Minute)
		failed := domain.RunFailed
		succeeded := domain.RunSucceeded
		propID := domain.ID("prop-1")
		tx.proposals[propID] = domain.Proposal{
			ID:        propID,
			State:     domain.ProposalShadowing,
			ExpiresAt: now.Add(time.Hour),
		}

		// Earlier shadow run on dos-b does not count as started.
		tx.runs["run-b-shadow-prev"] = domain.Run{
			ID: "run-b-shadow-prev", DossierID: &dosB.ID, Role: domain.RunWorker,
			IntentRev: 1, LeaseEpoch: 1, StartedAt: now.Add(-2 * time.Minute),
			EndedAt: &ended, Outcome: &succeeded, ShadowProposalID: &propID,
		}
		// Earlier leased worker run on dos-c (rev 1) makes dos-c's rev-2 worker run continuing work.
		tx.runs["run-c-prev"] = domain.Run{
			ID: "run-c-prev", DossierID: &dosC.ID, Role: domain.RunWorker,
			IntentRev: 1, LeaseEpoch: 1, StartedAt: now.Add(-2 * time.Minute),
			EndedAt: &ended, Outcome: &failed,
		}

		tx.runs["run-a-shadow"] = domain.Run{
			ID: "run-a-shadow", DossierID: &dosA.ID, Role: domain.RunWorker,
			IntentRev: 1, StartedAt: now, ShadowProposalID: &propID,
		}
		tx.runs["run-b-first"] = domain.Run{
			ID: "run-b-first", DossierID: &dosB.ID, Role: domain.RunWorker,
			IntentRev: 1, StartedAt: now.Add(time.Second),
		}
		tx.runs["run-c-cont"] = domain.Run{
			ID: "run-c-cont", DossierID: &dosC.ID, Role: domain.RunWorker,
			IntentRev: 2, StartedAt: now.Add(2 * time.Second),
		}
		tx.runs["run-d-rev"] = domain.Run{
			ID: "run-d-rev", DossierID: &dosD.ID, Role: domain.RunReviewer,
			IntentRev: 1, StartedAt: now.Add(3 * time.Second),
		}
		tx.runs["run-e-audit"] = domain.Run{
			ID: "run-e-audit", DossierID: &dosE.ID, Role: domain.RunAuditor,
			IntentRev: 1, StartedAt: now.Add(4 * time.Second),
		}
		tx.runs["run-f-audit-global"] = domain.Run{
			ID: "run-f-audit-global", Role: domain.RunAuditor,
			StartedAt: now.Add(5 * time.Second),
		}

		got1 := pullNext(t, s, tx, node.ID, now.Add(6*time.Second))
		got2 := pullNext(t, s, tx, node.ID, now.Add(7*time.Second))
		got3 := pullNext(t, s, tx, node.ID, now.Add(8*time.Second))
		got4 := pullNext(t, s, tx, node.ID, now.Add(9*time.Second))
		got5 := pullNext(t, s, tx, node.ID, now.Add(10*time.Second))
		got6 := pullNext(t, s, tx, node.ID, now.Add(11*time.Second))
		order := []domain.ID{got1.ID, got2.ID, got3.ID, got4.ID, got5.ID, got6.ID}
		want := []domain.ID{"run-c-cont", "run-d-rev", "run-e-audit", "run-b-first", "run-a-shadow", "run-f-audit-global"}
		for i := range want {
			if order[i] != want[i] {
				t.Fatalf("pull order = %v, want %v", order, want)
			}
		}
	})

	t.Run("item priority still wins over rank", func(t *testing.T) {
		tx, base, node := seedFixture()
		s := New(&seqIDs{prefix: "prio"})

		dosA := seedDossier(tx, base, "dos-a", "alice", domain.DossierOpen, intPtr(1))
		dosB := seedDossier(tx, base, "dos-b", "bob", domain.DossierRunning, intPtr(2))

		ended := now.Add(-time.Minute)
		failed := domain.RunFailed
		tx.runs["run-b-prev"] = domain.Run{
			ID: "run-b-prev", DossierID: &dosB.ID, Role: domain.RunWorker,
			IntentRev: 1, LeaseEpoch: 1, StartedAt: now.Add(-2 * time.Minute),
			EndedAt: &ended, Outcome: &failed,
		}
		tx.runs["run-a-first"] = domain.Run{
			ID: "run-a-first", DossierID: &dosA.ID, Role: domain.RunWorker,
			IntentRev: 1, StartedAt: now,
		}
		tx.runs["run-b-cont"] = domain.Run{
			ID: "run-b-cont", DossierID: &dosB.ID, Role: domain.RunWorker,
			IntentRev: 1, StartedAt: now.Add(time.Second),
		}

		first := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
		second := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
		if first.ID != "run-a-first" || second.ID != "run-b-cont" {
			t.Fatalf("pull order = [%s, %s], want [run-a-first, run-b-cont]", first.ID, second.ID)
		}
	})
}

func TestOldRunsAreServedWhileNewOnesArrive(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 16, 10, 0, 0, time.UTC)

	intPtr := func(v int) *int { return &v }
	pullNext := func(t *testing.T, s Scheduler, tx *fakeTx, nodeID domain.ID, at time.Time) domain.Run {
		t.Helper()
		res, err := s.Pull(ctx, tx, PullRequest{NodeID: nodeID, Now: at})
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
		if !res.Leased || res.Run == nil {
			t.Fatalf("Pull did not lease: %+v", res)
		}
		return *res.Run
	}
	seedFixture := func() (*fakeTx, domain.Dossier, domain.Node) {
		tx, d, node, _ := seedBasicFixture(now)
		node.AcceptFrom = []domain.ID{"alice", "bob"}
		node.QuotaSharing = domain.QuotaTeamPool
		tx.nodes[node.ID] = node
		return tx, d, node
	}
	seedDelivered := func(tx *fakeTx, base domain.Dossier, id, owner string, prio *int) domain.Dossier {
		d := base
		d.ID = domain.ID(id)
		d.Owner = domain.ID(owner)
		d.State = domain.DossierDelivered
		d.Priority = prio
		sha := hashHex("del-" + id)
		tx.artifacts[sha] = domain.Artifact{
			SHA256: sha,
			Type:   domain.ArtifactCommit,
		}
		d.Delivery = &domain.Delivery{
			ArtifactSHA256: sha,
			IntentRev:      d.Intent.Rev,
			DeliveredAt:    now,
		}
		tx.dossiers[d.ID] = d
		return d
	}

	t.Run("old late-ID review is served before newer early-ID reviews", func(t *testing.T) {
		tx, base, node := seedFixture()
		s := New(&seqIDs{prefix: "fair"})

		dosZ := seedDelivered(tx, base, "dos-z", "alice", nil)
		tx.runs["run-old"] = domain.Run{
			ID: "run-old", DossierID: &dosZ.ID, Role: domain.RunReviewer,
			IntentRev: 1, StartedAt: now,
		}

		dosA := seedDelivered(tx, base, "dos-a", "bob", nil)
		tx.runs["run-new-1"] = domain.Run{
			ID: "run-new-1", DossierID: &dosA.ID, Role: domain.RunReviewer,
			IntentRev: 1, StartedAt: now.Add(time.Second),
		}
		got1 := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
		if got1.ID != "run-old" {
			t.Fatalf("first Pull = %s, want run-old", got1.ID)
		}

		dosB := seedDelivered(tx, base, "dos-b", "alice", nil)
		tx.runs["run-new-2"] = domain.Run{
			ID: "run-new-2", DossierID: &dosB.ID, Role: domain.RunReviewer,
			IntentRev: 1, StartedAt: now.Add(3 * time.Second),
		}
		got2 := pullNext(t, s, tx, node.ID, now.Add(4*time.Second))
		got3 := pullNext(t, s, tx, node.ID, now.Add(5*time.Second))
		if got2.ID != "run-new-1" || got3.ID != "run-new-2" {
			t.Fatalf("next Pulls = [%s, %s], want [run-new-1, run-new-2]", got2.ID, got3.ID)
		}
	})

	t.Run("rank wins over older queue time", func(t *testing.T) {
		tx, base, node := seedFixture()
		s := New(&seqIDs{prefix: "rank-fair"})

		dosA := base
		dosA.ID = "dos-a"
		dosA.Owner = "alice"
		tx.dossiers[dosA.ID] = dosA
		dosZ := seedDelivered(tx, base, "dos-z", "bob", nil)

		tx.runs["run-first"] = domain.Run{
			ID: "run-first", DossierID: &dosA.ID, Role: domain.RunWorker,
			IntentRev: 1, StartedAt: now,
		}
		tx.runs["run-rev"] = domain.Run{
			ID: "run-rev", DossierID: &dosZ.ID, Role: domain.RunReviewer,
			IntentRev: 1, StartedAt: now.Add(time.Second),
		}

		first := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
		second := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
		if first.ID != "run-rev" || second.ID != "run-first" {
			t.Fatalf("pull order = [%s, %s], want [run-rev, run-first]", first.ID, second.ID)
		}
	})

	t.Run("item priority wins over older queue time", func(t *testing.T) {
		tx, base, node := seedFixture()
		s := New(&seqIDs{prefix: "prio-fair"})

		dosA := seedDelivered(tx, base, "dos-a", "alice", intPtr(2))
		dosZ := seedDelivered(tx, base, "dos-z", "bob", intPtr(1))

		tx.runs["run-low-prio"] = domain.Run{
			ID: "run-low-prio", DossierID: &dosA.ID, Role: domain.RunReviewer,
			IntentRev: 1, StartedAt: now,
		}
		tx.runs["run-high-prio"] = domain.Run{
			ID: "run-high-prio", DossierID: &dosZ.ID, Role: domain.RunReviewer,
			IntentRev: 1, StartedAt: now.Add(time.Second),
		}

		first := pullNext(t, s, tx, node.ID, now.Add(2*time.Second))
		second := pullNext(t, s, tx, node.ID, now.Add(3*time.Second))
		if first.ID != "run-high-prio" || second.ID != "run-low-prio" {
			t.Fatalf("pull order = [%s, %s], want [run-high-prio, run-low-prio]", first.ID, second.ID)
		}
	})
}
