package kernel

import (
	"reflect"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

type reclaimEnv struct {
	*fixture
	live, quarantine cas.Store
	start            time.Time
}

func newReclaimEnv(t *testing.T) *reclaimEnv {
	t.Helper()
	live := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	quarantine := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
	db := retentionLedger(t)
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{CAS: live, Quarantine: quarantine,
		LocalExecutor: &LocalExecutor{NodeID: "node", Runtime: "local", CostCap: 20}}, steer.New(ids), nil)
	o := unwrap(svc.CreateObjective(t.Context(), owner, "Objective", 2))(t)
	kr := unwrap(svc.CreateKeyResult(t.Context(), owner, o.ID, "Result"))(t)
	return &reclaimEnv{fixture: &fixture{t: t, clock: clock, svc: svc, kr: kr}, live: live, quarantine: quarantine, start: clock.at}
}

// cancelledWithLog delivers a log on a dossier and cancels it, leaving the log unreferenced.
func (e *reclaimEnv) cancelledWithLog(text string) domain.Artifact {
	log := unwrap(e.live.Put(e.t.Context(), domain.ArtifactLog, 1, "", []byte(text)))(e.t)
	d := e.create()
	run := e.start2(d)
	req := receipt(run, unwrap(e.live.Put(e.t.Context(), domain.ArtifactDeployReceipt, 1, "", []byte(run.ID)))(e.t))
	req.Artifacts = append(req.Artifacts, log)
	unwrap(e.svc.RecordReceipt(e.t.Context(), actorFor(run), req))(e.t)
	e.steer(e.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
	return log
}

func (e *reclaimEnv) start2(d domain.Dossier) domain.Run { return e.fixture.start(d, domain.RunWorker) }

func (e *reclaimEnv) plan() domain.ReclaimPlan {
	return unwrap(e.svc.ReclaimPlan(e.t.Context()))(e.t)
}

func planRefs(p domain.ReclaimPlan) map[string]bool {
	refs := map[string]bool{}
	for _, c := range p.Candidates {
		refs[c.Ref] = true
	}
	return refs
}

func TestReclaimArtifactsQuarantineNotDelete(t *testing.T) {
	ctx := t.Context()
	e := newReclaimEnv(t)
	unref := e.cancelledWithLog("unreferenced log")
	held := e.cancelledWithLog("log cited by an open ask")
	other := e.create()
	unwrap(e.svc.OpenAsk(ctx, owner, AskRequest{Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{other.ID},
		Question: "Review " + held.CASRef, Deadline: new(e.start.Add(2 * cas.RetentionEvidence))}))(t)
	late := e.cancelledWithLog("log that gains a reference after planning")

	e.clock.at = e.start.Add(cas.RetentionLogs)
	plan := e.plan()
	refs := planRefs(plan)
	if !refs[string(unref.SHA256)] || !refs[string(late.SHA256)] || refs[string(held.SHA256)] {
		t.Fatalf("plan must propose unreferenced logs and never the referenced one: %+v", plan.Candidates)
	}
	if !reflect.DeepEqual(plan, e.plan()) {
		t.Fatal("plan is not a deterministic function of ledger facts")
	}

	// (4) a candidate that became referenced between plan and apply is skipped.
	unwrap(e.svc.OpenAsk(ctx, owner, AskRequest{Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{other.ID},
		Question: "Now review " + late.CASRef, Deadline: new(e.start.Add(2 * cas.RetentionEvidence))}))(t)
	res := unwrap(e.svc.ApplyReclaim(ctx, owner, []string{string(unref.SHA256), string(late.SHA256)}))(t)
	if len(res.Quarantined) != 1 || res.Quarantined[0].SHA256 != unref.SHA256 || len(res.Skipped) != 1 || res.Skipped[0].Ref != string(late.SHA256) {
		t.Fatalf("apply result: %+v", res)
	}
	if _, err := e.live.Get(ctx, late.SHA256); err != nil {
		t.Fatalf("a candidate that became referenced must stay in the CAS: %v", err)
	}

	// (3) quarantine moved the bytes, wrote a receipt, and hard-deleted nothing.
	receipt := res.Quarantined[0]
	if receipt.Location == "" || receipt.Restore == "" || !receipt.GraceUntil.After(receipt.QuarantinedAt) {
		t.Fatalf("incomplete restoration receipt: %+v", receipt)
	}
	if _, err := e.live.Get(ctx, unref.SHA256); err == nil {
		t.Fatal("quarantined bytes must leave the live CAS")
	}
	if _, err := e.quarantine.Get(ctx, unref.SHA256); err != nil {
		t.Fatalf("quarantined bytes must exist in quarantine: %v", err)
	}
	if after := e.plan(); planRefs(after)[string(unref.SHA256)] || len(after.Quarantined) != 1 || after.Quarantined[0] != receipt {
		t.Fatalf("plan after apply: %+v", after)
	}

	// Purge is irreversible: refused inside the grace window and for non-planners.
	if err := e.svc.PurgeQuarantined(ctx, owner, unref.SHA256); err == nil {
		t.Fatal("purge inside the grace window must be refused")
	}
	if err := e.svc.PurgeQuarantined(ctx, l0, unref.SHA256); err == nil {
		t.Fatal("the kernel must never purge on its own")
	}

	// Restoration returns the exact bytes and starts a fresh window.
	check(t, e.svc.RestoreReclaimed(ctx, owner, unref.SHA256))
	got, err := e.live.Get(ctx, unref.SHA256)
	check(t, err)
	if domain.SHA256Hex(got) != unref.SHA256 || len(e.plan().Quarantined) != 0 || planRefs(e.plan())[string(unref.SHA256)] {
		t.Fatal("restore must return verified bytes and not re-propose them immediately")
	}

	// After the grace window a human may purge a quarantined item.
	e.clock.at = e.clock.at.Add(cas.RetentionLogs)
	res = unwrap(e.svc.ApplyReclaim(ctx, owner, []string{string(unref.SHA256)}))(t)
	e.clock.at = e.clock.at.Add(quarantineGrace)
	check(t, e.svc.PurgeQuarantined(ctx, owner, unref.SHA256))
	if _, err := e.quarantine.Get(ctx, unref.SHA256); err == nil || len(res.Quarantined) != 1 {
		t.Fatal("purge must delete only the quarantined copy after the grace window")
	}
}

func TestReclaimGenomeProposals(t *testing.T) {
	ctx := t.Context()
	e := newReclaimEnv(t)
	insert := func(ver int64, parent, from *int64, active bool, diff string) {
		v := domain.GenomeVersion{Track: domain.TrackPolicyPack, Version: ver, Label: "pack-" + string(rune('0'+ver)),
			SHA256: domain.SHA256Hex([]byte{byte(ver)}), ParentVer: parent, RolledBackFrom: from, Active: active,
			CreatedBy: owner, CreatedAt: e.start, DiffJSON: diff, PayloadJSON: `{}`}
		check(t, e.svc.(*service).db.Update(ctx, func(tx store.Tx) error {
			return tx.InsertGenomeVersion(ctx, v, domain.AuditRow{EventID: domain.ID("g" + v.Label), Kind: domain.EventPolicyPromoted,
				EntityKind: domain.EntityGenome, EntityID: domain.ID(v.Label), Actor: owner, At: e.start})
		}))
	}
	insert(1, nil, nil, false, `{}`)
	insert(2, new(int64(1)), nil, false, `{}`)
	insert(3, new(int64(2)), nil, false, `{}`)
	insert(4, new(int64(3)), new(int64(3)), true, `{"from_ver":3,"rollback_to":2}`)

	e.clock.at = e.start.Add(genomeRetention - time.Second)
	if len(e.plan().Candidates) != 0 {
		t.Fatal("versions inside the retention window must not be proposed")
	}
	e.clock.at = e.start.Add(genomeRetention)
	plan := e.plan()
	if len(plan.Candidates) != 1 || plan.Candidates[0].Ref != "policy_pack/v1" || plan.Candidates[0].Class != domain.ReclaimGenomeVersion {
		t.Fatalf("only v1 is retired, old, inactive and not a rollback target: %+v", plan.Candidates)
	}
	res := unwrap(e.svc.ApplyReclaim(ctx, owner, []string{"policy_pack/v1"}))(t)
	if len(res.Quarantined) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("genome rows are proposal-only: %+v", res)
	}
}
