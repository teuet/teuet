package kernel

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func spotCheckFixture(t *testing.T, rate float64) (*fixture, domain.DossierDraft) {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	ids := &sequentialIDs{}
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	cfg := Config{LocalExecutor: &LocalExecutor{NodeID: "node", Runtime: "local", CostCap: 20}}
	if rate != 0 {
		cfg.PolicyPackVer = "policy-v1"
		check(t, db.Update(ctx, func(tx store.Tx) error {
			for i, value := range []float64{rate, 0.1} {
				label := []string{"policy-v1", "policy-v2"}[i]
				payload, err := json.Marshal(domain.PolicyPackPayload{Thresholds: domain.PolicyThresholds{SpotCheckRate: value}})
				if err != nil {
					return err
				}
				policy := domain.GenomeVersion{
					Track: domain.TrackPolicyPack, Version: int64(i + 1), Label: label, SHA256: domain.SHA256Hex(payload),
					PayloadJSON: string(payload), DiffJSON: "{}", CreatedBy: l0, CreatedAt: clock.at, Active: true,
				}
				if err := tx.InsertGenomeVersion(ctx, policy, processorEvent(ids, domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(label), nil, clock.at)); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	svc := New(db, clock, ids, cfg, steer.New(ids), nil)
	objective := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, objective.ID, "Meet acceptance"))(t)
	f := &fixture{t: t, store: db, clock: clock, svc: svc, kr: kr}
	draft := f.draft()
	draft.Weight = domain.WeightLight
	draft.Intent.Acceptance = []domain.Check{{ID: "sample", Kind: domain.CheckSpotCheck, Spec: "Inspect the output", Required: true}}
	return f, draft
}

func sampleRows(f *fixture, kind domain.EventKind) []domain.AuditRow {
	f.t.Helper()
	return unwrap(f.svc.Audit(f.t.Context(), store.AuditFilter{Kinds: []domain.EventKind{kind}}))(f.t)
}

func TestSpotCheckWaitsForAllSamplesAndConfirmsBatch(t *testing.T) {
	f, draft := spotCheckFixture(t, 0)
	ctx := t.Context()
	deliver := func(draft domain.DossierDraft) domain.Dossier {
		return f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t))
	}
	var batch []domain.ID
	for range 6 {
		batch = append(batch, deliver(draft).ID)
	}
	probe := draft
	probe.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "Measure the output", Required: true}}
	probeID := deliver(probe).ID
	human := draft
	human.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckHuman, Spec: "Individually review the output", Required: true}}
	humanID := deliver(human).ID
	other := draft
	other.KRID = unwrap(f.svc.CreateKeyResult(ctx, owner, f.kr.ObjectiveID, "Other result"))(t).ID
	otherID := deliver(other).ID

	f.clock.at = f.clock.at.Add(24*time.Hour - time.Microsecond)
	check(t, f.svc.Sweep(ctx))
	equal(t, "window still open", len(sampleRows(f, domain.EventSpotCheckBatchSampled)), 0)
	f.clock.at = f.clock.at.Add(time.Microsecond)
	nextWindow := deliver(draft)
	check(t, f.svc.Sweep(ctx))
	check(t, f.svc.Sweep(ctx))
	rows := sampleRows(f, domain.EventSpotCheckBatchSampled)
	equal(t, "one round per result", len(rows), 2)
	equal(t, "other result minimum sample", rows[1].Detail.SpotCheck.Members[0].AskID != "", true)
	members := rows[0].Detail.SpotCheck.Members
	equal(t, "default rate", rows[0].Detail.SpotCheck.Rate, 0.2)
	equal(t, "batch membership", len(members), 6)
	var asks []domain.ID
	for _, member := range members {
		if member.AskID != "" {
			asks = append(asks, member.AskID)
		}
	}
	equal(t, "sample size rounds up", len(asks), 2)
	approval := verdict(f.dossier(members[0].DossierID), "sample-approve", domain.DecisionApprove)
	approval.AskID = &asks[0]
	peer := domain.Principal{ID: "peer", Kind: domain.PrincipalHuman}
	_, err := f.svc.RecordVerdict(ctx, peer, approval)
	equal(t, "only addressee may approve", errors.Is(err, ErrForbidden), true)
	v := unwrap(f.svc.RecordVerdict(ctx, owner, approval))(t)
	equal(t, "approval is solicited", v.Unsolicited, false)
	for _, id := range batch {
		equal(t, "one approval leaves delivery pending", f.dossier(id).State, domain.DossierDelivered)
	}
	answer := AskAnswer{AskID: asks[1], Option: "approve"}
	for range 2 {
		closed := unwrap(f.svc.AnswerAsk(ctx, owner, answer))(t)
		equal(t, "inbox approval records a verdict", closed.AnswerVerdict != nil, true)
	}
	equal(t, "approval replay", unwrap(f.svc.RecordVerdict(ctx, owner, approval))(t).ID, v.ID)
	check(t, f.svc.Sweep(ctx))
	equal(t, "confirmed once", len(sampleRows(f, domain.EventSpotCheckBatchConfirmed)), 1)
	for _, id := range batch {
		d := f.dossier(id)
		equal(t, "confirmed", d.State, domain.DossierConfirmed)
		equal(t, "spot-check basis", *d.ConfirmBasis, domain.ConfirmSpotCheck)
	}
	for _, id := range []domain.ID{otherID, probeID, humanID, nextWindow.ID} {
		equal(t, "outside of batch", f.dossier(id).State, domain.DossierDelivered)
	}
}

func TestSpotCheckRejectResamplesAtDoublePinnedRate(t *testing.T) {
	f, draft := spotCheckFixture(t, 0.5)
	ctx := t.Context()
	for range 5 {
		f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t))
	}
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, f.svc.Sweep(ctx))
	first := sampleRows(f, domain.EventSpotCheckBatchSampled)[0]
	equal(t, "rate comes from pin rather than active policy", first.Detail.SpotCheck.Rate, 0.5)
	members := first.Detail.SpotCheck.Members
	rejected := members[0]
	unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: members[1].AskID, Option: "approve"}))(t)
	closed := unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: rejected.AskID, Option: "reject"}))(t)
	equal(t, "rejection records verdict", closed.AnswerVerdict != nil, true)
	equal(t, "rejection runs T5", f.dossier(rejected.DossierID).State, domain.DossierRunning)
	equal(t, "outstanding Ask withdrawn", unwrap(f.svc.Ask(ctx, members[2].AskID))(t).State, domain.AskWithdrawn)
	check(t, f.svc.Sweep(ctx))
	rows := sampleRows(f, domain.EventSpotCheckBatchSampled)
	equal(t, "one retry", len(rows), 2)
	retry := rows[1].Detail.SpotCheck
	equal(t, "retry replaces rejected round", retry.Replaces, first.EventID)
	equal(t, "rate doubles to 100 percent", retry.Rate, 1.0)
	equal(t, "all remaining deliveries resampled", len(retry.Members), 4)
	for _, member := range retry.Members {
		equal(t, "retry requires fresh approval", unwrap(f.svc.Ask(ctx, member.AskID))(t).State, domain.AskOpen)
		unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: member.AskID, Option: "approve"}))(t)
	}
	equal(t, "confirmed retry", len(sampleRows(f, domain.EventSpotCheckBatchConfirmed)), 1)
	equal(t, "rejected delivery excluded", f.dossier(rejected.DossierID).State, domain.DossierRunning)
}

func TestSpotCheckFencesStaleDeliveryAndRechecksDependencies(t *testing.T) {
	f, draft := spotCheckFixture(t, 0)
	ctx := t.Context()
	for range 2 {
		f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t))
	}
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, f.svc.Sweep(ctx))
	sampled := sampleRows(f, domain.EventSpotCheckBatchSampled)[0].Detail.SpotCheck.Members[0]
	revised := draft.Intent
	revised.Goal = "Deliver the revised fixture"
	f.steer(f.dossier(sampled.DossierID), domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &revised})
	_, err := f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: sampled.AskID, Option: "approve"})
	equal(t, "old Ask cannot approve new intent", errors.Is(err, store.ErrConflict), true)
	check(t, f.svc.Sweep(ctx))
	equal(t, "stale Ask withdrawn", unwrap(f.svc.Ask(ctx, sampled.AskID))(t).State, domain.AskWithdrawn)
	member := sampleRows(f, domain.EventSpotCheckBatchSampled)[1].Detail.SpotCheck.Members[0]
	d := f.dossier(member.DossierID)
	d = unwrap(f.svc.SetDependencies(ctx, owner, d.ID, d.Rev, []domain.ID{"unconfirmed"}))(t)
	unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: member.AskID, Option: "approve"}))(t)
	d = f.dossier(d.ID)
	equal(t, "new dependency holds T4", d.State, domain.DossierDelivered)
	unwrap(f.svc.SetDependencies(ctx, owner, d.ID, d.Rev, nil))(t)
	check(t, f.svc.Sweep(ctx))
	equal(t, "pending approved batch confirms when ready", f.dossier(d.ID).State, domain.DossierConfirmed)
}
