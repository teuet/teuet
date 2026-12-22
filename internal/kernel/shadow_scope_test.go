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

// shadowNodeID is the single node newShadowFixture registers; tests that need to act as the node
// (leasing a shadow run) build their own domain.Principal from it rather than threading one more
// return value through every call site.
const shadowNodeID = domain.ID("node-1")

// newShadowFixture builds a fleet-mode kernel on a real SQLite store with one node and one pool
// of "strong" models. A "strong" model satisfies both a worker's mid-tier request (the bandit
// expands a non-meta role's search down to the lowest tier) and an auditor's strong-tier,
// meta-role request, so a shadow run of either role can actually queue. It returns the manual
// clock too, so a test can advance time past a proposal's expiry.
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

// insertShadowDossier inserts a bare dossier directly (bypassing CreateDossier, the same way
// insertCancelledDossier does) so the test can pick any state, including DossierConfirmed, which
// CreateDossier itself never produces.
func insertShadowDossier(t *testing.T, db store.Database, ids domain.IDGenerator, krID domain.ID, state domain.DossierState, at time.Time) domain.Dossier {
	t.Helper()
	id := ids.NewID()
	d := domain.Dossier{
		ID: id, KRID: krID, Owner: owner.ID, Rev: 1, Weight: domain.WeightStandard,
		Intent: domain.Intent{
			Rev: 1, SHA256: domain.Hash(strings.Repeat("a", 64)),
			IntentDraft: domain.IntentDraft{Goal: "Deliver " + string(id)},
		},
		State: state, WaitingOn: domain.WaitNone,
		CreatedBy: owner, CreatedAt: at, LastEventAt: at,
	}
	var delivered domain.Artifact
	if state == domain.DossierDelivered || state == domain.DossierConfirmed {
		delivered = artifact(domain.ArtifactCommit, "delivery for "+string(id))
		d.Delivery = &domain.Delivery{
			ArtifactSHA256: delivered.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: at,
		}
	}
	if state == domain.DossierConfirmed {
		d.ConfirmedAt = &at
		d.ConfirmBasis = ptr(domain.ConfirmHuman)
	}
	if state == domain.DossierParked {
		d.ParkReason = &domain.ParkReason{Kind: domain.ParkInactivity, Text: "test park"}
	}
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: at}
		if delivered.SHA256 != "" {
			if err := tx.InsertArtifact(t.Context(), delivered, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(delivered.SHA256), nil)); err != nil {
				return err
			}
		}
		ev := c.event(domain.EventDossierCreated, domain.EntityDossier, id, &id)
		rev := d.Rev
		ev.DossierRev = &rev
		return tx.InsertDossier(t.Context(), d, ev)
	}))
	return d
}

// insertEndedRun inserts a completed run directly, standing in for a run that already went
// through the full lease/receipt lifecycle (a worker or auditor baseline, or a historical shadow
// pair). shadowProposalID/shadowOfRunID are nil for a baseline run.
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

// insertShadowProposal inserts a proposal already in ProposalShadowing, the state sweepShadowRuns
// acts on. Options can override a field (e.g. start it already AwaitingApproval, or pre-fill its
// replay/shadow reports) without changing the defaults every other caller relies on.
func insertShadowProposal(t *testing.T, db store.Database, ids domain.IDGenerator, layer domain.EvolutionLayer, namedFailures []domain.ID, at time.Time, opts ...func(*domain.Proposal)) domain.Proposal {
	t.Helper()
	p := domain.Proposal{
		ID: ids.NewID(), Track: domain.TrackPolicyPack, Layer: layer, LadderRung: domain.LadderProbe,
		Title: "Shadow test proposal", NamedFailures: namedFailures, CreatedBy: owner,
		BaseGenomeVer: 1, State: domain.ProposalShadowing,
		CreatedAt: at, UpdatedAt: at, ExpiresAt: at.Add(72 * time.Hour),
	}
	for _, opt := range opts {
		opt(&p)
	}
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: at}
		return tx.InsertProposal(t.Context(), p, c.event(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil))
	}))
	return p
}

// passReports marks a proposal's replay and shadow reports as passed, the evidence gate
// StartExperiment and ApproveProposal both require before moving a proposal on from shadowing.
func passReports(p *domain.Proposal) {
	p.ReplayReport = &domain.ReplayReport{Passed: true, Summary: "passed", EvaluatedAt: p.CreatedAt}
	p.ShadowReport = &domain.ShadowReport{Passed: true, Summary: "passed", EvaluatedAt: p.CreatedAt}
}

// markProposalReportsPassed flips an already-inserted proposal's replay and shadow reports to
// passed in place, standing in for the shadow evidence sweepShadowRuns and RecordShadowResult
// would otherwise accumulate, so a test can drive StartExperiment without replaying every step.
func markProposalReportsPassed(t *testing.T, db store.Database, ids domain.IDGenerator, p domain.Proposal, at time.Time) domain.Proposal {
	t.Helper()
	passReports(&p)
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: at}
		return tx.UpdateProposal(t.Context(), domain.ProposalShadowing, p,
			c.event(domain.EventProposalStageChanged, domain.EntityProposal, p.ID, nil))
	}))
	return p
}

// insertLiveShadowRun inserts a shadow run that is still queued or running (EndedAt nil),
// standing in for one sweepShadowRuns enqueued and dispatch has not yet settled.
func insertLiveShadowRun(t *testing.T, db store.Database, ids domain.IDGenerator, role domain.RunRole, d domain.Dossier, startedAt time.Time, shadowProposalID, shadowOfRunID domain.ID) domain.Run {
	t.Helper()
	run := domain.Run{
		ID: ids.NewID(), DossierID: &d.ID, Role: role, Runtime: "fake",
		RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: "policy-v1", IntentRev: d.Intent.Rev,
		LeaseEpoch: 0, ReservedCost: 1, StartedAt: startedAt,
		ShadowProposalID: &shadowProposalID, ShadowOfRunID: &shadowOfRunID,
	}
	check(t, db.Update(t.Context(), func(tx store.Tx) error {
		c := command{s: &service{ids: ids}, ctx: t.Context(), actor: l0, at: startedAt}
		return tx.InsertRun(t.Context(), run, c.event(domain.EventRunQueued, domain.EntityRun, run.ID, &d.ID))
	}))
	return run
}

func shadowRunsFor(t *testing.T, db store.Database, proposalID domain.ID) []domain.Run {
	t.Helper()
	var out []domain.Run
	check(t, db.View(t.Context(), func(r store.Reader) error {
		runs, err := r.Runs(t.Context(), nil)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.ShadowProposalID != nil && *run.ShadowProposalID == proposalID {
				out = append(out, run)
			}
		}
		return nil
	}))
	return out
}

// An audit-layer proposal cannot change anything a worker run exercises: its lens only shapes
// what an auditor sees. Shadowing it against a fresh worker run (as sweepShadowRuns did before
// this fix, unconditionally) spends a worker run whose outcome the proposal cannot affect, and
// never produces auditor evidence the proposal's shadow report could actually use (SPEC §6.4-6.5).
func TestShadowAuditLayerPairsAuditorNotWorker(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))

	insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-30*time.Minute), nil, nil)
	auditorBaseline := insertEndedRun(t, db, ids, domain.RunAuditor, d, at.Add(-20*time.Minute), nil, nil)

	p := insertShadowProposal(t, db, ids, domain.LayerAudit, []domain.ID{d.ID}, at.Add(-10*time.Minute))

	check(t, svc.Sweep(ctx))

	runs := shadowRunsFor(t, db, p.ID)
	if len(runs) != 1 {
		t.Fatalf("expected exactly one shadow run for the audit-layer proposal, got %d: %+v", len(runs), runs)
	}
	equal(t, "audit-layer proposal shadows an auditor run, not a worker run", runs[0].Role, domain.RunAuditor)
	if runs[0].ShadowOfRunID == nil || *runs[0].ShadowOfRunID != auditorBaseline.ID {
		t.Fatalf("expected the shadow run to pair the auditor baseline %s, got %+v", auditorBaseline.ID, runs[0].ShadowOfRunID)
	}
}

// A confirmed dossier is settled history: offline replay already scores it, and re-running it
// live only spends money sweepShadowRuns cannot recover. A routing-layer proposal gets no shadow
// pair at all, because the router already learns in shadow from every live dossier it routes.
// Across many eligible dossiers, one proposal never holds more than maxConcurrentShadowPairs
// in flight, nor more than maxTotalShadowPairs ever, so a proposal with a long NamedFailures list
// cannot flood the node or the budget regardless of how many dossiers match it.
func TestShadowSkipsConfirmedDossiersAndCapsPairs(t *testing.T) {
	at := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)

	const openCount = 5
	open := make([]domain.Dossier, openCount)
	named := make([]domain.ID, 0, openCount+2)
	for i := range open {
		open[i] = insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
		insertEndedRun(t, db, ids, domain.RunWorker, open[i], at.Add(-30*time.Minute), nil, nil)
		named = append(named, open[i].ID)
	}
	confirmed := insertShadowDossier(t, db, ids, kr.ID, domain.DossierConfirmed, at.Add(-time.Hour))
	confirmedBaseline := insertEndedRun(t, db, ids, domain.RunWorker, confirmed, at.Add(-30*time.Minute), nil, nil)
	named = append(named, confirmed.ID)

	routed := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
	insertEndedRun(t, db, ids, domain.RunWorker, routed, at.Add(-30*time.Minute), nil, nil)
	named = append(named, routed.ID)

	policyProposal := insertShadowProposal(t, db, ids, domain.LayerPolicy, named, at.Add(-10*time.Minute))
	routingProposal := insertShadowProposal(t, db, ids, domain.LayerRouting, named, at.Add(-10*time.Minute))

	check(t, svc.Sweep(ctx))

	equal(t, "a confirmed dossier never gets a shadow pair", len(shadowRunsFor(t, db, policyProposal.ID)), maxConcurrentShadowPairs)
	for _, run := range shadowRunsFor(t, db, policyProposal.ID) {
		if run.DossierID != nil && (*run.DossierID == confirmed.ID) {
			t.Fatalf("confirmed dossier %s was given a shadow pair", confirmed.ID)
		}
	}
	equal(t, "a routing-layer proposal gets no shadow run at all", len(shadowRunsFor(t, db, routingProposal.ID)), 0)

	// End every in-flight pair and pre-seed the policy proposal's lifetime count to one below the
	// cap, so the next sweep can only add a single new pair even though several more open
	// dossiers still qualify and concurrency has headroom.
	check(t, db.Update(ctx, func(tx store.Tx) error {
		runs, err := tx.Runs(ctx, nil)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.ShadowProposalID == nil || *run.ShadowProposalID != policyProposal.ID || run.EndedAt != nil {
				continue
			}
			epoch := run.LeaseEpoch
			run.LeaseEpoch++
			run.EndedAt, run.Outcome = ptr(at), ptr(domain.RunSucceeded)
			c := command{s: &service{ids: ids}, ctx: ctx, actor: l0, at: at}
			if err := tx.UpdateRun(ctx, epoch, run, c.event(domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID)); err != nil {
				return err
			}
		}
		return nil
	}))
	for len(shadowRunsFor(t, db, policyProposal.ID)) < maxTotalShadowPairs-1 {
		// Filler lifetime pairs on the confirmed dossier: it is never itself a sweep candidate
		// (DossierConfirmed is excluded), so these cannot mark any of the still-eligible open
		// dossiers as already shadowed; they exist purely to inflate the proposal's lifetime count.
		insertEndedRun(t, db, ids, domain.RunWorker, confirmed, at.Add(-time.Minute),
			ptr(policyProposal.ID), ptr(confirmedBaseline.ID))
	}
	equal(t, "lifetime pairs pre-seeded one below the cap", len(shadowRunsFor(t, db, policyProposal.ID)), maxTotalShadowPairs-1)

	check(t, svc.Sweep(ctx))

	equal(t, "the lifetime cap stops a new pair even with concurrency headroom", len(shadowRunsFor(t, db, policyProposal.ID)), maxTotalShadowPairs)
}

// Once a proposal leaves ProposalShadowing, nothing it could still learn from a shadow pair
// matters: rejecting it must revoke every shadow run still queued or running for it, not leave
// them to burn a node slot and real money on a verdict nobody will read (SPEC §6.4).
func TestShadowRunsRevokedWhenProposalRejected(t *testing.T) {
	at := time.Date(2030, 3, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
	insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-30*time.Minute), nil, nil)

	p := insertShadowProposal(t, db, ids, domain.LayerPolicy, []domain.ID{d.ID}, at.Add(-10*time.Minute))

	check(t, svc.Sweep(ctx))
	runs := shadowRunsFor(t, db, p.ID)
	if len(runs) != 1 {
		t.Fatalf("expected exactly one shadow run before rejection, got %d: %+v", len(runs), runs)
	}
	if runs[0].EndedAt != nil {
		t.Fatalf("expected the shadow run to still be in flight, got %+v", runs[0])
	}

	rejected := unwrap(svc.RejectProposal(ctx, owner, RejectProposalRequest{ProposalID: p.ID, Reason: "not_worth_it"}))(t)
	equal(t, "the proposal is rejected", rejected.State, domain.ProposalRejected)

	runs = shadowRunsFor(t, db, p.ID)
	if len(runs) != 1 {
		t.Fatalf("expected the shadow run to still exist (revoked, not deleted), got %d: %+v", len(runs), runs)
	}
	if runs[0].EndedAt == nil || runs[0].Outcome == nil || *runs[0].Outcome != domain.RunCancelled {
		t.Fatalf("expected the shadow run revoked (ended, cancelled) once its proposal was rejected, got %+v", runs[0])
	}
}

// A routing-layer proposal never gets a shadow run at all (SPEC §6.4-6.5): the router already
// learns in shadow from every live dossier it routes, so a dedicated pair would only duplicate
// that signal while spending a run whose outcome the proposal cannot even attribute to itself.
func TestShadowRouterLayerStartsNoShadowRun(t *testing.T) {
	at := time.Date(2030, 4, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
	d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
	insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-30*time.Minute), nil, nil)

	p := insertShadowProposal(t, db, ids, domain.LayerRouting, []domain.ID{d.ID}, at.Add(-10*time.Minute))

	check(t, svc.Sweep(ctx))

	equal(t, "a routing-layer proposal starts no shadow run", len(shadowRunsFor(t, db, p.ID)), 0)
}

// Once a proposal leaves ProposalShadowing by any of the paths SPEC §6.4 names, its queued and
// running shadow runs are revoked: not only on rejection (covered separately), but on expiry, on
// entering canary, and defensively again on approval, so a stray pair can never outlive the
// proposal that justified it.
func TestShadowRunsRevokedOnExpireCanaryOrApprove(t *testing.T) {
	t.Run("expired", func(t *testing.T) {
		at := time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC)
		svc, db, ids, clock := newShadowFixture(t, at)
		ctx := t.Context()
		o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
		kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
		d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
		insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-30*time.Minute), nil, nil)
		p := insertShadowProposal(t, db, ids, domain.LayerPolicy, []domain.ID{d.ID}, at.Add(-10*time.Minute))

		check(t, svc.Sweep(ctx))
		runs := shadowRunsFor(t, db, p.ID)
		if len(runs) != 1 || runs[0].EndedAt != nil {
			t.Fatalf("expected exactly one in-flight shadow run before expiry, got %+v", runs)
		}

		clock.at = p.ExpiresAt.Add(time.Minute)
		check(t, svc.Sweep(ctx))

		proposals := unwrap(svc.Proposals(ctx, nil))(t)
		found := false
		for _, got := range proposals {
			if got.ID != p.ID {
				continue
			}
			found = true
			equal(t, "the proposal expired", got.State, domain.ProposalExpired)
		}
		if !found {
			t.Fatalf("expected proposal %s to still exist", p.ID)
		}
		runs = shadowRunsFor(t, db, p.ID)
		if len(runs) != 1 || runs[0].EndedAt == nil || runs[0].Outcome == nil || *runs[0].Outcome != domain.RunCancelled {
			t.Fatalf("expected the shadow run revoked once its proposal expired, got %+v", runs)
		}
	})

	t.Run("canary", func(t *testing.T) {
		at := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
		svc, db, ids, _ := newShadowFixture(t, at)
		ctx := t.Context()
		o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
		kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
		d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
		insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-30*time.Minute), nil, nil)
		p := insertShadowProposal(t, db, ids, domain.LayerPolicy, []domain.ID{d.ID}, at.Add(-10*time.Minute))

		check(t, svc.Sweep(ctx))
		runs := shadowRunsFor(t, db, p.ID)
		if len(runs) != 1 || runs[0].EndedAt != nil {
			t.Fatalf("expected exactly one in-flight shadow run before canary start, got %+v", runs)
		}

		p = markProposalReportsPassed(t, db, ids, p, at)
		exp := unwrap(svc.StartExperiment(ctx, owner, StartExperimentRequest{
			ProposalID: p.ID, MinMeaningfulEffect: 0.05, StopLossLine: 0.5, ObservationWindow: time.Hour,
		}))(t)
		equal(t, "the canary experiment targets the proposal", exp.ProposalID, p.ID)

		proposals := unwrap(svc.Proposals(ctx, nil))(t)
		for _, got := range proposals {
			if got.ID == p.ID {
				equal(t, "the proposal entered canary", got.State, domain.ProposalCanary)
			}
		}
		runs = shadowRunsFor(t, db, p.ID)
		if len(runs) != 1 || runs[0].EndedAt == nil || runs[0].Outcome == nil || *runs[0].Outcome != domain.RunCancelled {
			t.Fatalf("expected the shadow run revoked once its proposal entered canary, got %+v", runs)
		}
	})

	t.Run("approved", func(t *testing.T) {
		at := time.Date(2030, 7, 1, 0, 0, 0, 0, time.UTC)
		svc, db, ids, _ := newShadowFixture(t, at)
		ctx := t.Context()
		o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
		kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)
		d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
		baseline := insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-30*time.Minute), nil, nil)

		// The proposal is already past shadowing, awaiting a human's approval. A shadow run tagged
		// to it should never exist at this point (StartExperiment already revoked it on the way into
		// canary), but approval revokes defensively: nothing still tagged to the proposal is left
		// running once it is promoted.
		p := insertShadowProposal(t, db, ids, domain.LayerPolicy, []domain.ID{d.ID}, at.Add(-time.Hour), passReports,
			func(p *domain.Proposal) {
				p.State = domain.ProposalAwaitingApproval
				p.CanaryReport = &domain.CanaryReport{Passed: true, EvaluatedAt: at}
			})
		stray := insertLiveShadowRun(t, db, ids, domain.RunWorker, d, at.Add(-5*time.Minute), p.ID, baseline.ID)

		got, _, err := svc.ApproveProposal(ctx, owner, ApproveProposalRequest{ProposalID: p.ID})
		check(t, err)
		equal(t, "the proposal is promoted", got.State, domain.ProposalPromoted)

		runs := shadowRunsFor(t, db, p.ID)
		found := false
		for _, run := range runs {
			if run.ID != stray.ID {
				continue
			}
			found = true
			if run.EndedAt == nil || run.Outcome == nil || *run.Outcome != domain.RunCancelled {
				t.Fatalf("expected the stray shadow run revoked once its proposal was approved, got %+v", run)
			}
		}
		if !found {
			t.Fatalf("expected the stray shadow run %s to still exist (revoked, not deleted)", stray.ID)
		}
	})
}

// A cancelled or parked dossier is settled or paused, not live work: like a confirmed dossier, it
// is covered by offline replay rather than a re-run shadow pair (SPEC §6.4).
func TestShadowSkipsCancelledAndParkedDossiers(t *testing.T) {
	at := time.Date(2030, 8, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)

	cancelled := insertShadowDossier(t, db, ids, kr.ID, domain.DossierCancelled, at.Add(-time.Hour))
	insertEndedRun(t, db, ids, domain.RunWorker, cancelled, at.Add(-30*time.Minute), nil, nil)
	parked := insertShadowDossier(t, db, ids, kr.ID, domain.DossierParked, at.Add(-time.Hour))
	insertEndedRun(t, db, ids, domain.RunWorker, parked, at.Add(-30*time.Minute), nil, nil)

	p := insertShadowProposal(t, db, ids, domain.LayerPolicy, []domain.ID{cancelled.ID, parked.ID}, at.Add(-10*time.Minute))

	check(t, svc.Sweep(ctx))

	equal(t, "neither a cancelled nor a parked dossier gets a shadow pair", len(shadowRunsFor(t, db, p.ID)), 0)
}

// The shadow report scores whatever observations actually came back, not a target count: once the
// lifetime cap stops new pairs from being enqueued, a proposal with far fewer recorded
// observations than the cap still gets a report built from exactly what it collected (SPEC §6.4).
func TestShadowReportUsesCappedPairs(t *testing.T) {
	at := time.Date(2030, 9, 1, 0, 0, 0, 0, time.UTC)
	svc, db, ids, _ := newShadowFixture(t, at)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "KR"))(t)

	d := insertShadowDossier(t, db, ids, kr.ID, domain.DossierOpen, at.Add(-time.Hour))
	baseline := insertEndedRun(t, db, ids, domain.RunWorker, d, at.Add(-30*time.Minute), nil, nil)

	// A dossier the sweep never touches (confirmed), used purely to pre-seed the proposal's
	// lifetime pair count one below the cap without marking d as already shadowed.
	confirmed := insertShadowDossier(t, db, ids, kr.ID, domain.DossierConfirmed, at.Add(-time.Hour))
	confirmedBaseline := insertEndedRun(t, db, ids, domain.RunWorker, confirmed, at.Add(-30*time.Minute), nil, nil)

	p := insertShadowProposal(t, db, ids, domain.LayerPolicy, []domain.ID{d.ID, confirmed.ID}, at.Add(-10*time.Minute))
	for i := 0; i < maxTotalShadowPairs-1; i++ {
		insertEndedRun(t, db, ids, domain.RunWorker, confirmed, at.Add(-time.Minute),
			ptr(p.ID), ptr(confirmedBaseline.ID))
	}
	equal(t, "lifetime pairs pre-seeded one below the cap", len(shadowRunsFor(t, db, p.ID)), maxTotalShadowPairs-1)

	check(t, svc.Sweep(ctx))
	equal(t, "the sweep enqueues exactly one more pair, reaching the lifetime cap", len(shadowRunsFor(t, db, p.ID)), maxTotalShadowPairs)

	nodeAct := domain.Principal{ID: shadowNodeID, Kind: domain.PrincipalNode}
	// Lease the ordinary worker run first so the shadow run, which ranks behind it, is pulled next.
	unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: shadowNodeID}))(t)
	pulled := unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: shadowNodeID}))(t)
	if !pulled.Leased || pulled.Run == nil {
		t.Fatalf("expected to lease the queued shadow run, got %+v", pulled)
	}
	equal(t, "the leased run is the queued shadow pair for d", *pulled.Run.DossierID, d.ID)
	if pulled.Run.ShadowOfRunID == nil || *pulled.Run.ShadowOfRunID != baseline.ID {
		t.Fatalf("expected the leased shadow run to pair baseline %s, got %+v", baseline.ID, pulled.Run.ShadowOfRunID)
	}

	unwrap(svc.RecordShadowResult(ctx, nodeAct, RecordShadowResultRequest{
		RunID: pulled.Run.ID, LeaseEpoch: pulled.Run.LeaseEpoch,
		Result: evolution.ShadowObservationDraft{ShadowFirstPass: true},
	}))(t)

	// A further sweep must not push the cap past maxTotalShadowPairs even though d's pair just
	// ended and concurrency headroom reopened.
	check(t, svc.Sweep(ctx))
	equal(t, "the lifetime cap still holds after the recorded pair ended", len(shadowRunsFor(t, db, p.ID)), maxTotalShadowPairs)

	proposals := unwrap(svc.Proposals(ctx, nil))(t)
	for _, got := range proposals {
		if got.ID != p.ID {
			continue
		}
		if got.ShadowReport == nil {
			t.Fatalf("expected a shadow report once one observation was recorded, got nil")
		}
		equal(t, "one recorded observation lacks instruction data", got.ShadowReport.UnavailablePairs, 1)
		equal(t, "paired count includes unreported digests", got.ShadowReport.PairedCount, 1)
	}
}
