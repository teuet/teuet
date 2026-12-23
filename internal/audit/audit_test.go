package audit_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type seqIDs struct{ n int }

func (s *seqIDs) NewID() domain.ID {
	s.n++
	return domain.ID(fmt.Sprintf("id-%04d", s.n))
}

var (
	baseTime = time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	l0Actor  = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}
	human    = domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman}
	l3Actor  = domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
)

type auditFixture struct {
	t   *testing.T
	db  store.Database
	ids *seqIDs
	eng audit.Engine
}

func newAuditFixture(t *testing.T) *auditFixture {
	t.Helper()
	db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ids := &seqIDs{}
	f := &auditFixture{t: t, db: db, ids: ids, eng: audit.New(ids)}
	f.update(func(tx store.Tx) error {
		obj := domain.Objective{ID: "obj-1", Title: "Reliability", Priority: 1, CreatedBy: human, CreatedAt: baseTime}
		if err := tx.InsertObjective(t.Context(), obj, f.ev(domain.EventOKREntered, domain.EntityObjective, obj.ID, nil, baseTime)); err != nil {
			return err
		}
		for _, krID := range []domain.ID{"kr-1", "kr-2"} {
			kr := domain.KeyResult{ID: krID, ObjectiveID: obj.ID, Title: string(krID), CreatedBy: human, CreatedAt: baseTime}
			if err := tx.InsertKeyResult(t.Context(), kr, f.ev(domain.EventOKREntered, domain.EntityKeyResult, kr.ID, nil, baseTime)); err != nil {
				return err
			}
		}
		art := domain.Artifact{
			SHA256: domain.Hash(strings.Repeat("b", 64)), Type: domain.ArtifactPatch,
			SchemaVer: 1, CASRef: "cas://patch", Size: 10, RetentionClass: "standard", SecretScan: domain.ScanClean,
		}
		return tx.InsertArtifact(t.Context(), art, f.ev(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256), nil, baseTime))
	})
	return f
}

func (f *auditFixture) ev(kind domain.EventKind, ek domain.EntityKind, eid domain.ID, dos *domain.ID, at time.Time) domain.AuditRow {
	return domain.AuditRow{
		EventID: f.ids.NewID(), Kind: kind, EntityKind: ek, EntityID: eid, DossierID: dos, Actor: l0Actor, At: at,
	}
}

func (f *auditFixture) update(fn func(store.Tx) error) {
	f.t.Helper()
	if err := f.db.Update(f.t.Context(), fn); err != nil {
		f.t.Fatalf("store update: %v", err)
	}
}

func (f *auditFixture) insertDossier(d domain.Dossier) {
	f.t.Helper()
	if d.KRID == "" {
		d.KRID = "kr-1"
	}
	if d.Owner == "" {
		d.Owner = human.ID
	}
	if d.CreatedBy.ID == "" {
		d.CreatedBy = human
	}
	if d.Rev == 0 {
		d.Rev = 1
	}
	if d.WaitingOn == "" {
		d.WaitingOn = domain.WaitNone
	}
	if d.Intent.Rev == 0 {
		d.Intent = domain.Intent{
			Rev: 1, SHA256: domain.Hash(strings.Repeat("a", 64)),
			IntentDraft: domain.IntentDraft{Goal: "Goal " + string(d.ID)},
		}
	}
	if (d.State == domain.DossierDelivered || d.State == domain.DossierConfirmed) && d.Delivery == nil {
		d.Delivery = &domain.Delivery{ArtifactSHA256: domain.Hash(strings.Repeat("b", 64)), IntentRev: d.Intent.Rev, DeliveredAt: baseTime}
	}
	if d.State == domain.DossierConfirmed && d.ConfirmBasis == nil {
		d.ConfirmBasis = ptr(domain.ConfirmHuman)
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = baseTime
	}
	if d.LastEventAt.IsZero() {
		d.LastEventAt = baseTime
	}
	f.update(func(tx store.Tx) error {
		id := d.ID
		ev := f.ev(domain.EventDossierCreated, domain.EntityDossier, d.ID, &id, d.CreatedAt)
		rev := d.Rev
		ev.DossierRev = &rev
		return tx.InsertDossier(f.t.Context(), d, ev)
	})
}

func (f *auditFixture) insertRun(r domain.Run) {
	f.t.Helper()
	if r.QueuedAt.IsZero() {
		r.QueuedAt = baseTime
	}
	if r.Runtime == "" {
		r.Runtime = "fake"
	}
	if r.Cost != nil && r.CostBasis == nil {
		r.CostBasis = ptr(domain.BasisMeasured)
	}
	if r.DossierID != nil && r.IntentRev == 0 {
		r.IntentRev = 1
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertRun(f.t.Context(), r, f.ev(domain.EventRunStarted, domain.EntityRun, r.ID, r.DossierID, r.QueuedAt))
	})
}

func ptr[T any](v T) *T { return &v }

func TestRunDetectorsAllEightAndAutoResolve(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(6 * 24 * time.Hour)

	// 1. idle_wait (WaitL2 > 2h) + loop (3 attempts with same failure class)
	fc := domain.FailureVerificationDefect
	f.insertDossier(domain.Dossier{
		ID: "d-idle-loop", State: domain.DossierOpen, WaitingOn: domain.WaitL2,
		CreatedAt: baseTime, LastEventAt: now.Add(-3 * time.Hour),
		Attempts: []domain.Attempt{
			{AttemptNo: 1, IntentRev: 1, FailureClass: &fc},
			{AttemptNo: 2, IntentRev: 1, FailureClass: &fc},
			{AttemptNo: 3, IntentRev: 1, FailureClass: &fc},
		},
	})
	// 2. budget (>70% of the token cap; cost is observed, never alerted)
	f.insertDossier(domain.Dossier{
		ID: "d-budget", State: domain.DossierRunning, WaitingOn: domain.WaitNone,
		Budget: domain.Budget{CostCap: ptr(1.0), TokensCap: ptr(int64(10))}, CreatedAt: baseTime, LastEventAt: now.Add(-5 * time.Minute),
	})
	f.insertRun(domain.Run{
		ID: "r-exec", DossierID: ptr(domain.ID("d-budget")), Role: domain.RunWorker,
		NodeID: "node-1", LeaseEpoch: 1, Outcome: ptr(domain.RunSucceeded), Tokens: ptr(int64(8)),
		Cost: ptr(8.6), QueuedAt: now.Add(-time.Hour), EndedAt: ptr(now.Add(-30 * time.Minute)),
	})

	// 3. delivered_unconfirmed (>72h)
	f.insertDossier(domain.Dossier{
		ID: "d-delivered", State: domain.DossierDelivered, WaitingOn: domain.WaitHuman,
		CreatedAt: baseTime, LastEventAt: now.Add(-80 * time.Hour),
	})
	// 4. zombie (>5d inactive with WaitNone) + exempt zombie (WaitDeps with active upstream dep must NOT alert)
	f.insertDossier(domain.Dossier{
		ID: "d-zombie", State: domain.DossierOpen, WaitingOn: domain.WaitNone,
		CreatedAt: baseTime, LastEventAt: now.Add(-5*24*time.Hour - time.Hour),
	})
	f.insertDossier(domain.Dossier{
		ID: "d-zombie-exempt", State: domain.DossierOpen, WaitingOn: domain.WaitDeps,
		DependsOn: []domain.ID{"d-budget"},
		CreatedAt: baseTime, LastEventAt: now.Add(-6 * 24 * time.Hour),
	})
	// 5. ready_unrunnable (open, WaitNone, >15m, no eligible pool)
	f.insertDossier(domain.Dossier{
		ID: "d-unrunnable", State: domain.DossierOpen, WaitingOn: domain.WaitNone,
		CreatedAt: now.Add(-30 * time.Minute), LastEventAt: now.Add(-30 * time.Minute),
	})
	// 6. dispatch_stall (queued >15m: LeaseEpoch == 0, EndedAt == nil)
	f.insertRun(domain.Run{
		ID: "r-stall", DossierID: ptr(domain.ID("d-budget")), Role: domain.RunReviewer,
		LeaseEpoch: 0, QueuedAt: now.Add(-20 * time.Minute),
	})

	// 7. credential_invalid pool (ProbeOK == false)
	pools := []domain.PoolSnapshot{{
		ID: "pool-1", NodeID: "node-1", Runtime: "codex", Circuit: domain.CircuitOpen,
		ProbeOK: ptr(false), LastProbeAt: ptr(now), UpdatedAt: now,
	}}
	f.update(func(tx store.Tx) error {
		node := domain.Node{
			ID: "node-1", Rev: 1, Owner: human.ID, TokenHash: domain.Hash(strings.Repeat("c", 64)),
			Runtimes: []string{"codex"}, QuotaSharing: domain.QuotaTeamPool, RegisteredAt: baseTime,
		}
		if err := tx.InsertNode(t.Context(), node, f.ev(domain.EventNodeRegistered, domain.EntityNode, node.ID, nil, baseTime)); err != nil {
			return err
		}
		return tx.UpsertPool(t.Context(), pools[0], f.ev(domain.EventPoolProbeRecorded, domain.EntityPool, pools[0].ID, nil, now))
	})

	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, pools, now, nil)
		return err
	})

	gotKinds := make(map[domain.AlertKind]bool)
	for _, a := range res.Opened {
		gotKinds[a.Kind] = true
		if a.Kind == domain.AlertZombie && slices.Contains(a.DossierIDs, "d-zombie-exempt") {
			t.Fatalf("WaitDeps dossier with active upstream must be exempt from zombie detector: %+v", a)
		}
		if a.Kind == domain.AlertReadyUnrunnable && strings.TrimSpace(a.Message) == "" {
			t.Fatalf("ready_unrunnable alert must report a concrete cause: %+v", a)
		}
	}
	for _, want := range []domain.AlertKind{
		domain.AlertIdleWait, domain.AlertLoop, domain.AlertBudgetWarning,
		domain.AlertDeliveredUnconfirmed, domain.AlertZombie, domain.AlertCredentialInvalid,
		domain.AlertReadyUnrunnable, domain.AlertDispatchStall,
	} {
		if !gotKinds[want] {
			t.Errorf("missing detector alert %q; opened=%+v", want, res.Opened)
		}
	}

	// Clearing credential_invalid auto-resolves its alert.
	pools[0].ProbeOK = ptr(true)
	pools[0].Circuit = domain.CircuitClosed
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, pools, now.Add(time.Minute), nil)
		return err
	})
	if !slices.ContainsFunc(res.Resolved, func(a domain.Alert) bool { return a.Kind == domain.AlertCredentialInvalid }) {
		t.Fatalf("expected credential_invalid alert to auto-resolve, got resolved=%+v", res.Resolved)
	}
}

func TestSelectTriggersPriorityBudgetAndAntiOscillation(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(2 * time.Hour)

	f.insertDossier(domain.Dossier{ID: "d-base", State: domain.DossierConfirmed, ConfirmedAt: ptr(baseTime)})

	// Priority 1: second_rework
	f.insertDossier(domain.Dossier{
		ID: "d-p1", State: domain.DossierRunning, ReworkCount: 2,
		Attempts: []domain.Attempt{{AttemptNo: 1, IntentRev: 1, CountsAgainstBudget: true}, {AttemptNo: 2, IntentRev: 1, CountsAgainstBudget: true}, {AttemptNo: 3}},
	})
	// Priority 2: budget_50 (half the token cap; cost alone never triggers it)
	f.insertDossier(domain.Dossier{ID: "d-p2", State: domain.DossierRunning, Budget: domain.Budget{TokensCap: ptr(int64(10))}})
	f.insertRun(domain.Run{
		ID: "r-p2", DossierID: ptr(domain.ID("d-p2")), Role: domain.RunWorker, Runtime: "claude",
		NodeID: "node-1", LeaseEpoch: 1, Outcome: ptr(domain.RunSucceeded), Tokens: ptr(int64(6)),
		Cost: ptr(5.5), QueuedAt: now.Add(-30 * time.Minute), EndedAt: ptr(now.Add(-20 * time.Minute)),
	})

	// Priority 3: delivered
	f.insertDossier(domain.Dossier{ID: "d-p3", State: domain.DossierDelivered})

	// Anti-oscillation: second_rework caused by provenance=audit worker run must be suppressed.
	f.insertDossier(domain.Dossier{
		ID: "d-osc", State: domain.DossierRunning, ReworkCount: 2,
		Attempts: []domain.Attempt{{AttemptNo: 1, IntentRev: 1, CountsAgainstBudget: true}, {AttemptNo: 2, IntentRev: 1, CountsAgainstBudget: true}, {AttemptNo: 3}},
	})
	f.insertRun(domain.Run{
		ID: "r-osc", DossierID: ptr(domain.ID("d-osc")), Role: domain.RunWorker, Runtime: "codex",
		NodeID: "node-1", LeaseEpoch: 1, Provenance: ptr(domain.RunFromAudit),
		QueuedAt: now.Add(-15 * time.Minute),
	})

	// Dossier with only high shadow + auditor spend/tokens must NOT trigger budget_50:
	// neither is the dossier's own execution.
	f.update(func(tx store.Tx) error {
		p := domain.Proposal{
			ID: "prop-1", Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Title: "Shadow test", CreatedBy: human, BaseGenomeVer: 1, State: domain.ProposalDraft,
			CreatedAt: baseTime, ExpiresAt: baseTime.Add(14 * 24 * time.Hour), UpdatedAt: baseTime,
		}
		return tx.InsertProposal(t.Context(), p, f.ev(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil, baseTime))
	})
	f.insertDossier(domain.Dossier{
		ID: "d-meta-only", State: domain.DossierRunning,
		Budget: domain.Budget{CostCap: ptr(1.0), TokensCap: ptr(int64(100))},
	})
	f.insertRun(domain.Run{
		ID: "r-meta-shd", DossierID: ptr(domain.ID("d-meta-only")), Role: domain.RunWorker,
		NodeID: "node-1", LeaseEpoch: 1, ShadowProposalID: ptr(domain.ID("prop-1")),
		Outcome: ptr(domain.RunSucceeded), Cost: ptr(50.0), Tokens: ptr(int64(500)),
		QueuedAt: now.Add(-25 * time.Hour), EndedAt: ptr(now.Add(-24*time.Hour - time.Minute)),
	})
	f.insertRun(domain.Run{
		ID: "r-meta-aud", DossierID: ptr(domain.ID("d-meta-only")), Role: domain.RunAuditor,
		NodeID: "node-1", LeaseEpoch: 1, Outcome: ptr(domain.RunSucceeded),
		Cost: ptr(2.0), Tokens: ptr(int64(500)),
		QueuedAt: now.Add(-25 * time.Hour), EndedAt: ptr(now.Add(-24*time.Hour - time.Minute)),
	})

	var triggers []audit.AuditTrigger
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = f.eng.SelectTriggers(t.Context(), r, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(triggers) != 3 {
		t.Fatalf("triggers = %+v, want 3 (p1, p2, p3)", triggers)
	}
	if triggers[0].DossierID != "d-p1" || triggers[0].Kind != domain.TriggerSecondRework ||
		triggers[1].DossierID != "d-p2" || triggers[1].Kind != domain.TriggerBudget50 ||
		triggers[2].DossierID != "d-p3" || triggers[2].Kind != domain.TriggerDelivered {
		t.Fatalf("unexpected trigger ordering: %+v", triggers)
	}

	// G2: the auditor brief is bounded to the triggering dossier and its direct
	// dependencies (SPEC §1.4) and tells the agent not to look elsewhere for context.
	brief := triggers[0].ContextBrief
	for _, want := range []string{`"id":"d-p1"`, "do not explore the repository"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("auditor brief missing %q:\n%s", want, brief)
		}
	}

	// Meta spend never blocks audits: cost is observed, not a cap (SPEC §10.1).
	f.insertRun(domain.Run{
		ID: "r-shadow-big", DossierID: ptr(domain.ID("d-base")), Role: domain.RunWorker,
		NodeID: "node-1", LeaseEpoch: 1, ShadowProposalID: ptr(domain.ID("prop-1")),
		Outcome: ptr(domain.RunSucceeded), Cost: ptr(25.0),
		QueuedAt: now.Add(-10 * time.Minute), EndedAt: ptr(now.Add(-5 * time.Minute)),
	})
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = f.eng.SelectTriggers(t.Context(), r, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(triggers) != 3 {
		t.Fatalf("meta spend changed the triggers: %+v", triggers)
	}
}

func TestFindingsLifecycleAndQuotas(t *testing.T) {
	f := newAuditFixture(t)
	audRun := domain.Run{ID: "run-aud", Role: domain.RunAuditor, Runtime: "claude", NodeID: "node-1", LeaseEpoch: 1, QueuedAt: baseTime}
	f.insertRun(audRun)

	// Insert 12 dossiers across 4 shards (kr-1..kr-4) owned by human-1 to test 3/hr shard cap & 10/day L3 cap.
	f.update(func(tx store.Tx) error {
		for _, krID := range []domain.ID{"kr-3", "kr-4", "kr-5"} {
			kr := domain.KeyResult{ID: krID, ObjectiveID: "obj-1", Title: string(krID), CreatedBy: human, CreatedAt: baseTime}
			if err := tx.InsertKeyResult(t.Context(), kr, f.ev(domain.EventOKREntered, domain.EntityKeyResult, kr.ID, nil, baseTime)); err != nil {
				return err
			}
		}
		return nil
	})
	for i := 1; i <= 12; i++ {
		krID := domain.ID(fmt.Sprintf("kr-%d", ((i-1)/3)+1))
		f.insertDossier(domain.Dossier{ID: domain.ID(fmt.Sprintf("d-%02d", i)), KRID: krID, State: domain.DossierRunning})
	}
	// Extra dossier on kr-1 to test 3/hr per-shard cap (4th non-P0 dropped, P0 still allowed).
	f.insertDossier(domain.Dossier{ID: "d-kr1-extra", KRID: "kr-1", State: domain.DossierRunning})

	var drafts []audit.FindingDraft
	for i := 1; i <= 12; i++ {
		drafts = append(drafts, audit.FindingDraft{
			DossierID: domain.ID(fmt.Sprintf("d-%02d", i)), Category: domain.AuditOverBuilding,
			Severity: domain.SeverityP1, EvidenceRefs: []string{fmt.Sprintf("ev-%d", i)}, RecommendedAction: "Simplify",
		})
	}
	// Duplicate of d-01 (dedupe), same (d-01, over_building) new evidence (4h cooldown), 4th non-P0 on kr-1 (shard cap), and P0 on kr-1 (uncapped).
	drafts = append(drafts,
		audit.FindingDraft{DossierID: "d-01", Category: domain.AuditOverBuilding, Severity: domain.SeverityP1, EvidenceRefs: []string{"ev-1"}, RecommendedAction: "Dup"},
		audit.FindingDraft{DossierID: "d-01", Category: domain.AuditOverBuilding, Severity: domain.SeverityP1, EvidenceRefs: []string{"ev-1b"}, RecommendedAction: "Cooldown"},
		audit.FindingDraft{DossierID: "d-kr1-extra", Category: domain.AuditOverBuilding, Severity: domain.SeverityP2, EvidenceRefs: []string{"ev-extra"}, RecommendedAction: "Shard capped"},
		audit.FindingDraft{DossierID: "d-kr1-extra", Category: domain.AuditIntentDeviation, Severity: domain.SeverityP0, EvidenceRefs: []string{"ev-p0"}, RecommendedAction: "P0 uncapped"},
	)

	var created []domain.AuditFinding
	f.update(func(tx store.Tx) error {
		var err error
		created, err = f.eng.SubmitFindings(t.Context(), tx, audRun, drafts, baseTime)
		return err
	})
	// Expect: 1 P0 + 12 P1s (10 unheld + 2 held_from_digest); dup, cooldown, and 4th kr-1 non-P0 suppressed.
	if len(created) != 13 {
		t.Fatalf("created findings = %d, want 13", len(created))
	}
	heldCount := 0
	var p0ID, p1AckID, p1DismissL3ID, p1DismissHumanID domain.ID
	for _, fn := range created {
		if fn.HeldFromDigest {
			heldCount++
		}
		switch {
		case fn.Severity == domain.SeverityP0:
			p0ID = fn.ID
		case p1AckID == "":
			p1AckID = fn.ID
		case p1DismissL3ID == "":
			p1DismissL3ID = fn.ID
		case p1DismissHumanID == "":
			p1DismissHumanID = fn.ID
		}
	}
	if heldCount != 2 || p0ID == "" {
		t.Fatalf("heldCount=%d (want 2), p0ID=%q", heldCount, p0ID)
	}

	// Lifecycle transitions & dismissal provenance.
	f.update(func(tx store.Tx) error {
		ack, err := f.eng.DecideFinding(t.Context(), tx, l3Actor, audit.FindingDecision{FindingID: p1AckID, Action: domain.FindingAcknowledged}, baseTime.Add(time.Minute))
		if err != nil || ack.State != domain.FindingAcknowledged {
			return fmt.Errorf("ack: %+v %v", ack, err)
		}
		acted, err := f.eng.DecideFinding(t.Context(), tx, l3Actor, audit.FindingDecision{FindingID: p1AckID, Action: domain.FindingActed}, baseTime.Add(2*time.Minute))
		if err != nil || acted.State != domain.FindingActed {
			return fmt.Errorf("act: %+v %v", acted, err)
		}
		if _, err := f.eng.DecideFinding(t.Context(), tx, l3Actor, audit.FindingDecision{FindingID: p1AckID, Action: domain.FindingDismissed}, baseTime.Add(3*time.Minute)); !errors.Is(err, audit.ErrInvalidTransition) {
			return fmt.Errorf("expected ErrInvalidTransition, got %v", err)
		}
		prov, err := f.eng.DecideFinding(t.Context(), tx, l3Actor, audit.FindingDecision{FindingID: p1DismissL3ID, Action: domain.FindingDismissed}, baseTime.Add(3*time.Minute))
		if err != nil || prov.DismissalSource != domain.DismissalL3Provisional {
			return fmt.Errorf("l3 provisional dismiss: %+v %v", prov, err)
		}
		verb, err := f.eng.DecideFinding(t.Context(), tx, l3Actor, audit.FindingDecision{FindingID: p1DismissHumanID, Action: domain.FindingDismissed, SourceMsgID: "msg-1", Quote: "Intentional"}, baseTime.Add(4*time.Minute))
		if err != nil || verb.DismissalSource != domain.DismissalHumanVerbatim {
			return fmt.Errorf("human verbatim dismiss: %+v %v", verb, err)
		}
		return nil
	})
}

// TestAuditDoesNotFileApproachReportParperwork covers the largest source of false-positive
// P2 intent_deviation noise: an auditor draft whose only claim is about the delivery's own
// "Approach:" close-out presentation or requirement traceability, not a behavior or
// requirement gap. SubmitFindings must keep it out of the finding lifecycle entirely (no
// AuditFinding row, so nothing for an L3 script to auto-ack and nothing to count toward
// precision's false-positive side) and log it as a finding.noted audit event instead. A
// genuine behavior-gap P2 intent_deviation draft in the same batch still files normally (SPEC
// §5.3, §5.5).
func TestAuditDoesNotFileApproachReportParperwork(t *testing.T) {
	f := newAuditFixture(t)
	f.insertDossier(domain.Dossier{ID: "d-paper", State: domain.DossierDelivered})
	audRun := domain.Run{ID: "run-aud", Role: domain.RunAuditor, Runtime: "claude", NodeID: "node-1", LeaseEpoch: 1, QueuedAt: baseTime}
	f.insertRun(audRun)

	drafts := []audit.FindingDraft{
		{
			DossierID: "d-paper", Category: domain.AuditIntentDeviation, Severity: domain.SeverityP2,
			EvidenceRefs: []string{"ev-approach"}, RecommendedAction: "Add the missing Risk line to the Approach: close-out section",
			Scope: "approach-report format",
		},
		{
			DossierID: "d-paper", Category: domain.AuditIntentDeviation, Severity: domain.SeverityP2,
			EvidenceRefs: []string{"ev-trace"}, RecommendedAction: "Map each change back to its numbered requirement for traceability",
			Scope: "requirement traceability",
		},
		{
			DossierID: "d-paper", Category: domain.AuditIntentDeviation, Severity: domain.SeverityP2,
			EvidenceRefs: []string{"ev-behavior"}, RecommendedAction: "Reconcile the delivered API with the ratified intent",
			Scope: "endpoint behavior diverges from intent",
		},
	}

	var created []domain.AuditFinding
	f.update(func(tx store.Tx) error {
		var err error
		created, err = f.eng.SubmitFindings(t.Context(), tx, audRun, drafts, baseTime)
		return err
	})
	if len(created) != 1 || created[0].Scope != "endpoint behavior diverges from intent" {
		t.Fatalf("created findings = %+v, want exactly the behavior-gap finding", created)
	}
	for _, fn := range created {
		if fn.Category != domain.AuditIntentDeviation {
			t.Fatalf("unexpected category on filed finding: %+v", fn)
		}
	}

	f.update(func(tx store.Tx) error {
		rows, err := tx.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventFindingNoted}})
		if err != nil {
			return err
		}
		if len(rows) != 2 {
			t.Fatalf("finding.noted events = %d, want 2: %+v", len(rows), rows)
		}
		for _, row := range rows {
			if row.Detail.ReasonCode != audit.ReportFormatReasonCode {
				t.Fatalf("note reason_code = %q, want %q", row.Detail.ReasonCode, audit.ReportFormatReasonCode)
			}
			if row.Detail.AuditCategory != domain.AuditIntentDeviation {
				t.Fatalf("note audit_category = %q", row.Detail.AuditCategory)
			}
			if row.DossierID == nil || *row.DossierID != domain.ID("d-paper") {
				t.Fatalf("note dossier_id = %v, want d-paper", row.DossierID)
			}
		}
		return nil
	})
}

func TestBlindSamplesAndColdStartEval(t *testing.T) {
	f := newAuditFixture(t)
	// The flagged item participates in the draw; the clean item is confirmed the following week.
	f.insertDossier(domain.Dossier{ID: "d-flagged", State: domain.DossierConfirmed, ConfirmedAt: ptr(baseTime)})
	f.insertDossier(domain.Dossier{ID: "d-clean", State: domain.DossierConfirmed, ConfirmedAt: ptr(baseTime.AddDate(0, 0, 7))})
	audRun := domain.Run{ID: "run-a", Role: domain.RunAuditor, NodeID: "node-1", LeaseEpoch: 1, QueuedAt: baseTime}
	f.insertRun(audRun)

	var samples []domain.BlindSample
	f.update(func(tx store.Tx) error {
		if _, err := f.eng.SubmitFindings(t.Context(), tx, audRun, []audit.FindingDraft{{
			DossierID: "d-flagged", Category: domain.AuditOverBuilding, Severity: domain.SeverityP2,
			EvidenceRefs: []string{"ev-1"}, RecommendedAction: "Trim",
		}}, baseTime); err != nil {
			return err
		}
		var err error
		samples, err = f.eng.SelectBlindSamples(t.Context(), tx, baseTime.AddDate(0, 0, 7))
		return err
	})
	if len(samples) != 1 || samples[0].DossierID != "d-flagged" {
		t.Fatalf("blind samples = %+v, want single sample for d-flagged", samples)
	}

	// Reviewing blind sample sets ActiveCorrection=false on audit row.
	f.update(func(tx store.Tx) error {
		missed := domain.AuditIntentDeviation
		rev, err := f.eng.ReviewBlindSample(t.Context(), tx, human, audit.BlindSampleReview{
			SampleID: samples[0].ID, Result: domain.BlindSampleMissedDrift, MissedCategory: &missed, Notes: "Missed scope check",
		}, baseTime.AddDate(0, 0, 7).Add(time.Hour))
		if err != nil || rev.State != domain.BlindSampleMissedDrift {
			return fmt.Errorf("ReviewBlindSample: %+v %v", rev, err)
		}
		rows, err := tx.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventBlindSampleReviewed}})
		if err != nil || len(rows) != 1 || rows[0].Detail.ActiveCorrection {
			return fmt.Errorf("blind sample audit row = %+v, err=%v", rows, err)
		}
		return nil
	})

	// Cold-start time-split evaluation: 1 train (< SplitAt), 5 held-out (>= SplitAt).
	splitAt := baseTime.Add(24 * time.Hour)
	f.update(func(tx store.Tx) error {
		cases := []domain.EvalCase{
			{ID: "ec-train", DossierID: "d-clean", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding, ExpectedFinding: true, Description: "train", RecordedAt: splitAt.Add(-time.Hour), CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-1", DossierID: "d-clean", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding, ExpectedFinding: true, Description: "h1", RecordedAt: splitAt, CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-2", DossierID: "d-clean", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding, ExpectedFinding: true, Description: "h2", RecordedAt: splitAt.Add(time.Hour), CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-3", DossierID: "d-clean", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding, ExpectedFinding: true, Description: "h3", RecordedAt: splitAt.Add(2 * time.Hour), CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-4", DossierID: "d-clean", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding, ExpectedFinding: true, Description: "h4", RecordedAt: splitAt.Add(3 * time.Hour), CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-neg", DossierID: "d-clean", Source: domain.EvalSourceBlindSample, Category: domain.EvalCategoryOverBuilding, ExpectedFinding: false, Description: "neg", RecordedAt: splitAt.Add(4 * time.Hour), CuratedBy: human, CreatedAt: baseTime},
		}
		for _, ec := range cases {
			dID := ec.DossierID
			if err := tx.InsertEvalCase(t.Context(), ec, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, ec.ID, &dID, baseTime)); err != nil {
				return err
			}
		}
		return nil
	})

	if err := f.db.View(t.Context(), func(r store.Reader) error {
		// 3 TP, 1 FP -> precision 0.75 < 0.80 -> fail
		failRep, err := f.eng.EvaluateColdStart(t.Context(), r, audit.ColdStartEvalRequest{
			SplitAt: splitAt,
			PredictedFindings: map[domain.ID]domain.AuditCategory{
				"ec-1": domain.AuditOverBuilding, "ec-2": domain.AuditOverBuilding,
				"ec-3": domain.AuditOverBuilding, "ec-neg": domain.AuditOverBuilding,
			},
		}, splitAt.Add(5*time.Hour))
		if err != nil || failRep.Passed || failRep.TrainCount != 1 || failRep.HeldOutCount != 5 {
			return fmt.Errorf("expected failed cold-start report, got %+v err=%v", failRep, err)
		}
		// 4 TP, 1 FP -> precision 0.80 >= 0.80 -> pass
		passRep, err := f.eng.EvaluateColdStart(t.Context(), r, audit.ColdStartEvalRequest{
			SplitAt: splitAt,
			PredictedFindings: map[domain.ID]domain.AuditCategory{
				"ec-1": domain.AuditOverBuilding, "ec-2": domain.AuditOverBuilding,
				"ec-3": domain.AuditOverBuilding, "ec-4": domain.AuditOverBuilding,
				"ec-neg": domain.AuditOverBuilding,
			},
		}, splitAt.Add(5*time.Hour))
		if err != nil || !passRep.Passed || passRep.Precision.Value == nil || *passRep.Precision.Value < 0.80 {
			return fmt.Errorf("expected passed cold-start report, got %+v err=%v", passRep, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetAlertReusesLegacyIdentityThroughStopAndRecovery(t *testing.T) {
	f := newAuditFixture(t)
	ctx := t.Context()
	legacy := domain.Alert{
		ID: "legacy-budget", Kind: domain.AlertBudgetWarning, RootCauseKey: "budget_warning:team",
		Tier: domain.InboxP1, Addressee: human.ID, Message: "Budget warning threshold crossed (70%)",
		State: domain.AlertOpen, OpenedAt: baseTime,
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertAlert(ctx, legacy, f.ev(domain.EventAlertOpened, domain.EntityAlert, legacy.ID, nil, baseTime))
	})
	f.update(func(tx store.Tx) error {
		stop := domain.Alert{
			Kind: domain.AlertBudgetStop, RootCauseKey: audit.BudgetAlertKey("100", "team"),
			Addressee: human.ID, Tier: domain.InboxP0, Message: "Budget breaker tripped",
		}
		for i := range 2 {
			row, notify, err := audit.ObserveAlert(ctx, tx, f.ids, l0Actor, stop, baseTime)
			if err != nil {
				return err
			}
			if row.ID != legacy.ID || row.Kind != stop.Kind || row.RootCauseKey != stop.RootCauseKey || notify != (i == 0) {
				t.Fatalf("stop #%d = %+v, notify %v", i, row, notify)
			}
		}
		open, err := tx.Alerts(ctx, new(domain.AlertOpen))
		if err != nil {
			return err
		}
		if len(open) != 1 {
			t.Fatalf("open alerts = %+v", open)
		}
		result, err := f.eng.RunDetectors(ctx, tx, nil, baseTime.Add(time.Minute), nil)
		if err != nil {
			return err
		}
		if len(result.Resolved) != 1 || result.Resolved[0].ID != legacy.ID {
			t.Fatalf("resolved alerts = %+v", result.Resolved)
		}
		return nil
	})
}

func TestInactivityDeadlineUsesDossierPinAndUpstreamExemptions(t *testing.T) {
	policy := audit.InactivityPolicy{"older": 4, "newer": 12}
	d := domain.Dossier{State: domain.DossierOpen, WaitingOn: domain.WaitDeps,
		PolicyPackVer: "older", LastEventAt: baseTime, DependsOn: []domain.ID{"up"}}
	upstream := map[domain.ID]domain.Dossier{"up": {State: domain.DossierRunning}}
	if _, ok := policy.InactivityDeadline(d, upstream, false); ok {
		t.Fatal("active upstream should defer the deadline")
	}
	upstream["up"] = domain.Dossier{State: domain.DossierParked}
	if _, ok := policy.InactivityDeadline(d, upstream, true); ok {
		t.Fatal("an open Ask should defer the deadline")
	}
	if deadline, ok := policy.InactivityDeadline(d, upstream, false); !ok || !deadline.Equal(baseTime.Add(4*24*time.Hour)) {
		t.Fatalf("deadline = %s, eligible = %v", deadline, ok)
	}
	if deadline, ok := policy.InactivityDeadline(d, nil, false); !ok || !deadline.Equal(baseTime.Add(4*24*time.Hour)) {
		t.Fatalf("unknown upstream deadline = %s, eligible = %v", deadline, ok)
	}
}

func TestReadyAlertsKeepRecipientMembershipWhenAnotherOwnerRecovers(t *testing.T) {
	f := newAuditFixture(t)
	ctx := t.Context()
	f.insertDossier(domain.Dossier{ID: "alice-work", Owner: "alice", State: domain.DossierOpen, WaitingOn: domain.WaitBudget})
	f.insertDossier(domain.Dossier{ID: "bob-work", Owner: "bob", State: domain.DossierOpen})
	now := baseTime.Add(audit.ReadyUnrunnableAfter)
	f.update(func(tx store.Tx) error {
		policy := domain.BudgetPolicy{Scope: "team", DailyCapUSD: 100, UpdatedBy: human, UpdatedAt: baseTime}
		if err := tx.UpsertBudgetPolicy(ctx, policy, f.ev(domain.EventBudgetSet, domain.EntityBudget, "team", nil, baseTime)); err != nil {
			return err
		}
		first, err := f.eng.RunDetectors(ctx, tx, nil, now, nil)
		if err != nil {
			return err
		}
		if len(first.Opened) != 2 {
			t.Fatalf("expected one unrunnable alert per owner, got %+v", first.Opened)
		}
		ids := map[domain.ID]domain.ID{}
		for _, row := range first.Opened {
			if row.Kind != domain.AlertReadyUnrunnable || !slices.Equal(row.DossierIDs, []domain.ID{row.Addressee + "-work"}) {
				t.Fatalf("unexpected alert membership: %+v", row)
			}
			ids[row.Addressee] = row.ID
		}
		node := domain.Node{
			ID: "alice-node", Owner: "alice", Rev: 1, Runtimes: []string{"fake"},
			TokenHash: domain.Hash(strings.Repeat("a", 64)), RegisteredAt: now,
		}
		if err := tx.InsertNode(ctx, node, f.ev(domain.EventNodeRegistered, domain.EntityNode, node.ID, nil, now)); err != nil {
			return err
		}
		pool := domain.PoolSnapshot{ID: "alice-pool", NodeID: node.ID, Runtime: "fake", Models: []string{"mid"}}
		// Alice can run again despite the stale budget wait. Bob now fails the declaration
		// step and stays the sole recipient of his own alert.
		second, err := f.eng.RunDetectors(ctx, tx, []domain.PoolSnapshot{pool}, now, nil)
		if err != nil {
			return err
		}
		if len(second.Opened) != 0 || len(second.Resolved) != 1 || second.Resolved[0].ID != ids["alice"] {
			t.Fatalf("unexpected reconciliation: %+v", second)
		}
		open, err := tx.Alerts(ctx, new(domain.AlertOpen))
		if err != nil {
			return err
		}
		if len(open) != 1 || open[0].ID != ids["bob"] || open[0].Addressee != "bob" {
			t.Fatalf("Bob's alert did not retain its identity: %+v", open)
		}
		return nil
	})
}

func TestReadyAlertReportsModelTier(t *testing.T) {
	f := newAuditFixture(t)
	f.insertDossier(domain.Dossier{ID: "alice-work", Owner: "alice", State: domain.DossierOpen,
		WaitingOn: domain.WaitNode, MinModelTier: new(domain.TierHigh)})
	now := baseTime.Add(audit.ReadyUnrunnableAfter)
	f.update(func(tx store.Tx) error {
		node := domain.Node{ID: "alice-node", Owner: "alice", Rev: 1, Runtimes: []string{"fake"},
			TokenHash: domain.Hash(strings.Repeat("a", 64)), RegisteredAt: now}
		if err := tx.InsertNode(t.Context(), node, f.ev(domain.EventNodeRegistered, domain.EntityNode, node.ID, nil, now)); err != nil {
			return err
		}
		pool := domain.PoolSnapshot{ID: "alice-pool", NodeID: node.ID, Runtime: "fake", Models: []string{"alice"}}
		result, err := f.eng.RunDetectors(t.Context(), tx, []domain.PoolSnapshot{pool}, now, nil)
		if err != nil {
			return err
		}
		for _, alert := range result.Opened {
			if alert.Kind == domain.AlertReadyUnrunnable && alert.RootCauseKey == "ready_unrunnable:model_tier" &&
				strings.Contains(alert.Message, "required tier") {
				return nil
			}
		}
		t.Fatalf("expected a model tier alert, got %+v", result.Opened)
		return nil
	})
}

func TestReadyAlertLeavesOutAKnownQuotaReset(t *testing.T) {
	now := baseTime.Add(audit.ReadyUnrunnableAfter)
	for _, tc := range []struct {
		name            string
		resets, retries *time.Time
		smaller         bool // a second pool has quota, but only a model below the required tier
		open            bool
	}{
		{"reset ahead", new(now.Add(5 * time.Hour)), nil, false, false},
		{"reset just due", new(now.Add(-time.Minute)), nil, false, false},
		{"retry at the reset", nil, new(now.Add(5 * time.Hour)), false, false},
		{"no reset", nil, nil, false, true},
		{"broker backoff only", nil, new(now.Add(2 * time.Second)), false, true},
		{"reset long past", new(now.Add(-time.Hour)), nil, false, true},
		{"reset ahead beside a smaller model", new(now.Add(5 * time.Hour)), nil, true, false},
		{"no reset beside a smaller model", nil, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuditFixture(t)
			f.insertDossier(domain.Dossier{ID: "alice-work", Owner: "alice", State: domain.DossierOpen, WaitingOn: domain.WaitQuota,
				MinModelTier: new(domain.TierHigh)})
			f.update(func(tx store.Tx) error {
				node := domain.Node{ID: "alice-node", Owner: "alice", Rev: 1, Runtimes: []string{"fake"},
					TokenHash: domain.Hash(strings.Repeat("a", 64)), RegisteredAt: now}
				if err := tx.InsertNode(t.Context(), node, f.ev(domain.EventNodeRegistered, domain.EntityNode, node.ID, nil, now)); err != nil {
					return err
				}
				pool := domain.PoolSnapshot{ID: "alice-pool", NodeID: node.ID, Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "large", Tier: domain.TierHigh}},
					Circuit: domain.CircuitOpen, RemainingUnits: domain.Measured(0, now), RetryAt: tc.retries,
					QuotaWindow: domain.QuotaWindow{ResetsAt: tc.resets}}
				pools := []domain.PoolSnapshot{pool}
				if tc.smaller {
					pools = append(pools, domain.PoolSnapshot{ID: "alice-small", NodeID: node.ID, Runtime: "fake", Models: []string{"mid"}})
				}
				result, err := f.eng.RunDetectors(t.Context(), tx, pools, now, nil)
				if err != nil {
					return err
				}
				var got []string
				for _, alert := range result.Opened {
					if alert.Kind == domain.AlertReadyUnrunnable {
						got = append(got, alert.Message)
					}
				}
				if (len(got) == 1) != tc.open || tc.open && !strings.Contains(got[0], "quota is used up") {
					t.Fatalf("ready_unrunnable alerts = %q, want open = %v", got, tc.open)
				}
				return nil
			})
		})
	}
}

func TestDispatchStallNamesRoleWhenRuntimeUnassigned(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(time.Hour)
	// Insert directly: insertRun defaults Runtime, but a never-leased run has none.
	f.update(func(tx store.Tx) error {
		for _, r := range []domain.Run{
			{ID: "r-coord", Role: domain.RunCoordinator, QueuedAt: now.Add(-20 * time.Minute)},
			{ID: "r-fresh", Role: domain.RunAuditor, QueuedAt: now.Add(-time.Minute)},
		} {
			if err := tx.InsertRun(t.Context(), r, f.ev(domain.EventRunQueued, domain.EntityRun, r.ID, nil, r.QueuedAt)); err != nil {
				return err
			}
		}
		return nil
	})
	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, nil, now, nil)
		return err
	})
	var stalls []domain.Alert
	for _, a := range res.Opened {
		if a.Kind == domain.AlertDispatchStall {
			stalls = append(stalls, a)
		}
	}
	if len(stalls) != 1 || stalls[0].RootCauseKey != "dispatch_stall:coordinator" ||
		!strings.Contains(stalls[0].Message, "coordinator") || strings.Contains(stalls[0].Message, "unknown") {
		t.Fatalf("dispatch_stall alerts = %+v", stalls)
	}
}

// silentRun builds a leased, heartbeating run whose last runtime event is 21 minutes
// stale against now, one minute past audit.RunSilentAfter's default.
func silentRun(now time.Time) domain.Run {
	expires := now.Add(time.Minute)
	last := now.Add(-21 * time.Minute)
	return domain.Run{
		ID: "r-silent", DossierID: ptr(domain.ID("d-silent")), Role: domain.RunWorker, Runtime: "fake",
		NodeID: "node-1", LeaseEpoch: 1, PoolID: "pool-1", IntentRev: 1,
		LeaseExpiresAt: &expires, LastEventAt: &last, QueuedAt: now.Add(-30 * time.Minute),
	}
}

func TestRunSilentFiresAfterNoRuntimeEvents(t *testing.T) {
	f := newAuditFixture(t)
	f.insertDossier(domain.Dossier{ID: "d-silent", Owner: human.ID, State: domain.DossierRunning})
	now := baseTime.Add(time.Hour)
	f.insertRun(silentRun(now))

	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, nil, now, nil)
		return err
	})

	var silents []domain.Alert
	for _, a := range res.Opened {
		if a.Kind == domain.AlertRunSilent {
			silents = append(silents, a)
		}
	}
	if len(silents) != 1 || silents[0].RootCauseKey != "run_silent:pool-1" ||
		!strings.Contains(silents[0].Message, "r-silent") || !strings.Contains(silents[0].Message, "pool-1") ||
		!slices.Contains(silents[0].DossierIDs, domain.ID("d-silent")) {
		t.Fatalf("run_silent alerts = %+v", silents)
	}
}

func TestRunSilentSuppressedDuringAcceptedBackoff(t *testing.T) {
	f := newAuditFixture(t)
	f.insertDossier(domain.Dossier{ID: "d-silent", Owner: human.ID, State: domain.DossierRunning})
	now := baseTime.Add(time.Hour)
	f.insertRun(silentRun(now))

	retryAt := now.Add(10 * time.Minute)
	pools := []domain.PoolSnapshot{{
		ID: "pool-1", NodeID: "node-1", Runtime: "fake", Circuit: domain.CircuitOpen, RetryAt: &retryAt,
	}}
	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, pools, now, nil)
		return err
	})

	for _, a := range res.Opened {
		if a.Kind == domain.AlertRunSilent {
			t.Fatalf("run_silent must be suppressed while its pool sits in an accepted backoff window, got %+v", a)
		}
	}
}

func TestRunSilentAutoResolvesOnNextEvent(t *testing.T) {
	f := newAuditFixture(t)
	f.insertDossier(domain.Dossier{ID: "d-silent", Owner: human.ID, State: domain.DossierRunning})
	now := baseTime.Add(time.Hour)
	run := silentRun(now)
	f.insertRun(run)

	var opened audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		opened, err = f.eng.RunDetectors(t.Context(), tx, nil, now, nil)
		return err
	})
	if !slices.ContainsFunc(opened.Opened, func(a domain.Alert) bool { return a.Kind == domain.AlertRunSilent }) {
		t.Fatalf("expected run_silent to open first, got opened=%+v", opened.Opened)
	}

	// A fresh heartbeat-reported event (the next runtime event) resolves it.
	fresh := now.Add(time.Minute)
	freshExpires := fresh.Add(2 * time.Minute)
	run.LeaseExpiresAt, run.LastEventAt = &freshExpires, &fresh
	f.update(func(tx store.Tx) error {
		return tx.UpdateRun(t.Context(), run.LeaseEpoch, run, f.ev(domain.EventRunReceipt, domain.EntityRun, run.ID, run.DossierID, fresh))
	})

	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, nil, fresh, nil)
		return err
	})
	if !slices.ContainsFunc(res.Resolved, func(a domain.Alert) bool { return a.Kind == domain.AlertRunSilent }) {
		t.Fatalf("expected run_silent to auto-resolve on a fresh runtime event, got resolved=%+v", res.Resolved)
	}
}
