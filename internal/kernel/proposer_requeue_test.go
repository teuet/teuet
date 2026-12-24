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

// A failed proposer run is not repeated for the evidence it saw, however long ago it failed, and
// new evidence starts a run at once.
func TestFailedProposerRunWaitsForNewEvidence(t *testing.T) {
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
	lease := func() PullLeaseResult {
		t.Helper()
		check(t, svc.Sweep(ctx))
		leased := unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: node.ID}))(t)
		if !leased.Leased || leased.Run.Role != domain.RunProposer {
			t.Fatalf("expected a queued proposer run, got %+v", leased)
		}
		return leased
	}
	failDecode(lease())
	clock.at = clock.at.Add(3 * time.Hour)
	probe()
	check(t, svc.Sweep(ctx))
	equal(t, "no second run for the same evidence", countProposerRuns(t, db), 1)

	reportEscapedDefect(t, db, ids, d3, clock.at)
	second := lease()
	if !strings.Contains(second.Brief, "failed: decode proposer output") {
		t.Fatalf("brief lacks what the first run came to:\n%s", second.Brief)
	}
	failDecode(second)
	reportEscapedDefect(t, db, ids, d3, clock.at)
	lease()
	equal(t, "new evidence needs no wait", countProposerRuns(t, db), 3)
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
