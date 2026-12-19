package kernel

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/store"
)

func TestInstructionDigestChangeIsPinDeviation(t *testing.T) {
	testInstructionReceipt(t, "changed", true, "")
}

func TestMissingInstructionDigestUnavailable(t *testing.T) {
	testInstructionReceipt(t, "", false, "instruction_digest_unreported")
}

func testInstructionReceipt(t *testing.T, actual string, deviated bool, unavailable string) {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	clock, ids := &manualClock{at: at}, &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
	run := domain.Run{ID: ids.NewID(), Role: domain.RunProposer, Runtime: "fake", NodeID: "node", LeaseEpoch: 1, StartedAt: at}
	check(t, json.Unmarshal([]byte(`{"pinned_instruction_surface_digest":"pinned"}`), &run))
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: svc.(*service), tx: tx, ctx: ctx, actor: l0, at: at}
		if err := tx.InsertRun(ctx, run, c.event(domain.EventRunStarted, domain.EntityRun, run.ID, nil)); err != nil {
			return err
		}
		_, err := c.settleReceipt(run, RunReceipt{Outcome: domain.RunSucceeded, InstructionSurfaceDigest: actual}, receiptEvidence{})
		if err != nil {
			return err
		}
		ev, err := c.receiptCompletion(run)
		if err != nil {
			return err
		}
		var reading domain.Reading[bool]
		for _, change := range ev.Detail.Changes {
			if change.Field == "instruction_pin_deviation" {
				check(t, json.Unmarshal(change.After, &reading))
			}
		}
		assertInstructionDeviation(t, reading, deviated, unavailable)
		saved, err := tx.Run(ctx, run.ID)
		if err != nil {
			return err
		}
		if saved.InstructionSurfaceDigest != actual {
			t.Fatalf("persisted execution digest = %q, want %q", saved.InstructionSurfaceDigest, actual)
		}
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

func TestDeviationAgainstArmPinNotEnqueueDigest(t *testing.T) {
	at := time.Date(2030, 9, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	node := domain.Principal{ID: shadowNodeID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, node, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: shadowNodeID, Runtime: "fake", Models: []string{"strong"},
		OK: true, InstructionSurfaceDigest: "enqueue",
	}))(t)
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
	baseline := insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-time.Minute), nil, nil)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: svc.(*service), ctx: ctx, actor: l0, at: at}
		baseline.InstructionSurfaceDigest = "arm-pin"
		return tx.UpdateRun(ctx, baseline.LeaseEpoch, baseline, c.event(domain.EventRunCompleted, domain.EntityRun, baseline.ID, &d.ID))
	}))
	p := insertShadowProposal(t, db, ids, domain.LayerPolicy, []domain.ID{d.ID}, at.Add(-time.Minute))
	check(t, svc.Sweep(ctx))
	pulled := unwrap(svc.PullLease(ctx, node, PullLeaseRequest{NodeID: shadowNodeID}))(t)
	if pulled.Run == nil || pulled.Run.ShadowProposalID == nil || *pulled.Run.ShadowProposalID != p.ID {
		t.Fatalf("expected a paired shadow lease, got %+v", pulled.Run)
	}
	var result evolution.ShadowObservationDraft
	check(t, json.Unmarshal([]byte(`{"InstructionSurfaceDigest":"enqueue"}`), &result))
	obs := unwrap(svc.RecordShadowResult(ctx, node, RecordShadowResultRequest{
		RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch,
		Result: result,
	}))(t)
	encoded, err := json.Marshal(obs)
	check(t, err)
	var reading struct {
		Deviation domain.Reading[bool] `json:"instruction_pin_deviation"`
	}
	check(t, json.Unmarshal(encoded, &reading))
	assertInstructionDeviation(t, reading.Deviation, true, "")
}
