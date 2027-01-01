package evolution_test

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/store"
)

// TestReplayUnscopedLensCoversNoCase reproduces the live-incident rubber-stamp: an audit lens
// with no pattern tags (e.g. "classify environment attempt failures") "applies to every brief",
// so before this fix it counted as covering every human eval case regardless of what the case's
// pattern actually is. Named cases here are about untested requirements, identifier confusion,
// and verification mismatch -- nothing to do with the lens's own failure pattern -- so an
// unscoped lens must cover none of them (SPEC §6.3, §6.4).
func TestReplayUnscopedLensCoversNoCase(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierRunning})
	f.seedSignalCluster("d-1", "d-2", now)

	f.update(func(tx store.Tx) error {
		for _, ec := range []domain.EvalCase{
			{ID: "ec-untested", DossierID: "d-1", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
				ExpectedFinding: true, Description: "untested requirement shipped", PatternTags: []string{"untested_requirements"},
				RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-identifier", DossierID: "d-1", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
				ExpectedFinding: true, Description: "identifier confusion", PatternTags: []string{"identifier_confusion"},
				RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-verify", DossierID: "d-2", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
				ExpectedFinding: true, Description: "verification mismatch", PatternTags: []string{"verification_mismatch"},
				RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
		} {
			dID := ec.DossierID
			if err := tx.InsertEvalCase(t.Context(), ec, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, ec.ID, &dID, baseTime)); err != nil {
				return err
			}
		}
		return nil
	})

	var prop domain.Proposal
	f.update(func(tx store.Tx) error {
		var err error
		prop, err = f.eng.CreateProposal(t.Context(), tx, human, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerAudit, LadderRung: domain.LadderProbe,
			Title: "Classify environment attempt failures", NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{UpsertLenses: []domain.Lens{{
				ID: "lens-env-failures", Kind: "audit", Name: "Classify environment attempt failures",
				Prompt: "Flag unclassified environment attempt failures.", Active: true,
			}}},
		}, now)
		if err != nil {
			return err
		}
		prop, err = f.eng.RunOfflineReplay(t.Context(), tx, prop.ID, now.Add(time.Minute))
		return err
	})

	if prop.ReplayReport == nil {
		t.Fatalf("expected a replay report, got %+v", prop)
	}
	if prop.ReplayReport.Passed || prop.State != domain.ProposalDraft {
		t.Fatalf("unscoped lens must not pass replay: %+v", prop)
	}
	if len(prop.ReplayReport.NamedCasesImproved) != 0 {
		t.Fatalf("unscoped lens must cover no case, got improved=%v", prop.ReplayReport.NamedCasesImproved)
	}
	if len(prop.ReplayReport.CoverageEvidence) != 0 {
		t.Fatalf("unscoped lens must produce no coverage evidence, got %+v", prop.ReplayReport.CoverageEvidence)
	}
}

// TestReplayScopedLensCoversOnlyMatchingTags checks the positive side of the same rule: a lens
// that does declare pattern tags covers a case only when a tag actually intersects the case's
// pattern tags, and leaves an unrelated case uncovered. The report also carries the guardrail id
// and matching tag as evidence for the improved case (SPEC §6.3, §6.4).
func TestReplayScopedLensCoversOnlyMatchingTags(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierRunning})
	f.seedSignalCluster("d-1", "d-2", now)

	f.update(func(tx store.Tx) error {
		for _, ec := range []domain.EvalCase{
			{ID: "ec-match", DossierID: "d-1", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
				ExpectedFinding: true, Description: "matches the lens's own pattern", PatternTags: []string{"rollback_missing"},
				RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
			{ID: "ec-unrelated", DossierID: "d-2", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
				ExpectedFinding: true, Description: "an unrelated failure pattern", PatternTags: []string{"identifier_confusion"},
				RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime},
		} {
			dID := ec.DossierID
			if err := tx.InsertEvalCase(t.Context(), ec, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, ec.ID, &dID, baseTime)); err != nil {
				return err
			}
		}
		return nil
	})

	var prop domain.Proposal
	f.update(func(tx store.Tx) error {
		var err error
		prop, err = f.eng.CreateProposal(t.Context(), tx, human, evolution.ProposalDraft{
			Track: domain.TrackPolicyPack, Layer: domain.LayerAudit, LadderRung: domain.LadderProbe,
			Title: "Flag missing rollback note", NamedFailures: []domain.ID{"d-1", "d-2"},
			Diff: domain.PolicyDiff{UpsertLenses: []domain.Lens{{
				ID: "lens-rollback", Kind: "audit", Name: "Flag missing rollback note",
				Prompt: "Flag findings whose fix lacks a documented rollback path.",
				Tags:   []string{"rollback_missing"}, Active: true,
			}}},
		}, now)
		if err != nil {
			return err
		}
		prop, err = f.eng.RunOfflineReplay(t.Context(), tx, prop.ID, now.Add(time.Minute))
		return err
	})

	if prop.ReplayReport == nil || !prop.ReplayReport.Passed || prop.State != domain.ProposalDraft {
		t.Fatalf("scoped lens should pass replay via the matching case: %+v", prop)
	}
	if got := prop.ReplayReport.NamedCasesImproved; len(got) != 1 || got[0] != "ec-match" {
		t.Fatalf("expected only ec-match improved, got %v", got)
	}
	if len(prop.ReplayReport.CoverageEvidence) != 1 {
		t.Fatalf("expected one coverage evidence entry, got %+v", prop.ReplayReport.CoverageEvidence)
	}
	ev := prop.ReplayReport.CoverageEvidence[0]
	if ev.CaseID != "ec-match" || ev.GuardrailID != "lens-rollback" || ev.Tag != "rollback_missing" {
		t.Fatalf("coverage evidence does not name the matching guardrail and tag: %+v", ev)
	}
}

func TestProposerBriefListsItemTags(t *testing.T) {
	f := newEvoFixture(t)
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning, Tags: []string{"Go", "api", "go"}})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierRunning, Tags: []string{"go"}})
	f.insertDossier(domain.Dossier{ID: "d-3", State: domain.DossierRunning, Tags: []string{"other"}})
	f.seedSignalCluster("d-1", "d-2", now)

	f.update(func(tx store.Tx) error {
		return tx.InsertEvalCase(t.Context(), domain.EvalCase{
			ID: "ec-1", DossierID: "d-1", Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
			ExpectedFinding: true, Description: "missing tests", PatternTags: []string{"case-only"},
			RecordedAt: baseTime, CuratedBy: human, CreatedAt: baseTime,
		}, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, "ec-1", ptr(domain.ID("d-1")), baseTime))
	})

	var triggers []evolution.ProposerTrigger
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = f.eng.CheckProposerTriggers(t.Context(), r, now.Add(time.Minute))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	var found *evolution.ProposerTrigger
	for i, trig := range triggers {
		if trig.Cluster.Kind == evolution.SignalEscapedDefect {
			found = &triggers[i]
		}
	}
	if found == nil {
		t.Fatalf("expected an escaped_defect trigger among %+v", triggers)
	}
	if !strings.Contains(found.Brief, "item_tags=[api:1, go:2]") || strings.Contains(found.Brief, "case-only") || strings.Contains(found.Brief, "other:1") {
		t.Fatalf("brief must count each cluster item once per tag: %s", found.Brief)
	}
	if !strings.Contains(found.Brief, "An anti-pattern applies only to items with one of its tags") {
		t.Fatalf("brief lacks the matching rule: %s", found.Brief)
	}
}

func TestAntiPatternMustReachNamedItems(t *testing.T) {
	f := newEvoFixture(t)
	ctx := t.Context()
	now := baseTime.Add(time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning, Tags: []string{"Go"}})
	f.insertDossier(domain.Dossier{ID: "d-2", State: domain.DossierRunning})
	f.insertDossier(domain.Dossier{ID: "d-3", State: domain.DossierRunning, Tags: []string{"web"}})
	f.seedSignalCluster("d-1", "d-2", now)
	draft := evolution.ProposalDraft{
		Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
		Title: "Keep the change focused", SkipJustification: "Scope requires judgment",
		NamedFailures: []domain.ID{"d-1", "d-2"},
		Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{
			{ID: "first", Tags: []string{"go"}, Text: "Avoid unrelated files"},
			{ID: "second", Tags: []string{"web"}, Text: "Avoid unrelated changes"},
		}},
	}
	f.update(func(tx store.Tx) error {
		_, err := f.eng.CreateProposal(ctx, tx, proposer, draft, now)
		if err == nil {
			t.Error("accepted a tag found only outside the named failures")
		} else {
			for _, want := range []string{"second", "2 items", "item_tags=[go:1]"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal lacks %q: %v", want, err)
				}
			}
		}
		rows, err := tx.Proposals(ctx, nil)
		if err != nil {
			return err
		}
		pack, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
		if err != nil {
			return err
		}
		if len(rows) != 0 || pack.Version != 1 {
			t.Fatalf("refusal left %d proposals and policy version %d", len(rows), pack.Version)
		}
		return nil
	})
	draft.Diff.AddAntiPatterns = draft.Diff.AddAntiPatterns[:1]
	f.update(func(tx store.Tx) error {
		p, err := f.eng.CreateProposal(ctx, tx, proposer, draft, now)
		if err == nil && p.State != domain.ProposalPromoted {
			t.Errorf("matching proposal did not start: %s", p.State)
		}
		return err
	})
}

func TestWaitingAntiPatternMustReachItems(t *testing.T) {
	f := newEvoFixture(t)
	ctx := t.Context()
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierRunning, Tags: []string{"go"}})
	f.update(func(tx store.Tx) error {
		for _, tag := range []string{"api", "go"} {
			p := domain.Proposal{
				ID: domain.ID(tag), Title: tag, CreatedBy: proposer, Track: domain.TrackPolicyPack,
				Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern, SkipJustification: "Scope requires judgment",
				State: domain.ProposalDraft, CreatedAt: baseTime, UpdatedAt: baseTime, ExpiresAt: baseTime.Add(24 * time.Hour), BaseGenomeVer: 1,
				Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{ID: domain.ID(tag), Tags: []string{tag}, Text: "Keep changes focused"}}},
			}
			if err := tx.InsertProposal(ctx, p, f.ev(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil, baseTime)); err != nil {
				return err
			}
		}
		if err := f.eng.TryStartWaiting(ctx, tx, baseTime.Add(time.Hour)); err != nil {
			return err
		}
		waiting, err := tx.Proposal(ctx, "api")
		if err != nil {
			return err
		}
		started, err := tx.Proposal(ctx, "go")
		if err != nil {
			return err
		}
		if waiting.State != domain.ProposalDraft || started.State != domain.ProposalPromoted {
			t.Errorf("unmatched draft %s, matching draft %s", waiting.State, started.State)
		}
		return nil
	})
}
