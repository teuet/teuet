package dispatch

import (
	"context"
	"fmt"
	"strings"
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
	run := domain.Run{ID: id, DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev, QueuedAt: f.now}
	for _, c := range change {
		c(&d, &run)
	}
	f.tx.dossiers[d.ID], f.tx.runs[id] = d, run
}

// review queues a review of work that codex did.
func (f *choiceFleet) review(id domain.ID) {
	f.queue(id, func(d *domain.Dossier, run *domain.Run) {
		sha := hashHex(string(id))
		d.Intent.Acceptance = nil
		d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: sha, IntentRev: d.Intent.Rev, DeliveredAt: f.now}
		f.tx.artifacts[sha] = domain.Artifact{SHA256: sha, Type: domain.ArtifactCommit}
		run.Role = domain.RunReviewer
		workerID := "work-" + id
		f.ended(workerID, d.ID, "alice", "codex")
		f.tx.links = append(f.tx.links, domain.ArtifactLink{
			ID: "link-" + id, ArtifactSHA256: sha, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: &workerID, LinkedAt: f.now,
		})
	})
}

func (f *choiceFleet) ended(id, item, node domain.ID, runtime string) {
	outcome := domain.RunSucceeded
	f.tx.runs[id] = domain.Run{ID: id, DossierID: &item, Role: domain.RunWorker, IntentRev: f.d.Intent.Rev, Runtime: runtime,
		NodeID: node, PoolID: "pool-" + node, LeaseEpoch: 1, QueuedAt: f.now.Add(-time.Hour), EndedAt: new(f.now), Outcome: &outcome}
}

func (f *choiceFleet) pull(node domain.ID, after time.Duration) *domain.Run {
	f.t.Helper()
	res, err := f.s.Pull(context.Background(), f.tx, PullRequest{NodeID: node, Now: f.now.Add(after)})
	if err != nil {
		f.t.Fatalf("pull by %s: %v", node, err)
	}
	return res.Run
}

func (f *choiceFleet) waits(node domain.ID, after time.Duration) {
	f.t.Helper()
	if run := f.pull(node, after); run != nil {
		f.t.Fatalf("%s got %s on %s after %s, want it to wait", node, run.ID, run.PoolID, after)
	}
}

func (f *choiceFleet) leases(node, want domain.ID, after time.Duration) *domain.Run {
	f.t.Helper()
	run := f.pull(node, after)
	if run == nil || run.ID != want {
		f.t.Fatalf("%s got %+v after %s, want %s", node, run, after, want)
	}
	if run.NodeID != node || !isDeterministicRole(run.Role) && run.PoolID != "pool-"+node {
		f.t.Fatalf("%s was leased on %s/%s", want, run.NodeID, run.PoolID)
	}
	return run
}

func (f *choiceFleet) online(id domain.ID, online bool) {
	n := f.tx.nodes[id]
	n.LostAt = nil
	if !online {
		n.LostAt = &f.now
	}
	f.tx.nodes[id] = n
}

// reason checks what the wait projection says about the review run-1.
func (f *choiceFleet) reason(after time.Duration, want string) {
	f.t.Helper()
	waits, err := f.s.Waits(f.t.Context(), f.tx, PullRequest{Now: f.now.Add(after)})
	got := ""
	if w := waits["run-1"]; w.Detail != nil {
		got = w.Detail.Token
	}
	if err != nil || got != want {
		f.t.Fatalf("wait after %s = (%q, %v), want %q", after, got, err, want)
	}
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
		f.leases("bob", "run-1", 0)
		alice.LostAt = nil
		f.tx.nodes["alice"] = alice
		f.waits("bob", time.Minute)
		if run := f.leases("alice", "run-2", time.Minute); run.Runtime != "codex" || modelName(run.Model) != "codex-mid" {
			t.Fatalf("lease = %+v, want the arm of alice", run)
		}
		f.leases("alice", "run-3", time.Minute)
	})
	t.Run("run that cannot go is no obstacle", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.queue("run-1")
		f.queue("run-2", func(d *domain.Dossier, _ *domain.Run) { d.RequiredCapabilities = []string{"claude"} })
		f.leases("bob", "run-2", 0)
	})
}

func (f *choiceFleet) fullBob(at time.Time) {
	f.tx.beats = []domain.NodeHeartbeat{
		{NodeID: "alice", LastSeenAt: at, Capacity: &domain.NodeCapacity{More: 1}},
		{NodeID: "bob", LastSeenAt: at, Capacity: &domain.NodeCapacity{}},
	}
}

func TestRegistrationDoesNotDivertWork(t *testing.T) {
	f := newChoiceFleet(t)
	f.tx.beats = []domain.NodeHeartbeat{{NodeID: "bob", LastSeenAt: f.now, Capacity: &domain.NodeCapacity{More: 1, Verifiers: 1}}}
	f.queue("run-1")
	f.leases("bob", "run-1", 0)
}

func TestNoRoomUntilTheNextReport(t *testing.T) {
	f := newChoiceFleet(t)
	f.queue("run-1")
	f.online("bob", false)
	// The receipt is in, but the previous process has not released its memory.
	room := &domain.NodeCapacity{Active: 1, Reason: "memory"}
	f.tx.beats = []domain.NodeHeartbeat{{NodeID: "alice", LastSeenAt: f.now, Capacity: room}}
	f.waits("alice", 0)
	f.reason(0, "waiting for memory on alice (codex/codex-mid)")
	room.Active, room.More = 0, 1
	f.leases("alice", "run-1", 0)
}

func TestReviewUsesItsOwnMemoryRoom(t *testing.T) {
	f := newChoiceFleet(t)
	f.online("alice", false)
	room := &domain.NodeCapacity{More: 1, ReviewMore: new(0)}
	f.tx.beats = []domain.NodeHeartbeat{{NodeID: "bob", LastSeenAt: f.now, Capacity: room}}
	f.review("review")
	f.waits("bob", 0)
	room.More, room.ReviewMore = 0, new(1)
	f.leases("bob", "review", 0)
}

func TestFullPoolDoesNotHoldRuns(t *testing.T) {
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
		f.leases("bob", "run-1", QuotaWaitWindow)
	})
	t.Run("verifier needs no pool", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.tx.repos["repo-1"] = domain.Repository{ID: "repo-1"}
		f.closeQuota("pool-alice", 0, 5*time.Hour)
		f.review("run-1")
		run := f.tx.runs["run-1"]
		run.Role = domain.RunVerifier
		f.tx.runs[run.ID] = run
		d := f.tx.dossiers[*run.DossierID]
		d.Intent.Acceptance = f.d.Intent.Acceptance
		f.tx.dossiers[d.ID] = d
		leased := f.leases("alice", "run-1", 0)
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

func TestRuntimePreferenceOnNextLease(t *testing.T) {
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunAuditor} {
		t.Run(string(role), func(t *testing.T) {
			f := newChoiceFleet(t)
			if role == domain.RunReviewer {
				f.review("run-1")
				// Both pools are the same vendor, so reviewer independence does not decide.
				f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.Vendor = "openai" })
				f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.Vendor = "openai" })
			} else {
				f.queue("run-1", func(d *domain.Dossier, run *domain.Run) {
					run.Role = role
					if role == domain.RunWorker {
						f.ended("run-0", d.ID, "alice", "codex")
						prior := f.tx.runs["run-0"]
						prior.Model, prior.SessionID = new("codex-mid"), "session"
						f.tx.runs[prior.ID] = prior
						f.tx.endsWith(prior, 1000)
						run.ResumeNodeID, run.ResumeRunID = "alice", prior.ID
					}
				})
			}
			d := f.tx.dossiers["item-run-1"]
			d.RequiredCapabilities = []string{"prefer:claude"}
			f.tx.dossiers[d.ID] = d
			f.leases("bob", "run-1", 0)
		})
	}
}

func TestReadyRuntimeBeatsReturningQuota(t *testing.T) {
	for _, remaining := range []float64{0, 15} {
		t.Run(fmt.Sprint(remaining), func(t *testing.T) {
			f := newChoiceFleet(t)
			f.queue("run-1")
			f.closeQuota("pool-alice", 0, 10*time.Minute)
			f.pool("pool-alice", func(p *domain.PoolSnapshot) {
				p.ActualRemainingPercent = new(remaining)
				p.ReservePercent = new(20.0)
				p.RemainingFraction = domain.Measured(0.0, f.now)
			})
			d := f.tx.dossiers["item-run-1"]
			nodes, _ := f.tx.Nodes(t.Context())
			pools, _ := f.tx.Pools(t.Context(), nil)
			until, err := CapacityWait(t.Context(), f.tx, &d, f.tx.runs["run-1"], nodes, pools, f.now)
			if err != nil || !until.IsZero() {
				t.Fatalf("capacity wait until %v, %v, want no wait", until, err)
			}
			f.leases("bob", "run-1", 0)
		})
	}
}

func TestResumeAndQuotaAtLease(t *testing.T) {
	resume := func(f *choiceFleet, node domain.ID, runtime string) {
		f.queue("run-1", func(d *domain.Dossier, run *domain.Run) {
			f.ended("run-0", d.ID, node, runtime)
			prior := f.tx.runs["run-0"]
			prior.SessionID, prior.Model = "session", new("claude-mid")
			f.tx.runs["run-0"] = prior
			f.tx.endsWith(prior, 1000)
			run.ResumeNodeID, run.ResumeRunID = node, "run-0"
		})
	}
	t.Run("session stays on its node", func(t *testing.T) {
		f := newChoiceFleet(t)
		resume(f, "bob", "claude")
		f.waits("alice", QuotaWaitWindow-time.Second)
		if run := f.leases("bob", "run-1", time.Minute); run.SessionID != "session" {
			t.Fatalf("session = %q, want it kept", run.SessionID)
		}
	})
	t.Run("predecessor machine full", func(t *testing.T) {
		f := newChoiceFleet(t)
		resume(f, "bob", "claude")
		f.fullBob(f.now.Add(QuotaWaitWindow))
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
			f.queue("run-1")
			f.closeQuota("pool-alice", tc.opened, tc.resets)
			f.online("bob", false)
			f.pool("pool-alice", func(p *domain.PoolSnapshot) {
				p.RemainingUnits = intReading(0)
				p.RetryAt = nil // only the bounded reset can explain this provider wait
			})
			d := f.tx.dossiers["item-run-1"]
			nodes, _ := f.tx.Nodes(t.Context())
			pools, _ := f.tx.Pools(t.Context(), nil)
			until, err := CapacityWait(t.Context(), f.tx, &d, f.tx.runs["run-1"], nodes, pools, f.now)
			if err != nil || tc.wait != !until.IsZero() || tc.wait && !until.Equal(f.now.Add(tc.resets)) {
				t.Fatalf("capacity wait until %v, %v", until, err)
			}
			f.waits("alice", 0)
		})
	}
	t.Run("same node uses its available pool", func(t *testing.T) {
		f := newChoiceFleet(t)
		f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.NodeID = "alice" })
		alice := f.tx.nodes["alice"]
		alice.Runtimes = []string{"codex", "claude"}
		f.tx.nodes["alice"] = alice
		f.queue("run-1")
		f.closeQuota("pool-alice", 0, 10*time.Minute)
		if run := f.pull("alice", 0); run == nil || run.Runtime != "claude" {
			t.Fatalf("lease = %+v, want claude on alice", run)
		}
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
		f.leases("bob", "run-2", 10*time.Minute)
		f.queue("run-3")
		f.pool("pool-alice", func(p *domain.PoolSnapshot) {
			p.Circuit, p.ProbeOK, p.RetryAt, p.RemainingUnits = domain.CircuitClosed, new(true), nil, intReading(50)
		})
		f.leases("alice", "run-3", 11*time.Minute)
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
			run := f.leases("bob", "run-1", time.Minute)
			if run.ReviewerIndependence != domain.ReviewerCrossVendor || router != nil && run.RouterStateVer != "router-v9" {
				t.Fatalf("review = %+v, want cross_vendor by the current router", run)
			}

			f = setup()
			f.fullBob(f.now.Add(QuotaWaitWindow))
			if run := f.leases("alice", "run-1", QuotaWaitWindow); run.ReviewerIndependence != domain.ReviewerSessionOnly {
				t.Fatalf("independence after the window = %q, want session_only", run.ReviewerIndependence)
			}

			f = setup()
			d := f.tx.dossiers["item-run-1"]
			d.RequiredCapabilities = []string{"not:claude"}
			f.tx.dossiers[d.ID] = d
			f.leases("alice", "run-1", 0)
		})
	}
}

func TestReviewLeavesReservedVendor(t *testing.T) {
	f := newChoiceFleet(t)
	f.review("run-1")
	f.ended("work-run-1", "item-run-1", "bob", "claude")
	f.waits("bob", 0) // alice is the other vendor
	// The kernel stores the report of a completely reserved pool like this.
	f.pool("pool-alice", func(p *domain.PoolSnapshot) {
		p.Circuit, p.ProbeOK, p.RetryAt = domain.CircuitOpen, new(false), new(f.now.Add(-time.Second))
		p.RemainingUnits, p.RemainingFraction = unavailIntReading("probe_omitted_units"), domain.Measured(0.0, f.now)
		p.ReservePercent = new(100.0)
	})
	f.waits("alice", 0)
	f.leases("bob", "run-1", 0)
}

func TestReviewWaitsForAnotherVendor(t *testing.T) {
	// The author's vendor is openai on alice; bob is offline.
	setup := func(t *testing.T, policy string) *choiceFleet {
		f := newChoiceFleet(t)
		f.tx.policyPack = policy
		f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.Vendor = "openai" })
		f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.Vendor = "anthropic" })
		f.online("bob", false)
		f.review("run-1")
		return f
	}
	const endless = `{"autonomy":{"other_vendor_wait_minutes":-1}}`
	const reason = "waiting for a reviewer of another vendor than openai"

	for _, role := range []domain.RunRole{domain.RunReviewer, domain.RunAuditor} {
		t.Run("endless "+string(role), func(t *testing.T) {
			f := setup(t, endless)
			run := f.tx.runs["run-1"]
			run.Role = role
			f.tx.runs[run.ID] = run
			f.waits("alice", time.Hour)
			f.reason(time.Hour, reason)
			f.online("bob", true)
			if run := f.leases("bob", "run-1", time.Hour); run.ReviewerIndependence != domain.ReviewerCrossVendor {
				t.Fatalf("independence = %q, want cross_vendor", run.ReviewerIndependence)
			}
		})
	}
	t.Run("endless with no other vendor registered", func(t *testing.T) {
		f := setup(t, endless)
		delete(f.tx.nodes, "bob")
		delete(f.tx.pools, "pool-bob")
		f.waits("alice", time.Hour)
		f.reason(time.Hour, reason)
		f.closeQuota("pool-alice", time.Hour, 2*time.Hour)
		f.reason(time.Hour, reason)
	})
	t.Run("endless refuses an undeclared vendor", func(t *testing.T) {
		f := setup(t, endless)
		f.online("bob", true)
		f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.Vendor = "" })
		f.waits("bob", time.Hour)
		f.reason(time.Hour, reason)
	})
	t.Run("a changed value ends the wait", func(t *testing.T) {
		f := setup(t, endless)
		f.waits("alice", time.Hour)
		f.tx.policyPack = `{"autonomy":{"other_vendor_wait_minutes":30}}`
		f.reason(time.Hour, "")
		f.leases("alice", "run-1", time.Hour)
	})
	for name, tc := range map[string]struct {
		policy string
		wait   time.Duration
	}{
		"no policy": {"", QuotaWaitWindow},
		"absent":    {`{"autonomy":{}}`, QuotaWaitWindow},
		"zero":      {`{"autonomy":{"other_vendor_wait_minutes":0}}`, QuotaWaitWindow},
		"shorter":   {`{"autonomy":{"other_vendor_wait_minutes":10}}`, 10 * time.Minute},
		"longer":    {`{"autonomy":{"other_vendor_wait_minutes":90}}`, 90 * time.Minute},
	} {
		t.Run("limited "+name, func(t *testing.T) {
			f := setup(t, tc.policy)
			f.online("bob", true)
			f.pool("pool-bob", func(p *domain.PoolSnapshot) { p.Vendor = "" }) // counts by its runtime name
			f.fullBob(f.now.Add(tc.wait))
			f.waits("alice", tc.wait-time.Second)
			f.reason(tc.wait-time.Second, reason)
			f.reason(tc.wait, "")
			f.leases("alice", "run-1", tc.wait)

			f = setup(t, tc.policy) // nothing to wait for while bob is offline
			f.reason(0, "")
			f.leases("alice", "run-1", 0)
		})
	}

}

func TestReviewVendorIsNotRuntimeName(t *testing.T) {
	setup := func() *choiceFleet {
		f := newChoiceFleet(t)
		// alice serves two runtimes of one vendor ("example"): claude (author) and claude-alt.
		// bob serves a third runtime of another vendor: codex (vendor unset -> "codex").
		alice := f.tx.nodes["alice"]
		alice.Runtimes = []string{"claude", "claude-alt"}
		f.tx.nodes["alice"] = alice

		bob := f.tx.nodes["bob"]
		bob.Runtimes = []string{"codex"}
		f.tx.nodes["bob"] = bob

		basePool := f.tx.pools["pool-alice"]
		poolClaude := basePool
		poolClaude.ID, poolClaude.NodeID, poolClaude.Runtime, poolClaude.Vendor = "pool-alice", "alice", "claude", "example"
		poolClaude.Models = []string{"claude-mid"}
		poolClaude.ModelCapabilities = []domain.ModelCapability{{Name: "claude-mid", Tier: domain.TierMid, Cost: new(2.0)}}

		poolAlt := basePool
		poolAlt.ID, poolAlt.NodeID, poolAlt.Runtime, poolAlt.Vendor = "pool-alice-alt", "alice", "claude-alt", "example"
		poolAlt.Models = []string{"claude-alt-mid"}
		poolAlt.ModelCapabilities = []domain.ModelCapability{{Name: "claude-alt-mid", Tier: domain.TierMid, Cost: new(1.0)}}

		poolCodex := basePool
		poolCodex.ID, poolCodex.NodeID, poolCodex.Runtime, poolCodex.Vendor = "pool-bob", "bob", "codex", ""
		poolCodex.Models = []string{"codex-mid"}
		poolCodex.ModelCapabilities = []domain.ModelCapability{{Name: "codex-mid", Tier: domain.TierMid, Cost: new(5.0)}}

		f.tx.pools = map[domain.ID]domain.PoolSnapshot{
			poolClaude.ID: poolClaude,
			poolAlt.ID:    poolAlt,
			poolCodex.ID:  poolCodex,
		}

		f.review("run-1")
		f.ended("work-run-1", "item-run-1", "alice", "claude")
		return f
	}

	t.Run("prefers third runtime, waits when full, falls back to second same-vendor runtime as session_only", func(t *testing.T) {
		f := setup()
		// Even though claude-alt is cheaper and has a different runtime name, alice waits while bob is full.
		f.waits("alice", QuotaWaitWindow-time.Second)

		// The review goes to bob (codex) as cross_vendor.
		run := f.leases("bob", "run-1", time.Minute)
		if run.Runtime != "codex" || run.ReviewerIndependence != domain.ReviewerCrossVendor {
			t.Fatalf("review = %+v, want codex cross_vendor", run)
		}

		// When no other vendor is eligible, the second runtime of the author's vendor takes it as session_only.
		f = setup()
		d := f.tx.dossiers["item-run-1"]
		d.RequiredCapabilities = []string{"not:codex"}
		f.tx.dossiers[d.ID] = d
		res, err := f.s.Pull(context.Background(), f.tx, PullRequest{NodeID: "alice", Now: f.now})
		if err != nil || !res.Leased || res.Run == nil {
			t.Fatalf("alice pull = (%+v, %v), want leased", res, err)
		}
		if res.Run.Runtime != "claude-alt" || res.Run.ReviewerIndependence != domain.ReviewerSessionOnly {
			t.Fatalf("same-vendor fallback = %+v, want claude-alt session_only", res.Run)
		}
	})

	t.Run("retired author pool in ledger still counts as same vendor when omitted from active pools", func(t *testing.T) {
		f := setup()
		// Mark alice's claude pool retired in the ledger and omit it from the active pool list
		// passed to Pull (matching kernel.currentPools()).
		f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.Unavailable = "pool_retired" })
		activePools := []domain.PoolSnapshot{f.tx.pools["pool-alice-alt"], f.tx.pools["pool-bob"]}

		// alice's claude-alt (vendor "example") must wait while bob's codex is busy.
		res, err := f.s.Pull(context.Background(), f.tx, PullRequest{
			NodeID: "alice", Pools: activePools, Now: f.now.Add(QuotaWaitWindow - time.Second),
		})
		if err != nil || res.Leased {
			t.Fatalf("alice pull with retired author pool = (%+v, %v), want wait", res, err)
		}

		// bob's codex takes it as cross_vendor.
		res, err = f.s.Pull(context.Background(), f.tx, PullRequest{
			NodeID: "bob", Pools: activePools, Now: f.now.Add(time.Minute),
		})
		if err != nil || !res.Leased || res.Run == nil {
			t.Fatalf("bob pull = (%+v, %v), want leased", res, err)
		}
		if res.Run.Runtime != "codex" || res.Run.ReviewerIndependence != domain.ReviewerCrossVendor {
			t.Fatalf("bob review = %+v, want codex cross_vendor", res.Run)
		}

		// When no other vendor is eligible, alice's claude-alt takes it and records session_only.
		f = setup()
		f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.Unavailable = "pool_retired" })
		activePools = []domain.PoolSnapshot{f.tx.pools["pool-alice-alt"], f.tx.pools["pool-bob"]}
		d := f.tx.dossiers["item-run-1"]
		d.RequiredCapabilities = []string{"not:codex"}
		f.tx.dossiers[d.ID] = d

		res, err = f.s.Pull(context.Background(), f.tx, PullRequest{
			NodeID: "alice", Pools: activePools, Now: f.now,
		})
		if err != nil || !res.Leased || res.Run == nil {
			t.Fatalf("alice fallback pull = (%+v, %v), want leased", res, err)
		}
		if res.Run.Runtime != "claude-alt" || res.Run.ReviewerIndependence != domain.ReviewerSessionOnly {
			t.Fatalf("retired-pool fallback = %+v, want claude-alt session_only", res.Run)
		}
	})

	t.Run("missing author pool falls back to runtime name", func(t *testing.T) {
		f := setup()
		delete(f.tx.pools, "pool-alice")
		f.pool("pool-alice-alt", func(p *domain.PoolSnapshot) { p.Vendor = "claude" })
		activePools := []domain.PoolSnapshot{f.tx.pools["pool-alice-alt"], f.tx.pools["pool-bob"]}

		// Author pool is gone from the ledger -> fallback vendor is runtime name "claude",
		// which matches pool-alice-alt's declared vendor "claude", so alice waits for bob.
		res, err := f.s.Pull(context.Background(), f.tx, PullRequest{
			NodeID: "alice", Pools: activePools, Now: f.now.Add(time.Minute),
		})
		if err != nil || res.Leased {
			t.Fatalf("alice pull with gone author pool = (%+v, %v), want wait", res, err)
		}
	})

	t.Run("later worker runs of another vendor do not replace the delivery author", func(t *testing.T) {
		addLaterCodex := func(f *choiceFleet) {
			itemID := domain.ID("item-run-1")
			failed := domain.RunFailed
			failedID := domain.ID("work-run-2")
			f.tx.runs[failedID] = domain.Run{
				ID: failedID, DossierID: &itemID, Role: domain.RunWorker, IntentRev: f.d.Intent.Rev,
				Runtime: "codex", NodeID: "bob", PoolID: "pool-bob", LeaseEpoch: 1,
				QueuedAt: f.now.Add(-5 * time.Minute), EndedAt: new(f.now.Add(-time.Minute)), Outcome: &failed,
			}
			// A failed run can link the same delivery artifact without making the delivery.
			f.tx.links = append(f.tx.links, domain.ArtifactLink{
				ID: "link-run-2", ArtifactSHA256: hashHex("run-1"), DossierID: itemID, IntentRev: f.d.Intent.Rev,
				RunID: &failedID, LinkedAt: f.now.Add(time.Minute),
			})
			// A later succeeded run that links the same artifact does not become the author either.
			succeeded := domain.RunSucceeded
			laterID := domain.ID("work-run-3")
			f.tx.runs[laterID] = domain.Run{
				ID: laterID, DossierID: &itemID, Role: domain.RunWorker, IntentRev: f.d.Intent.Rev,
				Runtime: "codex", NodeID: "bob", PoolID: "pool-bob", LeaseEpoch: 1,
				QueuedAt: f.now.Add(-3 * time.Minute), EndedAt: new(f.now.Add(2 * time.Minute)), Outcome: &succeeded,
			}
			f.tx.links = append(f.tx.links, domain.ArtifactLink{
				ID: "link-run-3", ArtifactSHA256: hashHex("run-1"), DossierID: itemID, IntentRev: f.d.Intent.Rev,
				RunID: &laterID, LinkedAt: f.now.Add(2 * time.Minute),
			})
		}

		f := setup()
		addLaterCodex(f)
		// Neither the failed codex run nor bob's later succeeded link replaces alice as author,
		// so alice (vendor "example") stays the author's vendor and must wait while bob (codex) is busy.
		f.waits("alice", QuotaWaitWindow-time.Second)

		// bob's codex takes it as cross_vendor.
		run := f.leases("bob", "run-1", time.Minute)
		if run.Runtime != "codex" || run.ReviewerIndependence != domain.ReviewerCrossVendor {
			t.Fatalf("bob review after later codex workers = %+v, want codex cross_vendor", run)
		}

		// When no other vendor is eligible, alice's claude-alt takes it as session_only.
		f = setup()
		addLaterCodex(f)
		d := f.tx.dossiers["item-run-1"]
		d.RequiredCapabilities = []string{"not:codex"}
		f.tx.dossiers[d.ID] = d
		res, err := f.s.Pull(context.Background(), f.tx, PullRequest{NodeID: "alice", Now: f.now})
		if err != nil || !res.Leased || res.Run == nil {
			t.Fatalf("alice fallback pull = (%+v, %v), want leased", res, err)
		}
		if res.Run.Runtime != "claude-alt" || res.Run.ReviewerIndependence != domain.ReviewerSessionOnly {
			t.Fatalf("fallback after later codex workers = %+v, want claude-alt session_only", res.Run)
		}
	})
}

func TestRuntimeLimitMovesWorkToAnotherRuntime(t *testing.T) {
	f := newChoiceFleet(t)
	f.queue("run")
	run, d := f.tx.runs["run"], f.tx.dossiers["item-run"]
	hold := func(limits ...domain.RunLimit) *domain.RunLimit {
		t.Helper()
		f.tx.limits = limits
		reached, err := ReachedLimits(t.Context(), f.tx, nil)
		if err != nil {
			t.Fatal(err)
		}
		nodes, _ := f.tx.Nodes(t.Context())
		pools, _ := f.tx.Pools(t.Context(), nil)
		limit, err := LimitHold(t.Context(), f.tx, reached, d, run, nodes, pools, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return limit
	}
	if limit := hold(domain.RunLimit{Scope: "codex"}, domain.RunLimit{Scope: "claude"}); limit == nil || f.pull("bob", 0) != nil {
		t.Fatalf("two closed runtimes: limit %+v", limit)
	}
	if limit := hold(domain.RunLimit{Scope: "codex"}); limit != nil || f.pull("bob", 0) == nil {
		t.Fatalf("one open runtime: limit %+v", limit)
	}
}

func TestFirstPlace(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	key := func(by domain.PrincipalKind, minute int) queueKey {
		d := domain.Dossier{}
		if by != "" {
			d.First = &domain.Setting{By: domain.Principal{Kind: by}, At: at.Add(time.Duration(minute) * time.Minute)}
		}
		return newQueueKey(domain.Run{Role: domain.RunWorker, QueuedAt: at}, d, 0, false, false)
	}
	order := []queueKey{key(domain.PrincipalHuman, 2), key(domain.PrincipalHuman, 1), key(domain.PrincipalL3, 3), key("", 0)}
	for i := range order[1:] {
		if order[i].compare(order[i+1]) >= 0 {
			t.Fatalf("place %d does not come before place %d", i, i+1)
		}
	}
}

func TestFleetChoicesIgnorePullOrder(t *testing.T) {
	for _, first := range []domain.ID{"alice", "bob"} {
		f := newChoiceFleet(t)
		for _, id := range []domain.ID{"alice", "bob"} {
			f.tx.beats = append(f.tx.beats, domain.NodeHeartbeat{NodeID: id, LastSeenAt: f.now, Capacity: &domain.NodeCapacity{More: 1}})
		}
		f.queue("a")
		f.queue("b", func(d *domain.Dossier, _ *domain.Run) {
			d.First = &domain.Setting{By: domain.Principal{Kind: domain.PrincipalHuman}, At: f.now}
		})
		f.queue("c")
		waits, err := f.s.Waits(t.Context(), f.tx, PullRequest{Now: f.now})
		if err != nil || len(waits) != 1 || waits["c"].Detail == nil {
			t.Fatalf("waits=%+v err=%v", waits, err)
		}
		nodes := []domain.ID{"alice", "bob"}
		if first == "bob" {
			nodes[0], nodes[1] = nodes[1], nodes[0]
		}
		for _, id := range nodes {
			want := map[domain.ID]domain.ID{"alice": "b", "bob": "a"}[id]
			run := f.leases(id, want, 0)
			if modelName(run.Model) != run.Runtime+"-mid" {
				t.Fatalf("wrong agent: %+v", run)
			}
		}
		f.waits(first, 0)
	}
}

func TestPredecessorAgent(t *testing.T) {
	for _, why := range []string{"keep", "refused", "excluded", "quota", "named"} {
		t.Run(why, func(t *testing.T) {
			f := newChoiceFleet(t)
			f.pool("pool-bob", func(p *domain.PoolSnapshot) {
				p.ModelCapabilities[0].Efforts = []domain.EffortProfile{{Name: "low", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}
			})
			f.queue("next", func(d *domain.Dossier, r *domain.Run) {
				f.ended("prior", d.ID, "bob", "claude")
				prev := f.tx.runs["prior"]
				prev.Model, prev.Effort = new("claude-mid"), "high"
				f.tx.runs["prior"] = prev
				r.ResumeRunID = "prior"
				switch why {
				case "refused":
					f.tx.audit = append(f.tx.audit, domain.AuditRow{Kind: domain.EventRunCompleted, EntityID: prev.ID, DossierID: &d.ID, Detail: domain.EventDetail{ReasonCode: "refused"}})
				case "excluded":
					d.RequiredCapabilities = []string{"not:claude/claude-mid"}
				case "named":
					d.RequiredCapabilities = []string{"codex"}
				case "quota":
					f.closeQuota("pool-bob", 0, 2*time.Hour)
				}
			})
			if why != "keep" {
				f.leases("alice", "next", 0)
				return
			}
			f.waits("alice", 0)
			run := f.leases("bob", "next", 0)
			if run.Effort != "high" || modelName(run.Model) != "claude-mid" {
				t.Fatalf("changed agent: %+v", run)
			}
		})
	}
}

func TestFullAccountAndRecovery(t *testing.T) {
	f := newChoiceFleet(t)
	f.queue("a", func(d *domain.Dossier, _ *domain.Run) { d.RequiredCapabilities = []string{"codex"} })
	f.queue("b", func(d *domain.Dossier, _ *domain.Run) { d.RequiredCapabilities = []string{"claude"} })
	f.closeQuota("pool-alice", 0, 10*time.Minute)
	f.leases("bob", "b", 0)
	waits, err := f.s.Waits(t.Context(), f.tx, PullRequest{Now: f.now})
	w := waits["a"]
	if err != nil || w.WaitingOn != domain.WaitQuota || w.Detail == nil || !strings.Contains(w.Detail.Token, "pool-alice") || !strings.Contains(w.Detail.Token, f.now.Add(10*time.Minute).Format(time.RFC3339)) {
		t.Fatalf("wait=%+v err=%v", w, err)
	}
	f.leases("alice", "a", 10*time.Minute)
}

func TestLeaseUsesRepositoryMemoryRoom(t *testing.T) {
	f := newChoiceFleet(t)
	f.online("bob", false)
	node := f.tx.nodes["alice"]
	node.Repos = []domain.ID{"repo-a", "repo-b"}
	f.tx.nodes[node.ID] = node
	f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.AllowedRepos = node.Repos })
	room := &domain.NodeCapacity{More: 1, ByRepo: map[domain.ID]domain.NodeCapacity{
		"repo-a": {Reason: "memory", Memory: "worker 8.00 GiB (recent process tree peaks)"},
	}}
	f.tx.beats = []domain.NodeHeartbeat{{NodeID: node.ID, LastSeenAt: f.now, Capacity: room}}
	for i, repo := range node.Repos {
		f.tx.repos[repo] = domain.Repository{ID: repo}
		f.queue(domain.ID(fmt.Sprintf("run-%d", i+1)), func(d *domain.Dossier, _ *domain.Run) {
			d.RepoTargets = []domain.RepoTarget{{RepoID: repo}}
		})
	}
	f.reason(0, "waiting for memory on alice (codex/codex-mid) · worker 8.00 GiB (recent process tree peaks)")
	f.leases("alice", "run-2", 0)
}
