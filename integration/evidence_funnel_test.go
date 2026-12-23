package integration

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

func TestM2EvidenceFunnel(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	git := newGitRepo(t)
	git.commit("Baseline")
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
			f.delivered(d, domain.DossierRunning)
			failures = append(failures, d.ID)
		}
	}

	baselinePolicy := f.activeGenome(domain.TrackPolicyPack)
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

	// Automatic anti-pattern proposal enters the active policy pack under comparison without a
	// start command or human approval.
	equal(t, "auto-comparing proposal state", proposal.State, domain.ProposalPromoted)
	comparingPolicy := f.activeGenome(domain.TrackPolicyPack)
	equal(t, "comparing policy label", comparingPolicy.Label, "policy-v2")
	comparingPayload := decodeJSON[domain.PolicyPackPayload](t, []byte(comparingPolicy.PayloadJSON))
	equal(t, "comparing anti-pattern count", len(comparingPayload.AntiPatterns), 1)
	equal(t, "comparing anti-pattern state", comparingPayload.AntiPatterns[0].State, domain.RuleComparing)

	// New items split across halves deterministically without any separate experiment table.
	var inTreatment, inControl int
	for range 12 {
		item := f.create(domain.DossierDraft{
			Intent: domain.IntentDraft{Goal: "Check anti-pattern half"}, Tags: []string{"service"},
		})
		equal(t, "item pinned to comparing policy", item.PolicyPackVer, "policy-v2")
		var brief genome.BriefContext
		f.view(func(r store.Reader) (err error) {
			brief, err = genome.ResolveBrief(f.ctx(), r, item.PolicyPackVer, domain.RunWorker, item.Tags, item.ID)
			return err
		})
		if len(brief.AntiPatterns) == 1 {
			inTreatment++
		} else {
			inControl++
		}
	}
	if inTreatment == 0 || inControl == 0 {
		t.Fatalf("expected both comparison halves populated, got treatment=%d control=%d", inTreatment, inControl)
	}

	// Optional offline replay records evidence without changing proposal state.
	proposal, err = f.l0.RunProposalReplay(f.ctx(), owner, proposal.ID)
	check(t, err)
	equal(t, "replay keeps state", proposal.State, domain.ProposalPromoted)
	if proposal.ReplayReport == nil || !proposal.ReplayReport.Passed || len(proposal.ReplayReport.NamedCasesImproved) == 0 {
		t.Fatalf("expected held-out named-case replay improvement: %+v", proposal.ReplayReport)
	}

	// Human rollback restores the baseline policy payload cleanly.
	rolledBack, err := f.l0.RollbackGenome(f.ctx(), owner, kernel.RollbackGenomeRequest{
		Track: domain.TrackPolicyPack, ToVersion: new(baselinePolicy.Version), Reason: "safe rollback after funnel promotion",
	})
	check(t, err)
	equal(t, "rolled back policy", rolledBack.Label, "policy-v3")
	equal(t, "rolled back from", *rolledBack.RolledBackFrom, comparingPolicy.Version)
	equal(t, "restored baseline payload", rolledBack.PayloadJSON, baselinePolicy.PayloadJSON)
	equal(t, "restored baseline hash", rolledBack.SHA256, baselinePolicy.SHA256)

	events := pairedEvents(t, f.db)
	equal(t, "paired promotion event", countEvents(events, domain.EventPolicyPromoted, domain.ID(comparingPolicy.Label)), 1)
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
