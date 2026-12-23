package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/store"
)

const shadowNodeID = domain.ID("node-1")

func newShadowFixture(t *testing.T, at time.Time) (Service, store.Database, *sequentialIDs, *manualClock) {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: at}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: shadowNodeID, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("shadow-node-secret")),
		AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{"repo-1"}, Runtimes: []string{"fake"},
	}))(t)
	nodeAct := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: node.ID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	return svc, db, ids, clock
}

func insertShadowDossier(t *testing.T, db store.Database, ids domain.IDGenerator, krID domain.ID, state domain.DossierState, at time.Time) domain.Dossier {
	t.Helper()
	id := ids.NewID()
	d := domain.Dossier{
		ID: id, KRID: krID, Owner: owner.ID, Rev: 1,
		Intent: domain.Intent{
			Rev: 1, SHA256: domain.Hash(strings.Repeat("a", 64)),
			IntentDraft: domain.IntentDraft{Goal: "Deliver " + string(id)},
		},
		State: state, WaitingOn: domain.WaitNone,
		CreatedBy: owner, CreatedAt: at, LastEventAt: at,
	}
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: at}
		ev := c.event(domain.EventDossierCreated, domain.EntityDossier, id, &id)
		rev := d.Rev
		ev.DossierRev = &rev
		return tx.InsertDossier(t.Context(), d, ev)
	}))
	return d
}

func insertEndedRun(t *testing.T, db store.Database, ids domain.IDGenerator, role domain.RunRole, d domain.Dossier, endedAt time.Time, shadowProposalID, shadowOfRunID *domain.ID) domain.Run {
	t.Helper()
	run := domain.Run{
		ID: ids.NewID(), DossierID: &d.ID, Role: role, Runtime: "fake",
		RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: "policy-v1", IntentRev: d.Intent.Rev,
		LeaseEpoch: 1, ReservedCost: 1, StartedAt: endedAt.Add(-time.Minute),
		EndedAt: ptr(endedAt), Outcome: ptr(domain.RunSucceeded),
		ShadowProposalID: shadowProposalID, ShadowOfRunID: shadowOfRunID,
	}
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: endedAt}
		return tx.InsertRun(t.Context(), run, c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, &d.ID))
	}))
	return run
}

// Shadow evidence is optional and decides nothing: recording a paired shadow observation attaches
// ShadowReport to the proposal without advancing or blocking its state (SPEC §6.4).
func TestShadowReportRecordsOptionalEvidence(t *testing.T) {
	at := time.Date(2030, 9, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))

	baseline := domain.Run{
		ID: ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake",
		RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: "policy-v1", IntentRev: d.Intent.Rev,
		LeaseEpoch: 1, ReservedCost: 1, StartedAt: at.Add(-31 * time.Minute),
		EndedAt: ptr(at.Add(-30 * time.Minute)), Outcome: ptr(domain.RunSucceeded),
	}
	p := domain.Proposal{
		ID: ids.NewID(), Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
		Title: "Optional shadow proposal", NamedFailures: []domain.ID{d.ID}, CreatedBy: owner,
		BaseGenomeVer: 1, State: domain.ProposalDraft,
		CreatedAt: at.Add(-10 * time.Minute), UpdatedAt: at.Add(-10 * time.Minute), ExpiresAt: at.Add(72 * time.Hour),
	}
	shadowRun := domain.Run{
		ID: ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake",
		NodeID: shadowNodeID, RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: "proposal:" + string(p.ID),
		IntentRev: d.Intent.Rev, LeaseEpoch: 1, LeaseExpiresAt: ptr(at.Add(time.Hour)), ReservedCost: 1,
		StartedAt: at.Add(-5 * time.Minute), ShadowProposalID: &p.ID, ShadowOfRunID: &baseline.ID,
	}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: ctx, actor: l0, at: at}
		if err := tx.InsertRun(ctx, baseline, c.event(domain.EventRunCompleted, domain.EntityRun, baseline.ID, &d.ID)); err != nil {
			return err
		}
		if err := tx.InsertProposal(ctx, p, c.event(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil)); err != nil {
			return err
		}
		return tx.InsertRun(ctx, shadowRun, c.event(domain.EventRunLeased, domain.EntityRun, shadowRun.ID, &d.ID))
	}))

	nodeAct := domain.Principal{ID: shadowNodeID, Kind: domain.PrincipalNode}
	unwrap(svc.RecordShadowResult(ctx, nodeAct, RecordShadowResultRequest{
		RunID: shadowRun.ID, LeaseEpoch: shadowRun.LeaseEpoch,
		Result: evolution.ShadowObservationDraft{ShadowFirstPass: true},
	}))(t)

	proposals := unwrap(svc.Proposals(ctx, nil))(t)
	for _, got := range proposals {
		if got.ID != p.ID {
			continue
		}
		equal(t, "proposal state unchanged by optional shadow report", got.State, domain.ProposalDraft)
		if got.ShadowReport == nil {
			t.Fatalf("expected a shadow report once one observation was recorded, got nil")
		}
		equal(t, "one recorded observation lacks instruction data", got.ShadowReport.UnavailablePairs, 1)
		equal(t, "paired count includes unreported digests", got.ShadowReport.PairedCount, 1)
	}
}
