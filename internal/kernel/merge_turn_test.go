package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/steer"
)

// seedMergeReady creates a delivered, reviewed, verified item on repo-1 with a queued merge run.
func seedMergeReady(t *testing.T, ff *fleetFixture, name, pathHint string, queuedAt time.Time) (domain.Dossier, domain.Run) {
	t.Helper()
	ctx := t.Context()
	draft := ff.draft()
	draft.Intent.Goal = "Deliver " + name
	draft.Intent.Acceptance = []domain.Check{{ID: "chk-1", Kind: domain.CheckProbe, Spec: "true", Required: true}}
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{pathHint}}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	commit := artifact(domain.ArtifactCommit, name+" delivery")
	d.State = domain.DossierDelivered
	d.WaitingOn = domain.WaitNone
	d.Delivery = &domain.Delivery{ArtifactSHA256: commit.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: queuedAt}
	put(&ff.db.tx.dossiers, d.ID, d)
	put(&ff.db.tx.artifacts, commit.SHA256, commit)
	workerRun := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake",
		IntentRev: d.Intent.Rev, LeaseEpoch: 1, NodeID: ff.node.ID,
		QueuedAt: queuedAt.Add(-2 * time.Minute), EndedAt: &queuedAt, Outcome: ptr(domain.RunSucceeded),
	}
	put(&ff.db.tx.runs, workerRun.ID, workerRun)
	deliveredEv := processorEvent(ff.ids, domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID, queuedAt)
	deliveredEv.Detail.ReasonCode = "run_receipt"
	deliveredEv.Detail.ArtifactHashes = []domain.Hash{commit.SHA256}
	check(t, ff.db.tx.AppendEvent(ctx, deliveredEv))
	revRun := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunReviewer, Runtime: "fake",
		IntentRev: d.Intent.Rev, LeaseEpoch: 1, NodeID: ff.node.ID,
		QueuedAt: queuedAt.Add(-time.Minute), EndedAt: &queuedAt, Outcome: ptr(domain.RunSucceeded),
	}
	put(&ff.db.tx.runs, revRun.ID, revRun)
	leasedEv := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, revRun.ID, &d.ID, queuedAt)
	leasedEv.Detail.ArtifactHashes = []domain.Hash{commit.SHA256}
	check(t, ff.db.tx.AppendEvent(ctx, leasedEv))
	verdict := domain.Verdict{
		ID: ff.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
		Decision: domain.DecisionApprove, Provenance: domain.VerdictAgent,
		Principal: domain.Principal{Kind: domain.PrincipalRun, ID: revRun.ID}, IdempotencyKey: dispatch.ReviewDispositionKey(revRun),
	}
	ff.db.tx.verdicts = append(ff.db.tx.verdicts, verdict)
	verdictEv := processorEvent(ff.ids, domain.EventVerdictRecorded, domain.EntityVerdict, verdict.ID, &d.ID, queuedAt)
	verdictEv.Detail.ReasonCode = dispatch.ReviewDispositionCode
	verdictEv.Detail.RelatedIDs = []domain.ID{revRun.ID}
	verdictEv.Detail.ArtifactHashes = []domain.Hash{commit.SHA256, artifact(domain.ArtifactLog, name+" review").SHA256}
	check(t, ff.db.tx.AppendEvent(ctx, verdictEv))
	probe := domain.ProbeResult{
		ID: ff.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: commit.SHA256,
		CheckID: d.Intent.Acceptance[0].ID, Result: domain.VerificationPass,
	}
	ff.db.tx.probes = append(ff.db.tx.probes, probe)
	check(t, ff.db.tx.AppendEvent(ctx, processorEvent(ff.ids, domain.EventProbeRecorded, domain.EntityProbe, probe.ID, &d.ID, queuedAt)))
	mergeRun := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge",
		IntentRev: d.Intent.Rev, QueuedAt: queuedAt,
		RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: d.PolicyPackVer,
	}
	put(&ff.db.tx.runs, mergeRun.ID, mergeRun)
	return d, mergeRun
}

// A stuck merge run that stops heartbeating frees its repository when its lease expires by the
// existing expiry path (SPEC §4.9).
func TestExpiredMergeFreesTheRepository(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Rev: 1}}
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
		AllowedRepos: []domain.ID{"repo-1"},
	}))(t)

	_, firstRun := seedMergeReady(t, ff, "alice", "pkg/alice.go", ff.clock.at)
	_, secondRun := seedMergeReady(t, ff, "bob", "pkg/bob.go", ff.clock.at.Add(time.Second))

	pullMerge := func() PullLeaseResult {
		t.Helper()
		return unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{
			NodeID: ff.node.ID,
		}))(t)
	}

	first := pullMerge()
	if !first.Leased || first.Run == nil || first.Run.ID != firstRun.ID {
		t.Fatalf("first lease = %+v, want %s", first, firstRun.ID)
	}
	// While the first merge holds the repository, the second cannot lease.
	blocked := pullMerge()
	if blocked.Leased {
		t.Fatalf("second merge leased %s while first merge %s was still active", blocked.Run.ID, firstRun.ID)
	}

	// Advance past lease expiry without any heartbeat and run Sweep.
	if first.Run.LeaseExpiresAt == nil {
		t.Fatal("first merge lease has no LeaseExpiresAt")
	}
	ff.clock.at = first.Run.LeaseExpiresAt.Add(time.Second)
	check(t, ff.svc.Sweep(ctx))

	// The first merge is now lease_lost; the waiting second merge leases next.
	expired := ff.db.tx.runs[firstRun.ID]
	if expired.EndedAt == nil || expired.Outcome == nil || *expired.Outcome != domain.RunLeaseLost {
		t.Fatalf("first merge after expiry = %+v, want lease_lost", expired)
	}
	second := pullMerge()
	if !second.Leased || second.Run == nil || second.Run.ID != secondRun.ID {
		t.Fatalf("after expiry, pull = %+v, want second merge %s", second, secondRun.ID)
	}
}

// An external publication holds the repository only while its merge run is leased. Once the
// change is submitted and the run ends, other merges of that repository proceed while the first
// item waits on the external system (SPEC §4.9, §12.4).
func TestSubmittedChangeDoesNotHoldMerges(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ff.svc.(*service).steering = steer.New(ff.ids)
	ctx := t.Context()
	const target = "example.invalid/alice/project:main"
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Rev: 1, Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + target}}}}
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
		AllowedRepos: []domain.ID{"repo-1"},
	}))(t)

	alice, aliceRun := seedMergeReady(t, ff, "alice", "pkg/alice.go", ff.clock.at)
	_, bobRun := seedMergeReady(t, ff, "bob", "pkg/bob.go", ff.clock.at.Add(time.Second))

	pullMerge := func() PullLeaseResult {
		t.Helper()
		return unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{
			NodeID: ff.node.ID,
		}))(t)
	}

	first := pullMerge()
	if !first.Leased || first.Run == nil || first.Run.ID != aliceRun.ID {
		t.Fatalf("first lease = %+v, want %s", first, aliceRun.ID)
	}
	// While alice's merge run is still leased, bob's merge waits.
	if blocked := pullMerge(); blocked.Leased {
		t.Fatalf("bob leased %s while alice's merge was still running", blocked.Run.ID)
	}

	// Alice submits the external change and ends its merge run.
	op := domain.SideEffectOpID(alice.ID, alice.Intent.Rev, domain.ActionMerge, target)
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{
		OpID: op, DossierID: alice.ID, RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch,
		IntentRev: alice.Intent.Rev, Action: domain.ActionMerge, Target: target,
		Irreversible: true, State: domain.SideEffectRequested, RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at,
		LeaseNonceHash: dispatch.LeaseNonceHash(first.LeaseNonce), NodeID: ff.node.ID,
	})
	req := steer.Request{
		DossierID: alice.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr("Please note the publication date")},
	}
	kept := unwrap(ff.svc.ApplySteer(ctx, owner, req))(t)
	equal(t, "message kept while publication starts", kept.DeliveryTakenBack, false)
	equal(t, "merge keeps its lease", ff.db.tx.runs[first.Run.ID].LeaseEpoch, first.Run.LeaseEpoch)
	req.Payload.Rework = true
	if _, err := ff.svc.ApplySteer(ctx, owner, req); err == nil || !strings.Contains(err.Error(), "teuet reopen") {
		t.Fatalf("rework during publication = %v, want reopen guidance", err)
	}
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: op, RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, LeaseNonce: first.LeaseNonce,
		State: domain.SideEffectSubmitted, ResultRef: "change-1",
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, actorFor(*first.Run), RunReceipt{
		RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured),
	}))(t)

	// Alice now waits on the external system; bob's merge leases immediately.
	equal(t, "alice waits externally", ff.dossier(alice.ID).WaitingOn, domain.WaitExternal)
	second := pullMerge()
	if !second.Leased || second.Run == nil || second.Run.ID != bobRun.ID {
		t.Fatalf("bob pull after alice submitted = %+v, want %s", second, bobRun.ID)
	}
}

// Five stale-base rejections open no question, park nothing, record no environment-failure
// streak, and leave the merge queued every time regardless of whether the node reports the
// receipt as failure (current node) or environment (older node). A genuine environment failure
// without a stale_base rejection for its own run still counts toward the streak even after an
// earlier run of the item hit stale_base (SPEC §4.9).
func TestStaleBaseNeverStopsMerges(t *testing.T) {
	setup := func(t *testing.T) (*fleetFixture, domain.Dossier) {
		t.Helper()
		ff := newFleetFixture(t)
		ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
		ctx := t.Context()
		ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Rev: 1}}
		unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
			AllowedRepos: []domain.ID{"repo-1"},
		}))(t)
		d, _ := seedMergeReady(t, ff, "alice", "pkg/alice.go", ff.clock.at)
		return ff, d
	}

	queuedMergeRuns := func(ff *fleetFixture, dossierID domain.ID) (n int) {
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunMerge && run.DossierID != nil && *run.DossierID == dossierID && run.EndedAt == nil {
				n++
			}
		}
		return n
	}

	leaseNextMerge := func(t *testing.T, ff *fleetFixture) (domain.Run, string) {
		t.Helper()
		res := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{
			NodeID: ff.node.ID,
		}))(t)
		if !res.Leased || res.Run == nil {
			t.Fatalf("PullLease did not lease a merge run: %+v", res)
		}
		return *res.Run, res.LeaseNonce
	}

	recordStaleBase := func(t *testing.T, ff *fleetFixture, d domain.Dossier, run domain.Run, nonce string, round int) {
		t.Helper()
		ctx := t.Context()
		base := strings.Repeat("a", 40)
		opID := domain.Hash(strings.Repeat(string(rune('a'+round)), 64))
		put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: opID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: nonce,
			State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonStaleBase,
		}))(t)
	}

	for _, errClass := range []string{"failure", "environment"} {
		t.Run("receipt_"+errClass, func(t *testing.T) {
			ff, d := setup(t)
			ctx := t.Context()

			for round := 0; round < 5; round++ {
				run, nonce := leaseNextMerge(t, ff)
				recordStaleBase(t, ff, d, run, nonce, round)
				unwrap(ff.svc.RecordReceipt(ctx, actorFor(run), RunReceipt{
					RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed,
					ErrorClass: errClass, ErrorMessage: "merge target advanced past delivery base",
				}))(t)

				d = ff.dossier(d.ID)
				equal(t, "item stays delivered", d.State, domain.DossierDelivered)
				if d.WaitingOn == domain.WaitHuman {
					t.Fatalf("round %d: stale base held item on human", round)
				}
				if len(d.Attempts) != 0 {
					t.Fatalf("round %d: stale base recorded %d attempts, want 0", round, len(d.Attempts))
				}
				if asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t); len(asks) != 0 {
					t.Fatalf("round %d: stale base opened asks %+v, want none", round, asks)
				}
				if n := queuedMergeRuns(ff, d.ID); n != 1 {
					t.Fatalf("round %d: want 1 queued merge run, got %d", round, n)
				}
			}
		})
	}

	t.Run("environment_without_stale_base_still_counts", func(t *testing.T) {
		ff, d := setup(t)
		ctx := t.Context()

		// Seed one earlier environment failure on the item so we can verify both that
		// stale_base does not extend the streak and that two subsequent genuine merge
		// environment failures extend it to the 3-failure parking threshold.
		envFC := domain.FailureEnvironment
		d.Attempts = []domain.Attempt{{
			AttemptNo: 1, IntentRev: d.Intent.Rev, FailureClass: &envFC,
			Verification: domain.Verification{Result: domain.VerificationFail},
		}}
		put(&ff.db.tx.dossiers, d.ID, d)

		// An earlier merge run hits stale_base with an environment receipt: free retry,
		// streak unchanged at 1.
		run, nonce := leaseNextMerge(t, ff)
		recordStaleBase(t, ff, d, run, nonce, 0)
		unwrap(ff.svc.RecordReceipt(ctx, actorFor(run), RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: "environment", ErrorMessage: "merge target advanced past delivery base",
		}))(t)
		d = ff.dossier(d.ID)
		equal(t, "after stale base item stays delivered", d.State, domain.DossierDelivered)
		equal(t, "after stale base attempts unchanged", len(d.Attempts), 1)
		equal(t, "after stale base merge stays queued", queuedMergeRuns(ff, d.ID), 1)

		// Subsequent runs fail with genuine environment errors (no stale_base recorded for
		// those runs): the earlier stale_base does not excuse them, and the streak reaches
		// 3 and parks the item.
		for round := 1; round <= 2; round++ {
			run, _ = leaseNextMerge(t, ff)
			unwrap(ff.svc.RecordReceipt(ctx, actorFor(run), RunReceipt{
				RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed,
				ErrorClass: "environment", ErrorMessage: "git binary failed on node",
			}))(t)
			d = ff.dossier(d.ID)
			equal(t, "environment attempt count", len(d.Attempts), 1+round)
			last := d.Attempts[len(d.Attempts)-1]
			if last.FailureClass == nil || *last.FailureClass != domain.FailureEnvironment {
				t.Fatalf("round %d: last attempt failure class = %v, want environment", round, last.FailureClass)
			}
			if round == 1 {
				equal(t, "not parked before threshold", d.State, domain.DossierDelivered)
			} else {
				equal(t, "parked on third consecutive environment failure", d.State, domain.DossierParked)
			}
		}
	})
}
