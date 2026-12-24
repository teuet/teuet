package kernel

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestRemovedWeightAndSpotCheckAreRefused(t *testing.T) {
	f := newFixture(t)
	f.svc.(*service).steering = steer.New(f.ids)
	ctx := t.Context()
	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "was removed") {
			t.Fatalf("%s = %v, want invalid and a sentence that it was removed", name, err)
		}
	}
	for _, weight := range []string{"light", "standard"} {
		draft := f.draft()
		draft.Weight = weight
		_, err := f.svc.CreateDossier(ctx, owner, draft)
		refused("create with weight "+weight, err)
		_, err = f.svc.(*service).CreateObservedDossier(ctx, &f.db.tx, owner, draft, f.clock.at) // a claim
		refused("claim with weight "+weight, err)
	}
	draft := f.draft()
	draft.Intent.Acceptance = []domain.Check{{ID: "sample", Kind: "spot_check", Spec: "Inspect the output", Required: true}}
	_, err := f.svc.CreateDossier(ctx, owner, draft)
	refused("create with spot_check", err)

	d := f.create()
	_, err = f.svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{Intent: &draft.Intent},
	})
	refused("steer to spot_check", err)
	equal(t, "item unchanged", f.dossier(d.ID).Rev, d.Rev)
}

func TestOldLightRowIsAnOrdinaryItem(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.db")
	db := unwrap(store.OpenSQLite(ctx, path))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	raw := unwrap(sql.Open("sqlite", path))(t)
	t.Cleanup(func() { check(t, raw.Close()) })
	clock, ids := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}, &sequentialIDs{}

	payload := `{"thresholds":{"auto_park_days":9,"spot_check_rate":0.5}}`
	check(t, db.Update(ctx, func(tx store.Tx) error {
		return tx.InsertGenomeVersion(ctx, domain.GenomeVersion{
			Track: domain.TrackPolicyPack, Version: 1, Label: "policy-v1", SHA256: domain.SHA256Hex([]byte(payload)),
			PayloadJSON: payload, DiffJSON: "{}", CreatedBy: l0, CreatedAt: clock.at, Active: true,
		}, processorEvent(ids, domain.EventPolicyPromoted, domain.EntityGenome, "policy-v1", nil, clock.at))
	}))
	cfg := NewFleetConfig(db, clock, ids, nil, 0)
	cfg.PolicyPackVer = "policy-v1"
	svc := New(db, clock, ids, cfg, steer.New(ids), nil)
	objective := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, objective.ID, "Meet acceptance"))(t)
	f := &fixture{t: t, store: db, clock: clock, svc: svc, kr: kr}
	unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node")), Runtimes: []string{"test"}}))(t)
	unwrap(svc.ReportProbe(ctx, domain.Principal{ID: "node", Kind: domain.PrincipalNode}, ReportProbeRequest{
		NodeID: "node", PoolID: "pool", Runtime: "test", OK: true, Models: []string{"test-model"},
	}))(t)
	d := f.create()
	unwrap(raw.ExecContext(ctx, `UPDATE dossiers SET weight = 'light',
		acceptance_json = '[{"id":"sample","kind":"spot_check","spec":"Inspect the output","required":true}]'`))(t)

	shown := unwrap(svc.DossierView(ctx, d.ID))(t).Dossier.Intent.Acceptance
	equal(t, "old check is shown", shown[0], domain.Check{ID: "sample", Kind: "spot_check", Spec: "Inspect the output", Required: true})
	d = f.deliver(f.dossier(d.ID))
	var weight string
	check(t, raw.QueryRowContext(ctx, "SELECT weight FROM dossiers").Scan(&weight))
	equal(t, "written weight", weight, "standard")
	equal(t, "no human is asked before the review", d.WaitingOn, domain.WaitNone)
	approved := unwrap(svc.RecordVerdict(ctx, owner, verdict(d, "approve", domain.DecisionApprove)))(t)
	equal(t, "review is owed as for any item", approved.OpenReason, "waiting for the review")

	check(t, svc.Sweep(ctx))
	check(t, db.View(ctx, func(tx store.Reader) error {
		_, pack, err := genome.ReadPolicyPack(ctx, tx, d.PolicyPackVer)
		equal(t, "old policy pack loads", pack.Thresholds.AutoParkDays, 9)
		return err
	}))
}
