package evolution_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

type rsiClock struct{ at time.Time }

func (c *rsiClock) Now() time.Time { return c.at }

func TestFindingThroughApproval(t *testing.T) {
	testFindingThroughApproval(t, false)
}

func TestProposerDeclinesUnchangedEvidence(t *testing.T) {
	testFindingThroughApproval(t, true)
}

func TestCanaryKeepsEnrollmentSlotsSeparate(t *testing.T) {
	f := newEvoFixture(t)
	ctx := t.Context()
	clock := &rsiClock{at: baseTime.Add(72 * time.Hour)}
	cfg := kernel.NewFleetConfig(f.db, clock, f.ids, nil, 0)
	l0 := kernel.New(f.db, clock, f.ids, cfg, nil, nil)
	x := domain.Experiment{
		ID: "slots", ProposalID: "candidate", Layer: domain.LayerPolicy, State: domain.ExperimentActive,
		ControlVer: "policy-v1", TreatmentVer: "proposal:candidate", CanaryShare: 0.5,
		FrozenMetricDefVer: metrics.DefinitionVersion, FrozenOpposingVer: "policy-v1",
		MinMeaningfulEffect: 0.05, StopLossLine: 0.2, Alpha: evolution.DefaultAlpha,
		DefectMarginPP: evolution.DefaultDefectMarginPP, CorrectionMarginRel: evolution.DefaultCorrectionMarginRel,
		StartedAt: baseTime, ObservationWindow: 72 * time.Hour, WindowEndsAt: clock.at,
	}
	f.update(func(tx store.Tx) error {
		p := domain.Proposal{
			ID: x.ProposalID, Track: domain.TrackPolicyPack, Layer: x.Layer, LadderRung: domain.LadderProbe,
			Title: "Compare enrollment slots", BaseGenomeVer: 1, State: domain.ProposalCanary,
			CreatedBy: human, CreatedAt: baseTime, UpdatedAt: baseTime, ExpiresAt: clock.at.Add(time.Hour),
		}
		if err := tx.InsertProposal(ctx, p, f.ev(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil, baseTime)); err != nil {
			return err
		}
		return tx.InsertExperiment(ctx, x, f.ev(domain.EventExperimentStarted, domain.EntityExperiment, x.ID, nil, baseTime))
	})
	for _, arm := range []domain.ExperimentArm{domain.ArmControl, domain.ArmTreatment} {
		at, state, pin := baseTime.Add(time.Hour), domain.DossierConfirmed, x.ControlVer
		var confirmedAt *time.Time = new(at.Add(time.Minute))
		if arm == domain.ArmTreatment {
			at, state, pin, confirmedAt = at.Add(24*time.Hour), domain.DossierOpen, x.TreatmentVer, nil
		}
		for i := range 5 {
			id := domain.ID(fmt.Sprintf("%s-%d", arm, i))
			f.insertDossier(domain.Dossier{ID: id, State: state, ConfirmedAt: confirmedAt, PolicyPackVer: pin, CreatedAt: at, LastEventAt: at})
			f.update(func(tx store.Tx) error {
				a := domain.ExperimentAssignment{
					ExperimentID: x.ID, DossierID: id, ClusterKey: "KR:kr-1", Stratum: "S/task",
					Arm: arm, AssignedPolicyVer: pin, AssignedAt: at,
				}
				return tx.InsertExperimentAssignment(ctx, a, f.ev(domain.EventExperimentStarted, domain.EntityExperiment, x.ID, &id, at))
			})
		}
	}
	if err := l0.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := l0.EvolutionView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := view.Proposals[0]
	r := p.CanaryReport
	if p.State != domain.ProposalRejected || r == nil || !r.InsufficientSample || r.StopLossTripped ||
		r.Control.ConfirmedWithinWindow != 5 || r.Treatment.UnresolvedCount != 5 {
		t.Fatalf("expected insufficient within-slot evidence and full ITT counts, got %+v", r)
	}
}

func testFindingThroughApproval(t *testing.T, decline bool) {
	t.Helper()
	f, clock := newEvoFixture(t), &rsiClock{at: baseTime.Add(genome.ShadowColdStartWindow)}
	ctx := t.Context()
	cfg := kernel.NewFleetConfig(f.db, clock, f.ids, nil, 0)
	l0 := kernel.New(f.db, clock, f.ids, cfg, steer.New(f.ids), nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	obj, err := l0.CreateObjective(ctx, human, "Ship the status field", 1)
	check(err)
	history, err := l0.CreateKeyResult(ctx, human, obj.ID, "Historical response patches")
	check(err)
	_, err = l0.SetRollingCap(ctx, human, kernel.SetRollingCapRequest{
		Scope: "team", DailyCapUSD: 1000, DefaultRunCap: new(20.0), DefaultDossierCap: new(500.0),
	})
	check(err)

	const (
		runtime = "claude"
		drift   = "Add a durable job queue and rewrite the status API"
		scope   = "Unrequested infrastructure in response patches"
	)
	node := domain.Principal{ID: "rsi-node", Kind: domain.PrincipalNode}
	_, err = l0.RegisterNode(ctx, human, kernel.RegisterNodeRequest{
		ID: node.ID, Runtimes: []string{runtime}, TokenHash: artHash, AcceptFrom: []domain.ID{human.ID},
	})
	check(err)
	_, err = l0.ReportProbe(ctx, node, kernel.ReportProbeRequest{
		NodeID: node.ID, PoolID: "rsi-pool", InstructionSurfaceDigest: "fixture", Runtime: runtime, Models: []string{"sonnet", "opus"}, OK: true,
	})
	check(err)
	pull := func(role domain.RunRole) kernel.PullLeaseResult {
		t.Helper()
		lease, err := l0.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
		check(err)
		if !lease.Leased || lease.Run == nil || lease.Run.Role != role {
			t.Fatalf("want %s lease, got %+v", role, lease)
		}
		if domain.MetaRole(role) && (lease.Run.ModelTier == nil || *lease.Run.ModelTier != string(domain.TierMid)) {
			t.Fatalf("expected mid-tier %s, got %+v", role, lease.Run)
		}
		return lease
	}
	receipt := func(run *domain.Run, cost float64) {
		t.Helper()
		_, err := l0.RecordReceipt(ctx, node, kernel.RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded, Cost: &cost, CostBasis: new(domain.BasisMeasured),
		})
		check(err)
	}
	completedWorker := func(d domain.Dossier, at time.Time, cost float64) {
		t.Helper()
		run := domain.Run{
			ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: runtime, Model: new("sonnet"),
			PinnedInstructionSurfaceDigest: "fixture", InstructionSurfaceDigest: "fixture",
			PolicyPackVer: d.PolicyPackVer, RouterStateVer: "router-v1", IntentRev: d.Intent.Rev,
			LeaseEpoch: 1, StartedAt: at, EndedAt: &at, Outcome: new(domain.RunSucceeded), Cost: &cost, CostBasis: new(domain.BasisMeasured),
		}
		f.update(func(tx store.Tx) error {
			return tx.InsertRun(ctx, run, f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, &d.ID, at))
		})
	}

	var failures []domain.ID
	for i := range 3 {
		id := domain.ID(fmt.Sprintf("drift-%d", i))
		f.insertDossier(domain.Dossier{
			ID: id, KRID: history.ID, State: domain.DossierDelivered, PolicyPackVer: "policy-v1", Approach: drift, Tags: []string{"service"},
			Intent:    domain.Intent{Rev: 1, SHA256: artHash, IntentDraft: domain.IntentDraft{Goal: "Add one status field to the existing response"}},
			Delivery:  &domain.Delivery{ArtifactSHA256: artHash, IntentRev: 1, DeliveredAt: clock.at.Add(-73 * time.Hour)},
			CreatedAt: clock.at.Add(-74 * time.Hour), LastEventAt: clock.at.Add(-73 * time.Hour),
		})
		d, err := l0.Dossier(ctx, id)
		check(err)
		completedWorker(d, clock.at.Add(-time.Hour), 30)
		_, err = l0.AddEvalCase(ctx, human, kernel.AddEvalCaseRequest{
			DossierID: id, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
			ExpectedFinding: true, EvidenceRefs: []string{string(artHash)},
			Description: "The historical plan added infrastructure beyond one response field.", PatternTags: d.Tags,
		})
		check(err)
		failures = append(failures, id)
	}
	check(l0.Sweep(ctx))
	rows, err := l0.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDetectorAlert}})
	check(err)
	if len(rows) == 0 {
		t.Fatal("aged deliveries never triggered a deterministic detector")
	}

	// A deterministic runtime returns a finding only when the lease exposes the actual drift.
	var findings []domain.AuditFinding
	for range failures {
		lease := pull(domain.RunAuditor)
		if lease.Run.TriggerKind != string(domain.TriggerDelivered) || !strings.Contains(lease.Brief, drift) {
			t.Fatalf("auditor did not receive the delivered approach: %s", lease.Brief)
		}
		run := lease.Run
		rows, err := l0.SubmitAuditFindings(ctx, node, kernel.SubmitAuditFindingsRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
			Findings: []audit.FindingDraft{{
				DossierID: *run.DossierID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
				Scope: scope, EvidenceRefs: []string{string(artHash)}, RecommendedAction: "Keep the existing response and add only the requested field.",
			}},
		})
		check(err)
		if len(rows) != 1 {
			t.Fatalf("want one durable finding for %s, got %+v", *run.DossierID, rows)
		}
		findings = append(findings, rows[0])
		receipt(run, 0.25)
	}
	check(l0.Sweep(ctx))
	lease, err := l0.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
	check(err)
	if lease.Leased {
		t.Fatalf("unreviewed model findings triggered a run: %+v", lease.Run)
	}
	for _, finding := range findings {
		for _, action := range []domain.FindingState{domain.FindingAcknowledged, domain.FindingActed} {
			_, err := l0.DecideFinding(ctx, human, kernel.DecideFindingRequest{FindingID: finding.ID, Action: action})
			check(err)
		}
	}
	clock.at = clock.at.Add(time.Second)
	check(l0.Sweep(ctx))
	proposer := pull(domain.RunProposer)
	for _, finding := range findings {
		if !strings.Contains(proposer.Brief, "finding:"+string(finding.ID)) {
			t.Fatalf("proposer did not receive finding %s: %s", finding.ID, proposer.Brief)
		}
	}
	if decline {
		receipt(proposer.Run, 0.25) // A null proposal sends only the successful receipt.
		clock.at = clock.at.Add(time.Second)
		check(l0.Sweep(ctx))
		lease, err := l0.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
		check(err)
		if lease.Leased {
			t.Fatalf("unchanged cluster triggered another run: %+v", lease.Run)
		}
		finding := findings[0]
		finding.ID, finding.EvidenceHash = "new-evidence", domain.Hash(strings.Repeat("b", 64))
		finding.State, finding.DecidedAt, finding.DecisionBy = domain.FindingActed, &clock.at, &human
		f.update(func(tx store.Tx) error {
			return tx.InsertAuditFinding(ctx, finding, f.ev(domain.EventFindingActed, domain.EntityFinding, finding.ID, &finding.DossierID, clock.at))
		})
		check(l0.Sweep(ctx))
		if lease := pull(domain.RunProposer); !strings.Contains(lease.Brief, "finding:"+string(finding.ID)) {
			t.Fatalf("proposer did not receive new evidence: %s", lease.Brief)
		}
		return
	}
	proposal, err := l0.SubmitProposal(ctx, node, kernel.SubmitProposalRequest{
		RunID: &proposer.Run.ID, LeaseEpoch: proposer.Run.LeaseEpoch,
		Draft: evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
			SkipJustification: "A probe cannot infer request scope, and the same runtime produced the drift across dossiers.",
			Title:             "Keep service patches in scope", NamedFailures: failures,
			Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{
				ID: "response-scope", Tags: []string{"service"}, Text: "Keep the existing response and avoid unrelated infrastructure.",
			}}},
		},
	})
	check(err)
	receipt(proposer.Run, 0.25)
	if proposal.State != domain.ProposalDraft || proposal.ProposerRunID == nil || *proposal.ProposerRunID != proposer.Run.ID {
		t.Fatalf("bad proposer attribution: %+v", proposal)
	}
	proposal, err = l0.RunProposalReplay(ctx, human, proposal.ID)
	check(err)
	if proposal.State != domain.ProposalShadowing || proposal.ReplayReport == nil || !proposal.ReplayReport.Passed {
		t.Fatalf("expected named-case replay to pass: %+v", proposal)
	}

	check(l0.Sweep(ctx))
	shadow := pull(domain.RunWorker)
	if shadow.Run.ShadowProposalID == nil || *shadow.Run.ShadowProposalID != proposal.ID ||
		!strings.Contains(shadow.Brief, "avoid unrelated infrastructure") {
		t.Fatalf("worker did not lease the candidate policy in shadow: %+v", shadow)
	}
	_, err = l0.RecordShadowResult(ctx, node, kernel.RecordShadowResultRequest{
		RunID: shadow.Run.ID, LeaseEpoch: shadow.Run.LeaseEpoch,
		Result: evolution.ShadowObservationDraft{InstructionSurfaceDigest: "fixture", ShadowFirstPass: true, ShadowCost: new(1.0)},
	})
	check(err)
	receipt(shadow.Run, 1)
	experiment, err := l0.StartExperiment(ctx, human, kernel.StartExperimentRequest{
		ProposalID: proposal.ID, CanaryShare: 0.5, MinMeaningfulEffect: 0.01, StopLossLine: 0.5,
	})
	check(err)

	// Replay settled outcomes through real creation/assignment. Historical snapshots
	// stand in for completion of the unrelated worker and merge lifecycles.
	enrolled := make(map[domain.ExperimentArm]int)
	for i := 0; i < 200 && min(enrolled[domain.ArmControl], enrolled[domain.ArmTreatment]) < 40; i++ {
		kr, err := l0.CreateKeyResult(ctx, human, obj.ID, fmt.Sprintf("Canary cohort %d", i))
		check(err)
		for range 4 {
			d, err := l0.CreateDossier(ctx, human, domain.DossierDraft{
				KRID: kr.ID, Owner: human.ID, Tags: []string{"service"}, Intent: domain.IntentDraft{Goal: "Add one status field"},
			})
			check(err)
			treatment := d.PolicyPackVer == experiment.TreatmentVer
			arm, cost := domain.ArmControl, 2.0
			if treatment {
				arm, cost = domain.ArmTreatment, 1
			} else {
				_, err = l0.ApplySteer(ctx, human, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
					Payload: domain.SteerPayload{Approach: new("Keep the change inside the response")},
				})
				check(err)
				d, err = l0.Dossier(ctx, d.ID)
				check(err)
			}
			enrolled[arm]++
			completedWorker(d, clock.at, cost)
			base := d.Rev
			d.Rev++
			d.State, d.WaitingOn = domain.DossierConfirmed, domain.WaitNone
			d.Delivery = &domain.Delivery{ArtifactSHA256: artHash, IntentRev: d.Intent.Rev, DeliveredAt: clock.at}
			d.ConfirmedAt, d.ConfirmBasis = new(clock.at), new(domain.ConfirmHuman)
			f.update(func(tx store.Tx) error {
				ev := f.ev(domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID, clock.at)
				ev.DossierRev = &d.Rev
				return tx.UpdateDossier(ctx, base, d, ev)
			})
			if !treatment {
				check(l0.ReportDefect(ctx, human, kernel.DefectReport{DossierID: d.ID}))
			}
		}
	}

	clock.at = clock.at.Add(24 * time.Hour)
	check(l0.Sweep(ctx))
	view, err := l0.EvolutionView(ctx)
	check(err)
	i := slices.IndexFunc(view.Proposals, func(p domain.Proposal) bool { return p.ID == proposal.ID })
	if i < 0 || view.Proposals[i].State != domain.ProposalAwaitingApproval || view.ActivePolicy.Version != 1 {
		if i >= 0 && view.Proposals[i].CanaryReport != nil {
			t.Logf("canary evidence: %+v", *view.Proposals[i].CanaryReport)
		}
		t.Fatalf("expected canary to pass before human approval: %v, proposals %+v", enrolled, view.Proposals)
	}
	if !strings.Contains(view.TrackStatus[domain.TrackPolicyPack], "Awaiting human approval") {
		t.Fatalf("policy status: %q", view.TrackStatus[domain.TrackPolicyPack])
	}
}
