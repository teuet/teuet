package kernel

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func TestDossierComplexityBasisAndRouting(t *testing.T) {
	for _, tc := range []struct {
		basis string
		tier  *domain.ComplexityTier
		want  domain.ComplexityTier
		model string
	}{
		{basis: "derived", want: domain.ComplexityM, model: "test-high"},
		{basis: "declared", tier: new(domain.ComplexityS), want: domain.ComplexityS, model: "test-mid"},
	} {
		t.Run(tc.basis, func(t *testing.T) {
			ctx := t.Context()
			db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
			t.Cleanup(func() { check(t, db.Close()) })
			clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
			ids := &sequentialIDs{}
			svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)

			// Only M has enough observations for the bandit to favor the high-tier model.
			payload := unwrap(json.Marshal(domain.RouterStatePayload{Arms: []domain.RouterArmState{{
				Runtime: "test", Model: "test-high", Bucket: "tier=M|task=-|tags=-|role=worker",
				Alpha: 1000, Beta: 1, Runs: genome.MinRunsForAutoRouting, Weight: 1, LastUpdatedAt: clock.at,
			}}}))(t)
			router := domain.GenomeVersion{
				Track: domain.TrackRouterState, Version: 1, Label: "router-v1", SHA256: domain.SHA256Hex(payload),
				PayloadJSON: string(payload), DiffJSON: "{}", CreatedBy: l0, CreatedAt: clock.at, Active: true,
			}
			check(t, db.Update(ctx, func(tx store.Tx) error {
				ev := processorEvent(ids, domain.EventRouterUpdated, domain.EntityGenome, domain.ID(router.Label), nil, clock.at)
				return tx.InsertGenomeVersion(ctx, router, ev)
			}))

			o := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
			kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Meet acceptance"))(t)
			node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
				ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("fixture-node-token")), Runtimes: []string{"test"},
			}))(t)
			nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
			unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
				NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true, ModelCapabilities: []domain.ModelCapability{{Name: "test-mid", Tier: domain.TierMid}, {Name: "test-high", Tier: domain.TierHigh}},
			}))(t)
			unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

			draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, ComplexityTier: tc.tier, Intent: domain.IntentDraft{Goal: "Ship the change"}}
			for i := range 6 {
				draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{
					ID: domain.ID(fmt.Sprintf("check-%d", i)), Kind: domain.CheckHuman, Spec: "Verify the change",
				})
			}
			d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)
			d = unwrap(svc.Dossier(ctx, d.ID))(t)
			if d.ComplexityTier == nil || *d.ComplexityTier != tc.want {
				t.Fatalf("persisted complexity tier = %v, want %s", d.ComplexityTier, tc.want)
			}
			rows := unwrap(svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierCreated}}))(t)
			equal(t, "creation events", len(rows), 1)
			changes := rows[0].Detail.Changes
			index := slices.IndexFunc(changes, func(change domain.FieldChange) bool { return change.Field == "complexity_basis" })
			if index < 0 {
				t.Fatal("creation audit is missing complexity_basis")
			}
			var basis string
			check(t, json.Unmarshal(changes[index].After, &basis))
			equal(t, "complexity basis", basis, tc.basis)

			check(t, svc.Sweep(ctx))
			pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
			equal(t, "worker leased", pull.Leased, true)
			equal(t, "routed dossier", *pull.Run.DossierID, d.ID)
			equal(t, "routed model", *pull.Run.Model, tc.model)
		})
	}
}

func TestDossierComplexityUsesLongestDependencyChain(t *testing.T) {
	f := newFixture(t)
	a, b := f.create(), f.create()
	wide := f.create(a.ID, b.ID)
	deep := f.create(wide.ID)
	unresolved := f.create("missing")
	equal(t, "two parallel edges", *wide.ComplexityTier, domain.ComplexityM)
	equal(t, "two edges in a chain", *deep.ComplexityTier, domain.ComplexityL)
	equal(t, "edge to unresolved dependency", *unresolved.ComplexityTier, domain.ComplexityM)
	equal(t, "unresolved dependency still blocks dispatch", string(unresolved.WaitingOn), "external")
}
