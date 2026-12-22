package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

// TestConfirmKeepsRunningDeliveryAuditor covers the delivered-trigger auditor spend lost to
// confirm's revoke sweep (SPEC §5.2): a running auditor must survive confirmation so
// its findings still land on the now-confirmed dossier, instead of being cancelled mid-run.
func TestConfirmKeepsRunningDeliveryAuditor(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{
		LocalExecutor: &LocalExecutor{NodeID: "node", Runtime: "local", CostCap: 20},
		Audit:         audit.New(ids),
	}, steer.New(ids), nil)

	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Result"))(t)
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Deliver"}}))(t)

	worker := testutil.SeedRun(t, db, d, domain.RunWorker, "node", clock.at)
	req := receipt(worker, artifact(domain.ArtifactDeployReceipt, string(worker.ID)))
	unwrap(svc.RecordReceipt(ctx, actorFor(worker), req))(t)
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "delivery starts unconfirmed", d.State, domain.DossierDelivered)

	// A delivered-trigger auditor is already running in parallel, as the deterministic sweep
	// would have queued it (SPEC §5.2 priority 3=delivered).
	auditorRun := domain.Run{
		ID: "auditor-run", DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunAuditor, Runtime: "audit",
		LeaseEpoch: 1, NodeID: "audit-node", RouterStateVer: "router-v1", PolicyPackVer: "p",
		StartedAt: clock.at, TriggerKind: string(domain.TriggerDelivered),
	}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		return tx.InsertRun(ctx, auditorRun, domain.AuditRow{
			EventID: "ev-auditor-run", Kind: domain.EventRunStarted, EntityKind: domain.EntityRun, EntityID: auditorRun.ID,
			DossierID: &d.ID, Actor: l0, At: clock.at,
		})
	}))

	unwrap(svc.RecordVerdict(ctx, owner, verdict(d, "approve", domain.DecisionApprove)))(t)
	d = unwrap(svc.Dossier(ctx, d.ID))(t)
	equal(t, "verdict confirms the dossier", d.State, domain.DossierConfirmed)

	check(t, db.View(ctx, func(r store.Reader) error {
		got, err := r.Run(ctx, auditorRun.ID)
		if err != nil {
			return err
		}
		if got.EndedAt != nil {
			t.Fatal("confirm revoked the running delivery auditor instead of letting it finish")
		}
		equal(t, "auditor lease epoch is untouched", got.LeaseEpoch, int64(1))
		return nil
	}))

	findings, err := svc.SubmitAuditFindings(ctx, actorFor(auditorRun), SubmitAuditFindingsRequest{
		RunID: auditorRun.ID, LeaseEpoch: auditorRun.LeaseEpoch,
		Findings: []audit.FindingDraft{{
			DossierID: d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
			Scope: "s", EvidenceRefs: []string{"x"}, RecommendedAction: "Trim scope",
		}},
	})
	check(t, err)
	if len(findings) != 1 {
		t.Fatalf("want one accepted post-confirm finding, got %+v", findings)
	}
	equal(t, "finding is open", findings[0].State, domain.FindingOpen)

	check(t, db.View(ctx, func(r store.Reader) error {
		rows, err := r.AuditFindings(ctx, &d.ID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.ID == findings[0].ID && row.State == domain.FindingOpen {
				return nil
			}
		}
		t.Fatalf("finding %s is not open on the confirmed dossier: %+v", findings[0].ID, rows)
		return nil
	}))
}
