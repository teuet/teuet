package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// insertCancelledDossier inserts a bare, already-cancelled dossier directly (bypassing
// CreateDossier) purely so EventDefectReported rows have a dossier row to satisfy the audit
// table's foreign key. Cancelled is terminal, so it never attracts a worker dispatch and cannot
// interfere with the proposer runs this test leases.
func insertCancelledDossier(t *testing.T, db store.Database, ids domain.IDGenerator, krID domain.ID, at time.Time, required ...string) domain.ID {
	t.Helper()
	id := ids.NewID()
	d := domain.Dossier{
		ID: id, KRID: krID, Owner: owner.ID, Rev: 1,
		Intent: domain.Intent{
			Rev: 1, SHA256: domain.Hash(strings.Repeat("a", 64)),
			IntentDraft: domain.IntentDraft{Goal: "Deliver " + string(id)},
		},
		State: domain.DossierCancelled, WaitingOn: domain.WaitNone, RequiredCapabilities: required,
		CreatedBy: owner, CreatedAt: at, LastEventAt: at,
	}
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: at}
		ev := c.event(domain.EventDossierCreated, domain.EntityDossier, id, &id)
		rev := d.Rev
		ev.DossierRev = &rev
		return tx.InsertDossier(t.Context(), d, ev)
	}))
	return id
}

// reportEscapedDefect appends a raw EventDefectReported row for dossierID, the same signal
// CollectSignals clusters into SignalEscapedDefect (SPEC §6.2, §13.1). It bypasses ReportDefect's
// confirmed-dossier requirement so the test can build a signal cluster without a full worker/
// review/confirm lifecycle: collectSignals reads escaped defects straight off the audit log.
func reportEscapedDefect(t *testing.T, db store.Database, ids domain.IDGenerator, dossierID domain.ID, at time.Time) {
	t.Helper()
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: at}
		return tx.AppendEvent(t.Context(), c.event(domain.EventDefectReported, domain.EntityDossier, dossierID, &dossierID))
	}))
}

// A proposer run whose output fails to decode counts as an attempt for its signal fingerprint:
// after proposerDecodeFailureLimit failed decodes the fingerprint is declined (no immediate
// re-queue) until its signal set changes (SPEC §1.4, §6.3, §6.9). Without this, a brief the
// model can never satisfy keeps going back to a strong model. After any failure nothing is
// queued for an hour, not even for new evidence.
func TestProposerDecodeFailuresStopRequeue(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)

	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-1", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-secret")),
		AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{"repo-1"}, Runtimes: []string{"fake"},
	}))(t)
	nodeAct := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	probe := func() {
		t.Helper()
		unwrap(svc.ReportProbe(ctx, nodeAct, ReportProbeRequest{
			PoolID: "pool-strong", NodeID: node.ID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
		}))(t)
	}
	probe()

	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	d1 := insertCancelledDossier(t, db, ids, kr.ID, clock.at)
	d2 := insertCancelledDossier(t, db, ids, kr.ID, clock.at)
	d3 := insertCancelledDossier(t, db, ids, kr.ID, clock.at)

	// 3 escaped-defect occurrences across 2 dossiers meets the >=3 occurrences, >=2 dossiers
	// trigger threshold (SPEC §6.3) and clusters into one signal (one proposer fingerprint).
	reportEscapedDefect(t, db, ids, d1, clock.at.Add(-3*time.Minute))
	reportEscapedDefect(t, db, ids, d2, clock.at.Add(-2*time.Minute))
	reportEscapedDefect(t, db, ids, d1, clock.at.Add(-time.Minute))

	failDecode := func(leased PullLeaseResult) {
		t.Helper()
		unwrap(svc.RecordReceipt(ctx, nodeAct, RunReceipt{
			RunID: leased.Run.ID, LeaseEpoch: leased.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: "failure",
			ErrorMessage: "decode proposer output: json: cannot unmarshal string into Go struct " +
				"field ProposalDraft.diff of type domain.PolicyDiff",
		}))(t)
	}
	leaseAndFailDecode := func() domain.ID {
		t.Helper()
		check(t, svc.Sweep(ctx))
		leased := unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: node.ID}))(t)
		if !leased.Leased || leased.Run.Role != domain.RunProposer {
			t.Fatalf("expected a queued proposer run, got %+v", leased)
		}
		failDecode(leased)
		return leased.Run.ID
	}

	// waitOut shows that nothing is queued until an hour after the failure.
	waitOut := func() {
		t.Helper()
		runs := countProposerRuns(t, db)
		check(t, svc.Sweep(ctx))
		clock.at = clock.at.Add(time.Hour - time.Second)
		check(t, svc.Sweep(ctx))
		equal(t, "proposer runs within an hour of a failure", countProposerRuns(t, db), runs)
		clock.at = clock.at.Add(time.Second)
		probe()
	}

	first := leaseAndFailDecode()
	waitOut()
	second := leaseAndFailDecode()
	if first == second {
		t.Fatalf("expected two distinct proposer runs, got the same run twice: %s", first)
	}

	waitOut()

	// A third sweep must not queue a third proposer run for the same fingerprint: 2 failed
	// decodes already counted as 2 attempts against proposerDecodeFailureLimit.
	check(t, svc.Sweep(ctx))
	leased := unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: node.ID}))(t)
	if leased.Leased {
		t.Fatalf("expected no third proposer run to be queued after 2 failed decodes, got %+v", leased.Run)
	}
	proposerRuns := countProposerRuns(t, db)
	equal(t, "proposer runs stay at 2 once the fingerprint is declined", proposerRuns, 2)

	// Changing the signal set (a third dossier's escaped defect broadens the cluster) produces
	// a new fingerprint, which is not yet declined, so the next sweep queues again.
	reportEscapedDefect(t, db, ids, d3, clock.at)
	check(t, svc.Sweep(ctx))
	leased = unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: node.ID}))(t)
	if !leased.Leased || leased.Run.Role != domain.RunProposer {
		t.Fatalf("expected a new proposer run once the signal set changed, got %+v", leased)
	}
	equal(t, "a changed signal set re-queues", countProposerRuns(t, db), 3)

	// New evidence does not shorten the wait after a failure.
	failDecode(leased)
	reportEscapedDefect(t, db, ids, d3, clock.at)
	waitOut()
	check(t, svc.Sweep(ctx))
	equal(t, "new evidence is queued after the wait", countProposerRuns(t, db), 4)
}

func countProposerRuns(t *testing.T, db store.Database) int {
	t.Helper()
	var n int
	check(t, db.View(t.Context(), func(r store.Reader) error {
		runs, err := r.Runs(t.Context(), nil)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.Role == domain.RunProposer {
				n++
			}
		}
		return nil
	}))
	return n
}

// A proposer run belongs to no item, so an item that excludes a runtime stays out of its
// evidence (SPEC §4.3).
func TestProposerEvidenceLeavesOutExcludingItems(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)

	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-1", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-secret")),
		AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{"repo-1"}, Runtimes: []string{"fake"},
	}))(t)
	nodeAct := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: node.ID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)

	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	excluding := insertCancelledDossier(t, db, ids, kr.ID, clock.at, "not:codex")
	alice := insertCancelledDossier(t, db, ids, kr.ID, clock.at)
	bob := insertCancelledDossier(t, db, ids, kr.ID, clock.at)
	for _, id := range []domain.ID{excluding, alice, bob, alice, excluding} {
		reportEscapedDefect(t, db, ids, id, clock.at.Add(-time.Minute))
	}

	check(t, svc.Sweep(ctx))
	leased := unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: node.ID}))(t)
	if !leased.Leased || leased.Run.Role != domain.RunProposer {
		t.Fatalf("expected a queued proposer run, got %+v", leased)
	}
	_, dossiers, _ := strings.Cut(leased.Brief, "dossiers=[")
	dossiers, _, _ = strings.Cut(dossiers, "]")
	if got := strings.Split(dossiers, ","); !slices.Equal(got, []string{string(alice), string(bob)}) {
		t.Fatalf("evidence dossiers = %v, want only %s and %s (not %s)", got, alice, bob, excluding)
	}
}
