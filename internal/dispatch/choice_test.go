package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// choiceFleet has two nodes: alice serves codex at cost 1, bob serves claude at cost 5.
type choiceFleet struct {
	t   *testing.T
	tx  *fakeTx
	s   Scheduler
	d   domain.Dossier
	now time.Time
}

func newChoiceFleet(t *testing.T) *choiceFleet {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)
	tx.nodes, tx.pools = map[domain.ID]domain.Node{}, map[domain.ID]domain.PoolSnapshot{}
	for _, n := range []struct {
		id      domain.ID
		runtime string
		cost    float64
	}{{"alice", "codex", 1}, {"bob", "claude", 5}} {
		node.ID, node.Runtimes = n.id, []string{n.runtime}
		tx.nodes[n.id] = node
		pool.ID, pool.NodeID, pool.Runtime = "pool-"+n.id, n.id, n.runtime
		pool.Models = []string{n.runtime + "-mid"}
		pool.ModelCapabilities = []domain.ModelCapability{{Name: n.runtime + "-mid", Tier: domain.TierMid, Cost: new(n.cost)}}
		pool.RemainingUnits = intReading(100)
		tx.pools[pool.ID] = pool
	}
	return &choiceFleet{t: t, tx: tx, s: New(&seqIDs{prefix: "choice"}), d: d, now: now}
}

func (f *choiceFleet) pool(id domain.ID, change func(*domain.PoolSnapshot)) {
	p := f.tx.pools[id]
	change(&p)
	f.tx.pools[id] = p
}

// queue adds another item and its queued run.
func (f *choiceFleet) queue(id domain.ID, change ...func(*domain.Dossier, *domain.Run)) {
	d := f.d
	d.ID = "item-" + id
	run := domain.Run{ID: id, DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev, StartedAt: f.now}
	for _, c := range change {
		c(&d, &run)
	}
	f.tx.dossiers[d.ID], f.tx.runs[id] = d, run
}

// review queues a review of work that codex did.
func (f *choiceFleet) review(id domain.ID) {
	f.queue(id, func(d *domain.Dossier, run *domain.Run) {
		sha := hashHex(string(id))
		d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: sha, IntentRev: d.Intent.Rev, DeliveredAt: f.now}
		f.tx.artifacts[sha] = domain.Artifact{SHA256: sha, Type: domain.ArtifactCommit}
		run.Role = domain.RunReviewer
		f.ended("work-"+id, d.ID, "alice", "codex")
	})
}

func (f *choiceFleet) ended(id, item, node domain.ID, runtime string) {
	outcome := domain.RunSucceeded
	f.tx.runs[id] = domain.Run{ID: id, DossierID: &item, Role: domain.RunWorker, IntentRev: f.d.Intent.Rev, Runtime: runtime,
		NodeID: node, PoolID: "pool-" + node, LeaseEpoch: 1, StartedAt: f.now.Add(-time.Hour), EndedAt: new(f.now), Outcome: &outcome}
}

func (f *choiceFleet) pull(node domain.ID, after time.Duration, idle ...domain.ID) *domain.Run {
	f.t.Helper()
	room := map[domain.ID]bool{}
	for _, id := range idle {
		room[id] = true
	}
	res, err := f.s.Pull(context.Background(), f.tx, PullRequest{NodeID: node, Now: f.now.Add(after), Idle: room})
	if err != nil {
		f.t.Fatalf("pull by %s: %v", node, err)
	}
	return res.Run
}

func (f *choiceFleet) waits(node domain.ID, after time.Duration, idle ...domain.ID) {
	f.t.Helper()
	if run := f.pull(node, after, idle...); run != nil {
		f.t.Fatalf("%s got %s on %s after %s, want it to wait", node, run.ID, run.PoolID, after)
	}
}

func (f *choiceFleet) leases(node, want domain.ID, after time.Duration, idle ...domain.ID) *domain.Run {
	f.t.Helper()
	run := f.pull(node, after, idle...)
	if run == nil || run.ID != want {
		f.t.Fatalf("%s got %+v after %s, want %s", node, run, after, want)
	}
	if run.NodeID != node || !isDeterministicRole(run.Role) && run.PoolID != "pool-"+node {
		f.t.Fatalf("%s was leased on %s/%s", want, run.NodeID, run.PoolID)
	}
	return run
}

// closeQuota closes a pool for its quota, as the kernel records it.
func (f *choiceFleet) closeQuota(id domain.ID, opened, resets time.Duration) {
	f.pool(id, func(p *domain.PoolSnapshot) {
		at := f.now.Add(resets)
		p.Circuit, p.ProbeOK, p.ResetsAt, p.RetryAt = domain.CircuitOpen, new(false), &at, &at
		p.RemainingUnits = unavailIntReading("quota")
	})
	f.tx.audit = append(f.tx.audit, domain.AuditRow{Kind: domain.EventPoolCircuitOpened, EntityKind: domain.EntityPool,
		EntityID: id, At: f.now.Add(opened)})
}

func TestBetterNodeGoesFirst(t *testing.T) {
	t.Run("node goes away and returns", func(t *testing.T) {
		f := newChoiceFleet(t)
		alice := f.tx.nodes["alice"]
		alice.LostAt = &f.now
		f.tx.nodes["alice"] = alice
		f.queue("run-1")
		f.queue("run-2")
		f.queue("run-3")
		f.leases("bob", "run-1", 0, "alice")
		alice.LostAt = nil
		f.tx.nodes["alice"] = alice
		f.waits("bob", time.Minute, "alice")
		if run := f.leases("alice", "run-2", time.Minute, "bob"); run.Runtime != "codex" || modelName(run.Model) != "codex-mid" {
			t.Fatalf("lease = %+v, want the arm of alice", run)
		}
		f.leases("alice", "run-3", time.Minute, "bob")
	})
	t.Run("two sizes of one runtime", func(t *testing.T) {
		for _, first := range []domain.ID{"alice", "bob"} {
			f := newChoiceFleet(t)
			bob := f.tx.nodes["bob"]
			bob.Runtimes = []string{"codex"}
			f.tx.nodes["bob"] = bob
			f.pool("pool-bob", func(p *domain.PoolSnapshot) {
				alice := f.tx.pools["pool-alice"]
				p.Runtime, p.Models, p.ModelCapabilities = alice.Runtime, alice.Models, alice.ModelCapabilities
				p.RemainingUnits = intReading(3)
			})
			f.queue("run-1")
			f.leases(first, "run-1", 0, "alice", "bob")
		}
	})
	t.Run("run that cannot go is no obstacle", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.queue("run-1")
		f.queue("run-2", func(d *domain.Dossier, _ *domain.Run) { d.RequiredCapabilities = []string{"claude"} })
		f.leases("bob", "run-2", 0, "alice")
	})
}

func TestFullPoolDoesNotHoldRuns(t *testing.T) {
	t.Run("cheaper runtime", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.queue("run-1")
		f.waits("bob", 0, "alice")
		f.leases("bob", "run-1", 0)
	})
	t.Run("exclusion never expires", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.queue("run-1", func(d *domain.Dossier, _ *domain.Run) { d.RequiredCapabilities = []string{"not:claude"} })
		f.waits("bob", 0)
		f.waits("bob", 5*time.Hour)
		f.leases("alice", "run-1", 5*time.Hour)
	})
	t.Run("stronger tier after a capability failure", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.ModelCapabilities[0].Tier = domain.TierHigh })
		failure := domain.FailureCapability
		f.queue("run-1", func(d *domain.Dossier, _ *domain.Run) {
			d.Attempts = []domain.Attempt{{IntentRev: d.Intent.Rev, FailureClass: &failure}}
		})
		f.waits("alice", QuotaWaitWindow-time.Second)
		f.leases("alice", "run-1", QuotaWaitWindow)
	})
	t.Run("verifier needs no pool", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.tx.repos["repo-1"] = domain.Repository{ID: "repo-1"}
		f.closeQuota("pool-alice", 0, 5*time.Hour)
		f.review("run-1")
		run := f.tx.runs["run-1"]
		run.Role = domain.RunVerifier
		f.tx.runs[run.ID] = run
		leased := f.leases("alice", "run-1", 0, "bob")
		if leased.PoolID != "" || leased.Runtime != "" || leased.Model != nil {
			t.Fatalf("verifier lease = %+v, want no pool and no model", leased)
		}
	})
	t.Run("lost verifier blames no pool", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.review("run-1")
		environment := domain.FailureEnvironment
		d := f.tx.dossiers["item-run-1"]
		d.Attempts = []domain.Attempt{{FailureClass: &environment}, {FailureClass: &environment}}
		lost := f.tx.runs["run-1"]
		lost.Role = domain.RunVerifier
		requeued, pool, stop, err := f.s.(*scheduler).requeueAfterLeaseLoss(t.Context(), f.tx, d, lost, nil, f.now)
		if err != nil || requeued != nil || pool != nil || stop == "" {
			t.Fatalf("third lost lease = %+v, %v, %q, %v; want a stop without a pool", requeued, pool, stop, err)
		}
	})
}

func TestResumeAndQuotaAtLease(t *testing.T) {
	resume := func(f *choiceFleet, node domain.ID, runtime string) {
		f.queue("run-1", func(d *domain.Dossier, run *domain.Run) {
			f.ended("run-0", d.ID, node, runtime)
			run.SessionID, run.ResumeNodeID, run.ResumeRunID = "session", node, "run-0"
		})
	}
	t.Run("session stays on its node", func(t *testing.T) {
		f := newChoiceFleet(t)
		resume(f, "bob", "claude")
		f.waits("alice", QuotaWaitWindow-time.Second)
		if run := f.leases("bob", "run-1", time.Minute, "alice"); run.SessionID != "session" {
			t.Fatalf("session = %q, want it kept", run.SessionID)
		}
	})
	t.Run("window ends", func(t *testing.T) {
		f := newChoiceFleet(t)
		resume(f, "bob", "claude")
		if run := f.leases("alice", "run-1", QuotaWaitWindow); run.SessionID != "" || run.ResumeRunID != "run-0" {
			t.Fatalf("lease = %+v, want no session and the predecessor kept", run)
		}
	})
	t.Run("node lost", func(t *testing.T) {
		f := newChoiceFleet(t)
		resume(f, "bob", "claude")
		bob := f.tx.nodes["bob"]
		bob.LostAt = &f.now
		f.tx.nodes["bob"] = bob
		f.leases("alice", "run-1", 0)
	})
	t.Run("worktree stays when the session runtime is out of quota", func(t *testing.T) {
		f := newChoiceFleet(t)
		bob := f.tx.nodes["bob"]
		bob.Runtimes = []string{"claude", "agy"}
		f.tx.nodes["bob"] = bob
		agy := f.tx.pools["pool-bob"]
		agy.ID, agy.Runtime = "pool-agy", "agy"
		f.tx.pools[agy.ID] = agy
		f.closeQuota("pool-bob", 0, 5*time.Hour)
		resume(f, "bob", "claude")
		f.waits("alice", time.Minute)
		if run := f.pull("bob", time.Minute); run == nil || run.PoolID != agy.ID || run.SessionID != "" || run.ResumeNodeID != "bob" {
			t.Fatalf("lease = %+v, want agy on bob without the session", run)
		}
	})

	for _, tc := range []struct {
		name           string
		opened, resets time.Duration
		wait           bool
	}{
		{"reset in 10 minutes", 0, 10 * time.Minute, true},
		{"reset 2 minutes overdue", -20 * time.Minute, -2 * time.Minute, true},
		{"reset overdue past the grace", -20 * time.Minute, -QuotaWaitOverdueGrace, false},
		{"reset in 2 hours", 0, 2 * time.Hour, false},
		{"moving reset just inside the bound", -35*time.Minute + time.Second, 10 * time.Minute, true},
		{"moving reset past 35 minutes", -35 * time.Minute, 10 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChoiceFleet(t)
			// Queued hours before the closing: only the circuit bounds the wait.
			f.queue("run-1", func(_ *domain.Dossier, run *domain.Run) { run.StartedAt = f.now.Add(-5 * time.Hour) })
			f.closeQuota("pool-alice", tc.opened, tc.resets)
			f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.RemainingUnits = intReading(0) })
			d := f.tx.dossiers["item-run-1"]
			nodes, _ := f.tx.Nodes(t.Context())
			pools, _ := f.tx.Pools(t.Context(), nil)
			until, err := CapacityWait(t.Context(), f.tx, &d, f.tx.runs["run-1"], nodes, pools, f.now)
			if err != nil || tc.wait != !until.IsZero() || tc.wait && !until.Equal(f.now.Add(tc.resets)) {
				t.Fatalf("capacity wait until %v, %v", until, err)
			}
			if tc.wait {
				f.waits("bob", 0)
			} else {
				f.leases("bob", "run-1", 0)
			}
		})
	}
	t.Run("own node waits for the better pool too", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.NodeID = "alice" })
		alice := f.tx.nodes["alice"]
		alice.Runtimes = []string{"codex", "claude"}
		f.tx.nodes["alice"] = alice
		f.queue("run-1")
		f.closeQuota("pool-alice", 0, 10*time.Minute)
		f.waits("alice", 0)
	})
	t.Run("unavailable pool does not return", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.queue("run-1")
		f.closeQuota("pool-alice", 0, 10*time.Minute)
		f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.Unavailable = domain.PoolUnavailableRuntimeNotServed })
		f.leases("bob", "run-1", 0)
	})
	t.Run("one run in recovery, the next waits for the probe", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.queue("run-1")
		f.queue("run-2")
		f.closeQuota("pool-alice", 0, 10*time.Minute)
		f.leases("alice", "run-1", 10*time.Minute)
		f.waits("alice", 10*time.Minute)
		f.waits("bob", 10*time.Minute)
		f.pool("pool-alice", func(p *domain.PoolSnapshot) {
			p.Circuit, p.ProbeOK, p.RetryAt, p.RemainingUnits = domain.CircuitClosed, new(true), nil, intReading(50)
		})
		f.leases("alice", "run-2", 11*time.Minute)
	})
	t.Run("enqueue does not count a returning pool", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.closeQuota("pool-alice", 0, 10*time.Minute)
		delete(f.tx.pools, "pool-bob")
		f.tx.dossiers[f.d.ID] = f.d
		res, err := f.s.Enqueue(t.Context(), f.tx, EnqueueRequest{DossierID: f.d.ID, Role: domain.RunWorker, Now: f.now})
		if err != nil || res.Queued || res.WaitReason != domain.WaitQuota {
			t.Fatalf("enqueue = %+v, %v; want a quota wait", res, err)
		}
	})
}

// learnedScorer is a warm router that prefers one runtime.
type learnedScorer struct{ favorite string }

func (l learnedScorer) ScoreArms(_ context.Context, _ store.Reader, req genome.ScoreRequest) ([]genome.ScoredArm, error) {
	arms := make([]genome.ScoredArm, len(req.Candidates))
	for i, c := range req.Candidates {
		arms[i] = genome.ScoredArm{Candidate: c, Score: 0.1, RouterVer: "router-v9"}
		if c.Runtime == l.favorite {
			arms[i].Score = 0.9
		}
	}
	return arms, nil
}

func (learnedScorer) BriefContext(context.Context, store.Reader, string, domain.RunRole, []string) (genome.BriefContext, error) {
	return genome.BriefContext{}, nil
}

func TestReviewPrefersOtherVendor(t *testing.T) {
	for name, router := range map[string]genome.Router{"cold": nil, "learned": learnedScorer{favorite: "codex"}} {
		t.Run(name, func(t *testing.T) {
			setup := func() *choiceFleet {
				f := newChoiceFleet(t)
				f.s = NewWithGenome(&seqIDs{prefix: "review"}, router)
				// Cost, tag and score all favor the author's vendor.
				f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.ModelCapabilities[0].Tags = []string{"dispatch", "review"} })
				f.d.Tags = []string{"dispatch"}
				f.review("run-1")
				return f
			}
			f := setup()
			f.waits("alice", QuotaWaitWindow-time.Second)
			run := f.leases("bob", "run-1", time.Minute, "alice")
			if run.ReviewerIndependence != domain.ReviewerCrossVendor || router != nil && run.RouterStateVer != "router-v9" {
				t.Fatalf("review = %+v, want cross_vendor by the current router", run)
			}

			if run := setup().leases("alice", "run-1", QuotaWaitWindow); run.ReviewerIndependence != domain.ReviewerSessionOnly {
				t.Fatalf("independence after the window = %q, want session_only", run.ReviewerIndependence)
			}

			f = setup()
			d := f.tx.dossiers["item-run-1"]
			d.RequiredCapabilities = []string{"not:claude"}
			f.tx.dossiers[d.ID] = d
			f.leases("alice", "run-1", 0, "bob")
		})
	}
}
