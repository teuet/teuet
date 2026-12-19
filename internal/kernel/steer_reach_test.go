package kernel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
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
	// No Audit processor: these tests only care about the worker lease path, and a deterministic
	// random_sample audit trigger landing on the fixture dossier would otherwise steal the lease
	// this fixture expects to go to a worker.
	cfg := NewFleetConfig(db, clock, ids, nil, 0)
	cfg.Audit = nil
	svc := New(db, clock, ids, cfg, steer.New(ids), nil)

	o := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Meet acceptance"))(t)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("steer-reach-node-token")), Runtimes: []string{"test"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"test-model"},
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
	deliverable := artifact(domain.ArtifactDeployReceipt, string(run.ID))
	unwrap(svc.RecordReceipt(ctx, actorFor(run), receipt(run, deliverable)))(t)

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
