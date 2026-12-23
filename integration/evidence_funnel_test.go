package integration

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestM2EvidenceFunnel(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	git := newGitRepo(t)
	base := git.commit("Baseline")
	repo := f.registerRepo(git)
	var failures []domain.ID
	for _, expected := range []bool{true, true, false} {
		tags := []string{"service"}
		if !expected {
			tags = []string{"unrelated"}
		}
		d := f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Replay a historical response change"}, Tags: tags, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}}})
		_, err := f.l0.AddEvalCase(f.ctx(), owner, kernel.AddEvalCaseRequest{
			DossierID: d.ID, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
			ExpectedFinding: expected, EvidenceRefs: []string{"replay:response-scope"}, Description: "Response scope", PatternTags: tags,
		})
		check(t, err)
		if expected {
			d.Attempts = []domain.Attempt{{AttemptNo: 1, FailureClass: new(domain.FailureWrongApproach)}}
			if len(failures) == 0 {
				d.Attempts = append(d.Attempts, domain.Attempt{AttemptNo: 2, FailureClass: new(domain.FailureWrongApproach)})
			}
			// Still in rework: a shadow pair re-runs live work, never settled history.
			f.delivered(d, domain.DossierRunning)
			failures = append(failures, d.ID)
		}
	}

	d := f.dossier(failures[0])
	baseline := f.completedWorker(d, "router-v1", m1Runtime, false, 20)
	draft := scopedProposal(failures)
	output, err := json.Marshal(draft)
	check(t, err)
	proposerHost := &observedRuntimeHost{Host: plugin.NewHost(), t: t, output: output}
	f.registerRuntime("proposer-node", auditRuntime)
	proposerAgent := f.agent("proposer-node", auditRuntime, nil, proposerHost)
	f.sweep()
	proposer := f.queuedRun(nil, domain.RunProposer, false)
	equal(t, "system-scoped proposer", proposer.DossierID == nil, true)
	worked, err := proposerAgent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "proposer executed", worked, true)
	equal(t, "proposer lease", proposerHost.request.RunID, proposer.ID)
	equal(t, "proposer sandbox network", proposerHost.request.Sandbox.Network, false)
	for _, id := range failures {
		if !strings.Contains(proposerHost.request.Prompt, string(id)) {
			t.Fatalf("proposer received no evidence for %s: %s", id, proposerHost.request.Prompt)
		}
	}
	proposals, err := f.l0.Proposals(f.ctx(), nil)
	check(t, err)
	equal(t, "submitted proposals", len(proposals), 1)
	proposal := proposals[0]
	equal(t, "proposal run attribution", *proposal.ProposerRunID, proposer.ID)
	equal(t, "proposal actor", proposal.CreatedBy, domain.Principal{ID: proposer.ID, Kind: domain.PrincipalRun})
	equal(t, "proposal rung", proposal.LadderRung, domain.LadderAntiPattern)
	equal(t, "proposal skip justification", proposal.SkipJustification, draft.SkipJustification)

	equal(t, "initial proposal state", proposal.State, domain.ProposalDraft)
	_, _, err = f.l0.ApproveProposal(f.ctx(), owner, kernel.ApproveProposalRequest{ProposalID: proposal.ID})
	expectError(t, err, evolution.ErrEvidenceGateUnmet)

	proposal, err = f.l0.RunProposalReplay(f.ctx(), owner, proposal.ID)
	check(t, err)
	equal(t, "advance to paired shadow", proposal.State, domain.ProposalShadowing)
	if proposal.ReplayReport == nil || !proposal.ReplayReport.Passed || len(proposal.ReplayReport.NamedCasesImproved) == 0 {
		t.Fatalf("expected held-out named-case replay improvement: %+v", proposal.ReplayReport)
	}

	f.registerRuntime("shadow-node", m1Runtime, repo.ID)
	shadowHost := &observedRuntimeHost{Host: plugin.NewHost(), t: t}
	shadowAgent := f.agent("shadow-node", m1Runtime, map[domain.ID]string{repo.ID: git.root}, shadowHost)
	before := f.viewDossier(d.ID)
	f.sweep()
	// End queued ordinary worker runs so the shadow run, which ranks behind ordinary work, is leased.
	f.update(func(tx store.Tx) error {
		runs, err := tx.Runs(f.ctx(), nil)
		if err != nil {
			return err
		}
		now := f.clock.Now()
		outcome := domain.RunCancelled
		for _, run := range runs {
			if run.Role == domain.RunWorker && run.ShadowProposalID == nil && run.EndedAt == nil {
				epoch := run.LeaseEpoch
				run.EndedAt = &now
				run.Outcome = &outcome
				ev := f.event(domain.EventRunCompleted, domain.EntityRun, run.ID, nil)
				if err := tx.UpdateRun(f.ctx(), epoch, run, ev); err != nil {
					return err
				}
			}
		}
		return nil
	})
	shadow := f.queuedRun(&d.ID, domain.RunWorker, true)
	equal(t, "paired baseline", *shadow.ShadowOfRunID, baseline.ID)
	equal(t, "candidate exposure", shadow.PolicyPackVer, "proposal:"+string(proposal.ID))
	worked, err = shadowAgent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "shadow executed", worked, true)
	equal(t, "shadow lease", shadowHost.request.RunID, shadow.ID)
	equal(t, "shadow sandbox network", shadowHost.request.Sandbox.Network, false)
	if shadowHost.request.CWD == "" || shadowHost.request.CWD == git.root ||
		!strings.Contains(shadowHost.request.Prompt, draft.Diff.AddAntiPatterns[0].Text) {
		t.Fatalf("shadow did not receive an isolated workspace and candidate policy: %+v", shadowHost.request)
	}
	equal(t, "baseline Git ref", git.run("rev-parse", "HEAD"), base)
	after := f.viewDossier(d.ID)
	equal(t, "baseline policy pin", after.Dossier.PolicyPackVer, before.Dossier.PolicyPackVer)
	if !reflect.DeepEqual(after.Dossier.Delivery, before.Dossier.Delivery) ||
		len(after.Attempts) != len(before.Attempts) || len(after.ArtifactLinks) != len(before.ArtifactLinks) ||
		len(after.SideEffects) != len(before.SideEffects) {
		t.Fatalf("shadow changed live delivery evidence")
	}
	equal(t, "shadow receipt", mustOutcome(t, runByID(t, after.Runs, shadow.ID)), domain.RunSucceeded)

	proposal = f.proposal(proposal.ID)
	if proposal.ShadowReport == nil || !proposal.ShadowReport.Passed || proposal.ShadowReport.PairedCount != 1 {
		t.Fatalf("expected a passing paired shadow report: %+v", proposal.ShadowReport)
	}
	req := kernel.StartExperimentRequest{
		ProposalID: proposal.ID, CanaryShare: evolution.DefaultCanaryShare, MinMeaningfulEffect: 0.01,
		ObservationWindow: evolution.DefaultObservationWindow, StopLossLine: 0.5,
		DefectMarginPP: evolution.DefaultDefectMarginPP, CorrectionMarginRel: evolution.DefaultCorrectionMarginRel, Alpha: evolution.DefaultAlpha,
	}
	experiment, err := f.l0.StartExperiment(f.ctx(), owner, req)
	check(t, err)
	equal(t, "canary share", experiment.CanaryShare, 0.10)
	equal(t, "canary state", experiment.State, domain.ExperimentActive)

	// Seed evidence for the competing proposal so the attempted start reaches
	// the isolation check. The live policy experiment came through all gates.
	auditProposal := proposal
	auditProposal.ID, auditProposal.Layer, auditProposal.State = f.ids.NewID(), domain.LayerAudit, domain.ProposalShadowing
	f.update(func(tx store.Tx) error {
		ev := f.event(domain.EventProposalCreated, domain.EntityProposal, auditProposal.ID, nil)
		return tx.InsertProposal(f.ctx(), auditProposal, ev)
	})
	competing := req
	competing.ProposalID = auditProposal.ID
	_, err = f.l0.StartExperiment(f.ctx(), owner, competing)
	expectError(t, err, evolution.ErrExperimentConflict)

	enrolled := f.replayCanaryAssignments(experiment)
	f.advance(24 * time.Hour)
	f.sweep()
	proposal = f.proposal(proposal.ID)
	report := proposal.CanaryReport
	if report == nil || !report.Passed || !report.CostLowerOrSimpler || report.StopLossTripped {
		t.Fatalf("expected a passing canary after the replayed outcomes: %+v", report)
	}
	for _, stats := range []domain.ArmITTStats{report.Control, report.Treatment} {
		equal(t, string(stats.Arm)+" ITT enrollment", stats.EnrolledCount, enrolled[stats.Arm])
		equal(t, string(stats.Arm)+" includes the unfinished and parked pair", stats.UnresolvedCount, 2)
	}
	for _, guardrail := range []domain.SequentialTestResult{report.DefectTest, report.CorrectionTest} {
		equal(t, guardrail.Metric+" rejection threshold", guardrail.Threshold, 20.0)
		if !guardrail.NonInferior || guardrail.EValue < guardrail.Threshold {
			t.Fatalf("canary guardrail did not show non-inferiority: %+v", guardrail)
		}
	}
	equal(t, "awaiting human approval", proposal.State, domain.ProposalAwaitingApproval)
	_, _, err = f.l0.ApproveProposal(f.ctx(), kernelActor, kernel.ApproveProposalRequest{ProposalID: proposal.ID})
	expectError(t, err, kernel.ErrForbidden)
	baselinePolicy := f.activeGenome(domain.TrackPolicyPack)
	approved, version, err := f.l0.ApproveProposal(f.ctx(), owner, kernel.ApproveProposalRequest{ProposalID: proposal.ID})
	check(t, err)
	equal(t, "human approval promotes", approved.State, domain.ProposalPromoted)
	equal(t, "promoted policy", version.Label, "policy-v2")

	// Second policy-layer promotion is blocked during the 7-day cooldown, while human rollback succeeds.
	_, err = f.promotePolicy(genome.PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
		Diff: domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{{ID: "cooldown-check", Name: "c", Spec: "true"}}},
	})
	expectError(t, err, genome.ErrCooldownActive)
	rolledBack, err := f.l0.RollbackGenome(f.ctx(), owner, kernel.RollbackGenomeRequest{
		Track: domain.TrackPolicyPack, Reason: "safe rollback after funnel promotion",
	})
	check(t, err)
	equal(t, "rolled back policy", rolledBack.Label, "policy-v3")
	equal(t, "rolled back from", *rolledBack.RolledBackFrom, version.Version)
	equal(t, "restored baseline payload", rolledBack.PayloadJSON, baselinePolicy.PayloadJSON)
	equal(t, "restored baseline hash", rolledBack.SHA256, baselinePolicy.SHA256)

	events := pairedEvents(t, f.db)
	equal(t, "paired promotion event", countEvents(events, domain.EventPolicyPromoted, domain.ID(version.Label)), 1)
	equal(t, "paired rollback event", countEvents(events, domain.EventPolicyRolledBack, domain.ID(rolledBack.Label)), 1)
}

func (f *m2Fleet) proposal(id domain.ID) domain.Proposal {
	f.t.Helper()
	var proposal domain.Proposal
	f.view(func(r store.Reader) (err error) {
		proposal, err = r.Proposal(f.ctx(), id)
		return err
	})
	return proposal
}

func (f *m2Fleet) replayCanaryAssignments(experiment domain.Experiment) map[domain.ExperimentArm]int {
	f.t.Helper()
	enrolled := make(map[domain.ExperimentArm]int)
	for cluster := 0; cluster < 300 && (enrolled[domain.ArmControl] < 40 || enrolled[domain.ArmTreatment] < 40); cluster++ {
		kr := f.newKR(fmt.Sprintf("Canary cluster %d", cluster))
		var prior domain.ExperimentAssignment
		for range 4 {
			d := f.create(domain.DossierDraft{
				KRID: kr, Intent: domain.IntentDraft{Goal: "Replay a canary response change"},
				ComplexityTier: new(domain.ComplexityM), TaskType: "patch", Tags: []string{"service"},
			})
			var assignments []domain.ExperimentAssignment
			f.view(func(r store.Reader) (err error) {
				assignments, err = r.DossierAssignments(f.ctx(), d.ID)
				return err
			})
			equal(f.t, "one assignment at dossier creation", len(assignments), 1)
			a := assignments[0]
			equal(f.t, "assignment experiment", a.ExperimentID, experiment.ID)
			equal(f.t, "dossier pin", d.PolicyPackVer, a.AssignedPolicyVer)
			if prior.Arm != "" {
				equal(f.t, "same cluster and stratum arm", a.Arm, prior.Arm)
				equal(f.t, "cluster key", a.ClusterKey, prior.ClusterKey)
				equal(f.t, "stratum", a.Stratum, prior.Stratum)
			}
			prior = a
			enrolled[a.Arm]++
			switch enrolled[a.Arm] {
			case 1:
				d.State = domain.DossierParked
				d.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "Replayed park"}
				f.recordSnapshot(d)
				continue
			case 2:
				continue // An unfinished dossier remains in the ITT denominator.
			}
			cost := 1.0
			if a.Arm == domain.ArmControl {
				cost = 2
				_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
					Payload: domain.SteerPayload{Approach: new("Bring the response back within scope")},
				})
				check(f.t, err)
				d = f.dossier(d.ID)
			}
			f.completedWorker(d, "router-v1", m1Runtime, true, cost)
			d = f.delivered(d, domain.DossierConfirmed)
			if a.Arm == domain.ArmControl {
				check(f.t, f.l0.ReportDefect(f.ctx(), owner, kernel.DefectReport{DossierID: d.ID}))
			}
		}
	}
	if enrolled[domain.ArmControl] < 40 || enrolled[domain.ArmTreatment] < 40 {
		f.t.Fatalf("fixture did not enroll enough dossiers in both arms: %v", enrolled)
	}
	return enrolled
}
