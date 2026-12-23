package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/store"
)

func TestReceiptPersistsInstructionDigest(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, ids := &manualClock{at: at}, &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
	run := domain.Run{ID: ids.NewID(), Role: domain.RunProposer, Runtime: "fake", NodeID: "alice", LeaseEpoch: 1, StartedAt: at}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: svc.(*service), tx: tx, ctx: ctx, actor: l0, at: at}
		if err := tx.InsertRun(ctx, run, c.event(domain.EventRunStarted, domain.EntityRun, run.ID, nil)); err != nil {
			return err
		}
		if _, err := c.settleReceipt(run, RunReceipt{Outcome: domain.RunSucceeded, InstructionSurfaceDigest: "reported"}, receiptEvidence{}); err != nil {
			return err
		}
		saved, err := tx.Run(ctx, run.ID)
		if err != nil {
			return err
		}
		equal(t, "persisted execution digest", saved.InstructionSurfaceDigest, "reported")
		return nil
	}))
}

func assertInstructionDeviation(t *testing.T, reading domain.Reading[bool], deviated bool, unavailable string) {
	t.Helper()
	if unavailable != "" {
		if reading.Value != nil || reading.Unavailable != unavailable {
			t.Fatalf("expected unavailable instruction comparison (%s), got %+v", unavailable, reading)
		}
	} else if reading.Value == nil || *reading.Value != deviated || reading.Unavailable != "" {
		t.Fatalf("expected instruction deviation %t, got %+v", deviated, reading)
	}
}

func TestShadowBlocksWhenPoolDigestChanges(t *testing.T) {
	at := time.Date(2030, 9, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	node := domain.Principal{ID: shadowNodeID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, node, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: shadowNodeID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
		OK: true, InstructionSurfaceDigest: "enqueue",
	}))(t)
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
	baseline := insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-time.Minute), nil, nil)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: svc.(*service), ctx: ctx, actor: l0, at: at}
		baseline.PoolID = "pool-strong"
		baseline.InstructionSurfaceDigest = "baseline"
		return tx.UpdateRun(ctx, baseline.LeaseEpoch, baseline, c.event(domain.EventRunCompleted, domain.EntityRun, baseline.ID, &d.ID))
	}))
	p := domain.Proposal{
		ID: ids.NewID(), Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
		Title: "Drift shadow proposal", NamedFailures: []domain.ID{d.ID}, CreatedBy: owner,
		BaseGenomeVer: 1, State: domain.ProposalDraft,
		CreatedAt: at.Add(-time.Minute), UpdatedAt: at.Add(-time.Minute), ExpiresAt: at.Add(72 * time.Hour),
	}
	shadow := domain.Run{
		ID: ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake",
		NodeID: shadowNodeID, PoolID: "pool-strong", PolicyPackVer: "proposal:" + string(p.ID),
		IntentRev: d.Intent.Rev, LeaseEpoch: 1, LeaseExpiresAt: ptr(at.Add(time.Hour)), ReservedCost: 1,
		StartedAt: at, ShadowProposalID: &p.ID, ShadowOfRunID: &baseline.ID,
	}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: svc.(*service), ctx: ctx, actor: l0, at: at}
		if err := tx.InsertProposal(ctx, p, c.event(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil)); err != nil {
			return err
		}
		return tx.InsertRun(ctx, shadow, c.event(domain.EventRunLeased, domain.EntityRun, shadow.ID, &d.ID))
	}))
	obs := unwrap(svc.RecordShadowResult(ctx, node, RecordShadowResultRequest{
		RunID: shadow.ID, LeaseEpoch: shadow.LeaseEpoch,
		Result: evolution.ShadowObservationDraft{InstructionSurfaceDigest: "enqueue", ShadowCost: ptr(1.0)},
	}))(t)
	assertInstructionDeviation(t, obs.InstructionPinDeviation, true, "")
}
