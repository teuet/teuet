package kernel

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

// newSteerReachFixture builds a full kernel+dispatch wiring on a real sqlite ledger, with a
// single node ready to lease work, so a steer's effect on the active run and on the very next
// rendered lease brief can be observed end to end rather than through a fake store.
func newSteerReachFixture(t *testing.T, at time.Time) (Service, store.Database, domain.KeyResult, domain.Node, domain.Principal) {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: at}
	ids := &sequentialIDs{}
	cfg := Config{Audit: testutil.QuietAudit{Engine: audit.New(ids)}}
	svc := New(db, clock, ids, cfg, steer.New(ids), nil)

	o := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Meet acceptance"))(t)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("steer-reach-node-token")), Runtimes: []string{"test"},
		QuotaSharing: domain.QuotaTeamPool, AcceptFrom: []domain.ID{"team"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"strong", "test-model"},
	}))(t)
	unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	return svc, db, kr, node, nodeActor
}

func runsFor(t *testing.T, db store.Database, dossierID domain.ID) []domain.Run {
	t.Helper()
	var out []domain.Run
	check(t, db.View(t.Context(), func(r store.Reader) error {
		runs, err := r.Runs(t.Context(), &dossierID)
		out = runs
		return err
	}))
	return out
}

func rejectWorkerForApproachSteer(t *testing.T, svc Service, kr domain.KeyResult, node domain.Principal, author domain.Principal) domain.Dossier {
	t.Helper()
	ctx := t.Context()
	d := unwrap(svc.CreateDossier(ctx, author, domain.DossierDraft{
		KRID: kr.ID, Owner: author.ID, Intent: domain.IntentDraft{Goal: "Fix a write path"},
	}))(t)
	return failWorkerForApproachSteer(t, svc, node, d)
}

func failWorkerForApproachSteer(t *testing.T, svc Service, node domain.Principal, d domain.Dossier) domain.Dossier {
	t.Helper()
	ctx := t.Context()
	check(t, svc.Sweep(ctx))
	for range 2 { // the first stop resumes, the second wakes L2
		worker := unwrap(svc.PullLease(ctx, node, PullLeaseRequest{NodeID: node.ID}))(t)
		equal(t, "original worker leased", worker.Leased, true)
		equal(t, "original role", worker.Run.Role, domain.RunWorker)
		equal(t, "original dossier", *worker.Run.DossierID, d.ID)
		unwrap(svc.RecordReceipt(ctx, node, RunReceipt{
			RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunFailed,
		}))(t)
	}
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "waiting for L2", d.WaitingOn, domain.WaitL2)
	return d
}

func pendingApproachWakes(t *testing.T, db store.Database) []domain.WakeTrigger {
	t.Helper()
	var triggers []domain.WakeTrigger
	check(t, db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = r.WakeTriggers(t.Context(), "", true)
		return err
	}))
	return triggers
}

func TestApproachSteerReplacesPendingL2Wake(t *testing.T) {
	for _, name := range []string{"pending", "leased", "revised_intent"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			svc, db, kr, _, node := newSteerReachFixture(t, time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC))
			alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
			d := rejectWorkerForApproachSteer(t, svc, kr, node, alice)
			equal(t, "pending wake before steer", len(pendingApproachWakes(t, db)), 1)
			baseRev := d.Rev
			var coordinator PullLeaseResult
			if name != "pending" {
				clock := svc.(*service).clock.(*manualClock)
				clock.at = clock.at.Add(coord.CoalesceWindow)
				check(t, svc.Sweep(ctx))
				coordinator = unwrap(svc.PullLease(ctx, node, PullLeaseRequest{NodeID: node.ID}))(t)
				equal(t, "coordinator leased", coordinator.Leased, true)
				equal(t, "coordinator role", coordinator.Run.Role, domain.RunCoordinator)
			}
			if name == "revised_intent" {
				oldIntentRev := d.Intent.Rev
				revised := unwrap(svc.ApplySteer(ctx, alice, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
					Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Fix the write path and preserve existing reads"}},
				}))(t)
				equal(t, "intent steer applied", revised.Outcome, steer.Applied)
				d = unwrap(svc.Dossier(ctx, d.ID))(t)
				equal(t, "intent revised", d.Intent.Rev, oldIntentRev+1)
				d = failWorkerForApproachSteer(t, svc, node, d)
				pending := pendingApproachWakes(t, db)
				equal(t, "new wake pending", len(pending), 1)
				equal(t, "wake matches revised intent", pending[0].IntentRev, d.Intent.Rev)
			}

			const approach = "Replace the shared writer with a single transaction"
			steered := unwrap(svc.ApplySteer(ctx, alice, steer.Request{
				DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
				Payload: domain.SteerPayload{Approach: ptr(approach)},
			}))(t)
			equal(t, "steer applied", steered.Outcome, steer.Applied)
			got := unwrap(svc.Dossier(ctx, d.ID))(t)
			equal(t, "waiting cleared", got.WaitingOn, domain.WaitNone)
			equal(t, "approach saved", got.Approach, approach)
			equal(t, "rework charged", got.ReworkCount, d.ReworkCount+1)
			equal(t, "no pending wakes", len(pendingApproachWakes(t, db)), 0)

			if coordinator.Leased {
				result := unwrap(svc.ApplyCoordinatorDecision(ctx, node, ApplyCoordinatorDecisionRequest{
					RunID: coordinator.Run.ID, LeaseEpoch: coordinator.Run.LeaseEpoch,
					Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: baseRev, Decision: domain.CoordRedesign, Brief: "Use a different approach"},
				}))(t)
				equal(t, "coordinator decision is stale", result.StaleBaseRev, true)
				equal(t, "coordinator decision rejected", result.Applied, false)
				equal(t, "stale reply creates no wake", len(pendingApproachWakes(t, db)), 0)
				after := unwrap(svc.Dossier(ctx, d.ID))(t)
				equal(t, "stale reply leaves approach in place", after.Approach, approach)
				equal(t, "stale reply leaves wait cleared", after.WaitingOn, domain.WaitNone)
				unwrap(svc.RecordReceipt(ctx, node, RunReceipt{
					RunID: coordinator.Run.ID, LeaseEpoch: coordinator.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
				}))(t)
				equal(t, "resolved wake stays retired", len(pendingApproachWakes(t, db)), 0)
			}

			worker := unwrap(svc.PullLease(ctx, node, PullLeaseRequest{NodeID: node.ID}))(t)
			equal(t, "replacement worker leased without sweep", worker.Leased, true)
			equal(t, "replacement worker role", worker.Run.Role, domain.RunWorker)
			equal(t, "replacement provenance", *worker.Run.Provenance, domain.RunFromSteer)
			if !strings.Contains(worker.Brief, approach) {
				t.Fatalf("replacement brief missing steered approach: %q", worker.Brief)
			}
		})
	}
}

func TestApproachSteerKeepsOtherShardTriggers(t *testing.T) {
	ctx := t.Context()
	svc, db, kr, _, node := newSteerReachFixture(t, time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC))
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	a := rejectWorkerForApproachSteer(t, svc, kr, node, alice)
	b := rejectWorkerForApproachSteer(t, svc, kr, node, bob)
	before := pendingApproachWakes(t, db)
	equal(t, "both wakes pending", len(before), 2)
	equal(t, "same shard", before[0].ShardKey, before[1].ShardKey)
	for _, trigger := range before {
		if trigger.DossierID == b.ID {
			before = []domain.WakeTrigger{trigger}
			break
		}
	}
	result := unwrap(svc.ApplySteer(ctx, alice, steer.Request{
		DossierID: a.ID, BaseRev: &a.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("Use a single transaction")},
	}))(t)
	equal(t, "steer applied", result.Outcome, steer.Applied)
	after := pendingApproachWakes(t, db)
	equal(t, "one wake remains", len(after), 1)
	equal(t, "Bob's wake is unchanged", after[0], before[0])
	equal(t, "Bob still waits on L2", unwrap(svc.Dossier(ctx, b.ID))(t).WaitingOn, domain.WaitL2)
}

// TestApproachSteerRevokesActiveWorkerRun proves an approach correction reaches the worker
// already running, not just the next dossier revision: today an approach steer only revokes the
// runs it names in Invalidates, and nothing in the CLI or portal ever sets that field, so the
// active worker keeps executing on the stale approach text until it ends on its own. An approach
// steer (like a goal_acceptance steer already does) must revoke the active worker run and
// re-enqueue the dossier so the very next lease brief carries the correction.
func TestApproachSteerRevokesActiveWorkerRun(t *testing.T) {
	ctx := context.Background()
	svc, db, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC))

	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Fix the write path"}}
	d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "first lease", pull.Leased, true)
	staleRun := *pull.Run
	equal(t, "first lease role", staleRun.Role, domain.RunWorker)

	// An approach correction with no Invalidates named (every real caller today).
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	const newApproach = "Rewrite the write path instead of patching around the race"
	result := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr(newApproach)},
	}))(t)
	equal(t, "steer applied", result.Outcome, steer.Applied)

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "approach updated", d.Approach, newApproach)

	runs := runsFor(t, db, d.ID)
	var revoked *domain.Run
	for i := range runs {
		if runs[i].ID == staleRun.ID {
			revoked = &runs[i]
		}
	}
	if revoked == nil {
		t.Fatalf("stale worker run %s not found among %+v", staleRun.ID, runs)
	}
	if revoked.EndedAt == nil || revoked.Outcome == nil || *revoked.Outcome != domain.RunCancelled {
		t.Fatalf("expected the active worker run revoked (ended, cancelled) by the approach steer, got %+v", *revoked)
	}

	// The dossier is immediately re-leasable, and the new lease brief carries the correction.
	check(t, svc.Sweep(ctx))
	rework := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "rework lease", rework.Leased, true)
	if rework.Run.ID == staleRun.ID {
		t.Fatalf("expected a fresh run, not the revoked one %s", staleRun.ID)
	}
	if !strings.Contains(rework.Brief, newApproach) {
		t.Fatalf("rework worker brief missing the corrected approach; got %q", rework.Brief)
	}
}

// TestInfoNotesAppearInWorkerBrief proves that an info-scope steer (the operator's "append a
// note" action) is not write-only: renderLeaseBrief never reads info steers at all today, so a
// note recorded against a dossier never reaches the worker or reviewer that needs it. The
// dossier's info notes, newest first and capped, must ride along in the rendered lease brief.
func TestInfoNotesAppearInWorkerBrief(t *testing.T) {
	ctx := context.Background()
	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 3, 1, 0, 0, 0, 0, time.UTC))

	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Fix the write path"}}
	d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	const olderNote = "Earlier: the staging DB is read-only until Friday."
	const latestNote = "The customer confirmed the timeout is 30s, not 10s."
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: ptr(olderNote)},
	}))(t)
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: ptr(latestNote)},
	}))(t)

	check(t, svc.Sweep(ctx))
	worker := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "worker lease", worker.Leased, true)
	if !strings.Contains(worker.Brief, latestNote) || !strings.Contains(worker.Brief, olderNote) {
		t.Fatalf("worker brief missing info notes; got %q", worker.Brief)
	}
	if strings.Index(worker.Brief, latestNote) > strings.Index(worker.Brief, olderNote) {
		t.Fatalf("worker brief must list info notes newest first; got %q", worker.Brief)
	}
}

// TestRejectWhileParkedCarriesReasonIntoReworkBrief proves a human reject recorded while a
// dossier is parked is not forgotten on reactivation: reconcile's retained-delivery check only
// restores the dossier when the acceptance decision did not fail, so on the failing path
// (humanReject set) the carry-the-reason step evaluateAcceptance normally runs never fires,
// because by then the dossier's state has already left Delivered. The reject reason must survive
// into the dossier's Approach, and from there into the next rework worker's lease brief.
func TestRejectWhileParkedCarriesReasonIntoReworkBrief(t *testing.T) {
	ctx := context.Background()
	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 4, 1, 0, 0, 0, 0, time.UTC))

	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the change"}}
	d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "first lease", pull.Leased, true)
	run := *pull.Run
	delivered := bundleReceipt(t, run, string(run.ID))
	unwrap(svc.RecordReceipt(ctx, actorFor(run), delivered))(t)

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "delivered before park", d.State, domain.DossierDelivered)

	parked := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
		Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "Hold until the audit finishes"}},
	}))(t)
	equal(t, "park applied", parked.Outcome, steer.Applied)
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "parked", d.State, domain.DossierParked)

	const rejectReason = "The receipt format regressed; restore the handle column before resubmitting."
	rejectReq := verdict(d, "reject-while-parked", domain.DecisionReject)
	rejectReq.Reason = rejectReason
	unwrap(svc.RecordVerdict(ctx, owner, rejectReq))(t)

	// Recording the reject while parked must not yet rewrite Approach (acceptance is only
	// evaluated against a Delivered dossier); the bug this test targets is specifically about
	// what happens to the reason on reactivation, not before it.
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "still parked", d.State, domain.DossierParked)

	reactivated := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerReactivate,
	}))(t)
	equal(t, "reactivate applied", reactivated.Outcome, steer.Applied)

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	if !strings.Contains(d.Approach, rejectReason) {
		t.Fatalf("dossier approach missing reject reason after reactivation; got %q", d.Approach)
	}

	check(t, svc.Sweep(ctx))
	rework := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "rework lease", rework.Leased, true)
	if !strings.Contains(rework.Brief, rejectReason) {
		t.Fatalf("rework worker brief missing reject reason; got %q", rework.Brief)
	}
}

func TestRoutingNowMovesWorkerToPinnedMachine(t *testing.T) {
	ctx := t.Context()
	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC))
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the feature"},
	}))(t)
	check(t, svc.Sweep(ctx))
	first := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	if !first.Leased || first.Run.Role != domain.RunWorker {
		t.Fatal("expected the initial worker lease")
	}
	other := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "second", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte(t.Name())), Runtimes: []string{"test"},
	}))(t)
	otherActor := domain.Principal{ID: other.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, otherActor, ReportProbeRequest{
		NodeID: other.ID, PoolID: "second-pool", Runtime: "test", OK: true, Models: []string{"test-model"},
	}))(t)

	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	result := unwrap(svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Now: true,
		Payload: domain.SteerPayload{RequiredCapabilities: ptr([]string{"machine:" + string(other.ID)})},
	}))(t)
	if result.Outcome != steer.Applied || !slices.Contains(result.EndedRuns, first.Run.ID) {
		t.Fatalf("steer outcome %s, ended runs %v, continuing runs %v; want worker %s ended",
			result.Outcome, result.EndedRuns, result.ContinuingRuns, first.Run.ID)
	}
	next := unwrap(svc.PullLease(ctx, otherActor, PullLeaseRequest{NodeID: other.ID}))(t)
	if !next.Leased || next.Run.DossierID == nil || *next.Run.DossierID != d.ID {
		t.Fatal("the pinned machine did not receive the replacement worker")
	}
}
