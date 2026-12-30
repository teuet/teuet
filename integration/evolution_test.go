package integration

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
)

func scopedProposal(failures []domain.ID) evolution.ProposalDraft {
	return evolution.ProposalDraft{
		Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
		SkipJustification: "The failure is stack-specific and still recurs on different runtimes",
		Title:             "Keep response changes within scope", NamedFailures: failures,
		Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{
			ID: "respect-response-scope", Tags: []string{"service"}, Text: "Use the existing response schema",
		}}},
	}
}

func TestM2ForbiddenZone(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	d := f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Protect fixed evaluation criteria"}})
	run := f.insertRun(domain.Run{
		Role: domain.RunProposer, Runtime: auditRuntime, NodeID: "proposal-node",
		LeaseEpoch: 1, RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
	})
	for _, field := range []string{"budget_caps", "detector_thresholds", "metric_definitions", "eval_cases"} {
		t.Run(field, func(t *testing.T) {
			draft := scopedProposal([]domain.ID{d.ID})
			draft.Diff.TargetFields = []string{field}
			_, err := f.l0.SubmitProposal(f.ctx(), nodePrincipal(run.NodeID), kernel.SubmitProposalRequest{
				RunID: &run.ID, LeaseEpoch: run.LeaseEpoch, Draft: draft,
			})
			expectError(t, err, genome.ErrForbiddenZone)
		})
	}
	rows, err := f.l0.Proposals(f.ctx(), nil)
	check(t, err)
	equal(t, "no forbidden proposal persisted", len(rows), 0)
	events := pairedEvents(t, f.db)
	equal(t, "forbidden writes have paired rejection events", countEvents(events, domain.EventForbiddenZoneBlocked, run.ID), 4)

	req := kernel.AddEvalCaseRequest{
		DossierID: d.ID, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
		EvidenceRefs: []string{"replay:scope"}, Description: "Fixed ground truth",
	}
	_, err = f.l0.AddEvalCase(f.ctx(), domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}, req)
	expectError(t, err, kernel.ErrForbidden)

	db := sqlLedger(t, f.path, false)
	_, err = db.ExecContext(f.ctx(), `
		INSERT INTO eval_cases (id, dossier_id, source, category, expected_finding, evidence_refs_json,
		  description, pattern_tags_json, recorded_at, curated_by, curated_by_kind, created_at)
		VALUES (?, ?, ?, ?, 1, '["replay:scope"]', ?, '[]', ?, ?, 'run', ?)`,
		"forbidden-case", d.ID, req.Source, req.Category, req.Description, f.clock.Now().UnixMicro(), run.ID, f.clock.Now().UnixMicro())
	if err == nil || !strings.Contains(err.Error(), "curated_by_kind") {
		t.Fatalf("expected SQL rejection on curated_by_kind, got %v", err)
	}
}
