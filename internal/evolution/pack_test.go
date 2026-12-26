package evolution_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func TestPolicyPackExportImport(t *testing.T) {
	source, destination := newEvoFixture(t), newEvoFixture(t)
	ctx := t.Context()
	now := baseTime.Add(time.Hour)
	verifier := domain.VerifierScript{ID: "check-tests", Name: "Test probe", Spec: "go test ./... && true", Tags: []string{"missing_tests"}}
	var sourceVersion domain.GenomeVersion
	source.update(func(tx store.Tx) error {
		var err error
		sourceVersion, err = source.gm.PromotePolicyPack(ctx, tx, human, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Diff: domain.PolicyDiff{
				AddVerifierScripts: []domain.VerifierScript{verifier},
				Thresholds:         &domain.PolicyThresholds{AutoParkDays: 9},
			},
		}, now)
		return err
	})
	data, err := genome.ExportPolicyPack(sourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	// A historical version exports the same bytes after its active bit changes.
	sourceVersion.Active = false
	again, err := genome.ExportPolicyPack(sourceVersion)
	if err != nil || !bytes.Equal(data, again) {
		t.Fatalf("export bytes changed: %v", err)
	}
	archive, err := genome.DecodePolicyPackArchive(data)
	if err != nil || archive.Format != "teuet.policy_pack/v1" || archive.Version != 2 || archive.SHA256 != sourceVersion.SHA256 ||
		archive.ParentVer == nil || *archive.ParentVer != 1 || archive.Provenance.CreatedBy != human.ID || string(archive.Content) != sourceVersion.PayloadJSON {
		t.Fatalf("archive does not match source version: %+v, %v", archive, err)
	}
	if archive.SHA256 != domain.Hash(fmt.Sprintf("%x", sha256.Sum256(archive.Content))) {
		t.Fatal("archive sha256 does not match its content")
	}

	for _, id := range []domain.ID{"local-1", "local-2"} {
		destination.insertDossier(domain.Dossier{ID: id, State: domain.DossierRunning})
	}
	destination.seedSignalCluster("local-1", "local-2", now)
	destination.update(func(tx store.Tx) error {
		active, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
		if err != nil {
			return err
		}
		unchanged, err := genome.ExportPolicyPack(active)
		if err != nil {
			return err
		}
		p, err := destination.eng.CreateProposal(ctx, tx, human, evolution.ProposalDraft{PolicyPackArchive: unchanged}, now)
		if err != nil || p.ID != "" {
			return fmt.Errorf("identical import should be a no-op: %s, %v", p.ID, err)
		}
		local := domain.ID("local-1")
		positive := domain.EvalCase{
			ID: "local-case", DossierID: local, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryExecutionDefect,
			ExpectedFinding: true, Description: "Missing tests", PatternTags: verifier.Tags, RecordedAt: baseTime, CreatedAt: baseTime, CuratedBy: human,
		}
		if err := tx.InsertEvalCase(ctx, positive, destination.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, positive.ID, &local, baseTime)); err != nil {
			return err
		}
		p, err = destination.eng.CreateProposal(ctx, tx, human, evolution.ProposalDraft{PolicyPackArchive: data}, now)
		if err != nil || p.State != domain.ProposalDraft || p.BaseGenomeVer != active.Version || !slices.Equal(p.NamedFailures, []domain.ID{"local-1", "local-2"}) {
			return fmt.Errorf("import should create a normal draft on the local base: %+v, %v", p, err)
		}
		preview, err := genome.ProposalPolicy(ctx, tx, p)
		if err != nil || len(preview.VerifierScripts) != 1 || preview.VerifierScripts[0].Spec != verifier.Spec ||
			p.Diff.Thresholds == nil || *p.Diff.Thresholds != (domain.PolicyThresholds{AutoParkDays: 9}) {
			return fmt.Errorf("proposal preview does not reconstruct the imported policy: %+v, %v", preview, err)
		}
		p, err = destination.eng.RunOfflineReplay(ctx, tx, p.ID, now.Add(time.Minute))
		if err != nil || p.State != domain.ProposalDraft || p.ReplayReport == nil || !p.ReplayReport.Passed {
			return fmt.Errorf("imported proposal did not run normal replay: %+v, %v", p, err)
		}
		got, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
		if err != nil || got.Version != active.Version || got.SHA256 != active.SHA256 {
			return fmt.Errorf("import changed the active genome: %+v, %v", got, err)
		}
		proposals, err := tx.Proposals(ctx, nil)
		if err != nil || len(proposals) != 1 || proposals[0].ID != p.ID {
			return fmt.Errorf("expected only the changed import to create a proposal: %v, %v", proposals, err)
		}
		return nil
	})
}

func TestPolicyPackImportRejectsInvalidArchive(t *testing.T) {
	f := newEvoFixture(t)
	ctx := t.Context()
	f.update(func(tx store.Tx) error {
		active, payload, err := genome.ReadPolicyPack(ctx, tx, "")
		if err != nil {
			return err
		}
		data, err := genome.ExportPolicyPack(active)
		if err != nil {
			return err
		}
		tampered := bytes.Replace(data, []byte(active.SHA256), []byte(strings.Repeat("0", 64)), 1)
		forbidden := bytes.Replace(data, []byte(`"diff":{}`), []byte(`"diff":{"target_fields":["budget_caps.daily"]}`), 1)
		for i := 0; i <= genome.MaxGlobalRules; i++ {
			id := fmt.Sprintf("rule-%d", i)
			payload.GlobalRules = append(payload.GlobalRules, domain.GlobalRule{ID: domain.ID(id), Text: id, AddedAt: baseTime})
		}
		content, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		active.PayloadJSON = string(content)
		active.SHA256 = domain.Hash(fmt.Sprintf("%x", sha256.Sum256(content)))
		overCap, err := genome.ExportPolicyPack(active)
		if err != nil {
			return err
		}
		for _, tc := range []struct {
			name    string
			data    []byte
			match   string
			wantErr error
		}{
			{name: "unknown format", data: bytes.Replace(data, []byte("teuet.policy_pack/v1"), []byte("teuet.policy_pack/v2"), 1), match: "unsupported policy pack archive format"},
			{name: "tampered sha256", data: tampered, match: "sha256 mismatch"},
			{name: "forbidden zone", data: forbidden, wantErr: genome.ErrForbiddenZone},
			{name: "rule cap", data: overCap, wantErr: genome.ErrRuleCapExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, err := f.eng.CreateProposal(ctx, tx, human, evolution.ProposalDraft{PolicyPackArchive: tc.data}, baseTime)
				if p.ID != "" || err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) || (tc.match != "" && !strings.Contains(err.Error(), tc.match)) {
					t.Fatalf("import = (%s, %v), want %v %q", p.ID, err, tc.wantErr, tc.match)
				}
			})
		}
		proposals, err := tx.Proposals(ctx, nil)
		if err != nil || len(proposals) != 0 {
			return fmt.Errorf("invalid imports created proposals: %v, %v", proposals, err)
		}
		return nil
	})
}

func TestPolicyPackImportStagesExecutionBeforeAudit(t *testing.T) {
	source, dest := newEvoFixture(t), newEvoFixture(t)
	ctx, now := t.Context(), baseTime.Add(time.Hour)
	worker := domain.VerifierScript{ID: "probe", Name: "Probe", Spec: "true"}
	lens := domain.Lens{ID: "audit", Kind: "audit", Name: "Audit scope", Prompt: "Check scope", Active: true}
	var archive []byte
	source.update(func(tx store.Tx) error {
		_, err := source.gm.PromotePolicyPack(ctx, tx, human, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Diff: domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{worker}},
		}, now)
		if err != nil {
			return err
		}
		v, err := source.gm.PromotePolicyPack(ctx, tx, human, genome.PromotePolicyRequest{
			Layer: domain.LayerAudit, LadderRung: domain.LadderProbe,
			Diff: domain.PolicyDiff{UpsertLenses: []domain.Lens{lens}},
		}, now)
		if err != nil {
			return err
		}
		archive, err = genome.ExportPolicyPack(v)
		return err
	})
	for _, id := range []domain.ID{"local-1", "local-2"} {
		dest.insertDossier(domain.Dossier{ID: id, State: domain.DossierRunning})
	}
	dest.seedSignalCluster("local-1", "local-2", now)
	dest.update(func(tx store.Tx) error {
		draft := evolution.ProposalDraft{PolicyPackArchive: archive}
		p, err := dest.eng.CreateProposal(ctx, tx, human, draft, now)
		if err != nil || p.State != domain.ProposalPromoted || p.Layer != domain.LayerPolicy || len(p.Diff.AddVerifierScripts) != 1 || len(p.Diff.UpsertLenses) != 0 {
			return fmt.Errorf("first import should apply only the verifier scripts: %+v, %v", p, err)
		}
		p, err = dest.eng.CreateProposal(ctx, tx, human, draft, now.Add(time.Minute))
		if err != nil || p.Layer != domain.LayerAudit || len(p.Diff.UpsertLenses) != 1 || len(p.Diff.AddVerifierScripts) != 0 {
			return fmt.Errorf("next import should stage only audit: %+v, %v", p, err)
		}
		return nil
	})
}

func verifierArchive(tx store.Reader, t *testing.T, scripts ...domain.VerifierScript) ([]byte, error) {
	t.Helper()
	v, pack, err := genome.ReadPolicyPack(t.Context(), tx, "")
	if err != nil {
		return nil, err
	}
	pack.VerifierScripts = scripts
	content, err := json.Marshal(pack)
	if err != nil {
		return nil, err
	}
	v.PayloadJSON, v.SHA256 = string(content), domain.SHA256Hex(content)
	// Source provenance does not authorize the import.
	v.CreatedBy = human
	v.DiffJSON = `{"reason":"Check the merged branch"}`
	return genome.ExportPolicyPack(v)
}

func TestManualVerifierImportSurvivesPolicyRollback(t *testing.T) {
	f := newEvoFixture(t)
	ctx, now := t.Context(), baseTime.Add(time.Hour)
	check := domain.VerifierScript{ID: "suite", Name: "Suite", Spec: "true"}
	supervisor := domain.Principal{ID: human.ID, Kind: domain.PrincipalL3}
	f.update(func(tx store.Tx) error {
		base, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
		if err != nil {
			return err
		}
		var firstManualVersion int64
		for i, actor := range []domain.Principal{proposer, human, supervisor, supervisor} {
			at := now.Add(time.Duration(i) * time.Minute)
			scripts := []domain.VerifierScript{check}
			if i == 2 {
				check.Spec = "test -f go.mod"
				scripts = []domain.VerifierScript{check}
			}
			if i == 3 {
				scripts = nil
			}
			raw, err := verifierArchive(tx, t, scripts...)
			if err != nil {
				return err
			}
			draft := evolution.ProposalDraft{PolicyPackArchive: raw}
			if actor == proposer {
				draft.ProposerRunID = &actor.ID
			}
			p, err := f.eng.CreateProposal(ctx, tx, actor, draft, at)
			if actor == proposer {
				if !errors.Is(err, evolution.ErrProposalThrottled) || !strings.Contains(err.Error(), "3 occurrences of the same failure across at least 2 items") {
					return fmt.Errorf("proposer imported a human archive without evidence: %+v, %v", p, err)
				}
				continue
			}
			if err != nil || p.State != domain.ProposalPromoted || p.CreatedBy != actor || p.Diff.Reason != "Check the merged branch" ||
				p.PromotedGenomeVer == nil || !p.ExpiresAt.IsZero() || len(p.NamedFailures) != 0 {
				return fmt.Errorf("manual import %d: %+v, %v", i, p, err)
			}
			recorded, err := tx.Proposal(ctx, p.ID)
			if err != nil || !recorded.ExpiresAt.IsZero() || !recorded.CreatedAt.Equal(at) || recorded.CreatedBy != actor || recorded.Diff.Reason != p.Diff.Reason {
				return fmt.Errorf("manual import history %d: %+v, %v", i, recorded, err)
			}
			// Roll back to the seed after addition and replacement, and to the
			// original active check after removal.
			target := base.Version
			if i == 1 {
				firstManualVersion = *p.PromotedGenomeVer
			} else if i == 3 {
				target = firstManualVersion
			}
			if _, err := f.gm.PromotePolicyPack(ctx, tx, human, genome.PromotePolicyRequest{
				Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
				Diff: domain.PolicyDiff{AddVerifierScripts: []domain.VerifierScript{{ID: "other", Name: "Other", Spec: "true"}}},
			}, at); err != nil {
				return err
			}
			if _, err := f.gm.Rollback(ctx, tx, human, genome.RollbackRequest{Track: domain.TrackPolicyPack, ToVersion: &target}, at); err != nil {
				return err
			}
			_, got, err := genome.ReadPolicyPack(ctx, tx, "")
			if err != nil || len(got.VerifierScripts) != len(scripts) {
				return fmt.Errorf("rollback after import %d: %+v, %v", i, got.VerifierScripts, err)
			}
			if len(scripts) > 0 {
				v := got.VerifierScripts[0]
				if v.ID != check.ID || v.Spec != check.Spec || !v.AddedAt.Equal(at) || v.SourceProposalID == nil || *v.SourceProposalID != p.ID {
					return fmt.Errorf("rollback restored a different script: %+v", v)
				}
			}
		}
		return nil
	})
}

func TestManualVerifierImportRespectsPersonCheckApproval(t *testing.T) {
	f := newEvoFixture(t)
	ctx, now := t.Context(), baseTime.Add(time.Hour)
	rule := domain.GlobalRule{ID: "check-tests", Text: "Check the tests", Role: domain.RunReviewer,
		Relay: &domain.MessageRelay{OnBehalfOf: human.ID}, State: domain.RuleActive}
	script := domain.VerifierScript{ID: "tests", Name: "Tests", Spec: "go test ./...", RuleID: &rule.ID}
	f.update(func(tx store.Tx) error {
		_, err := f.gm.PromotePolicyPack(ctx, tx, human, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule, SkipJustification: "Record the review rule and its check.",
			Diff: domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{rule}, AddVerifierScripts: []domain.VerifierScript{script}, RuleID: &rule.ID},
		}, baseTime)
		return err
	})
	for _, tc := range []struct {
		name    string
		scripts []domain.VerifierScript
	}{
		{name: "remove"},
		{name: "loosen", scripts: []domain.VerifierScript{{ID: script.ID, Name: script.Name, Spec: "true"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := f.db.Update(ctx, func(tx store.Tx) error {
				raw, err := verifierArchive(tx, t, tc.scripts...)
				if err != nil {
					return err
				}
				_, err = f.eng.CreateProposal(ctx, tx, domain.Principal{ID: human.ID, Kind: domain.PrincipalL3},
					evolution.ProposalDraft{PolicyPackArchive: raw}, now)
				return err
			})
			if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "alice, who must approve") {
				t.Fatalf("supervisor import error = %v, want person's approval", err)
			}
		})
	}
	f.update(func(tx store.Tx) error {
		raw, err := verifierArchive(tx, t)
		if err != nil {
			return err
		}
		p, err := f.eng.CreateProposal(ctx, tx, human, evolution.ProposalDraft{PolicyPackArchive: raw}, now)
		if err != nil || p.State != domain.ProposalPromoted || len(p.Diff.RemoveVerifierIDs) != 1 {
			return fmt.Errorf("person's removal = %+v, %v", p, err)
		}
		return nil
	})
}

func TestPolicyPackProposalValidatesLayer(t *testing.T) {
	f := newEvoFixture(t)
	ctx, now := t.Context(), baseTime.Add(time.Hour)
	for _, id := range []domain.ID{"local-1", "local-2"} {
		f.insertDossier(domain.Dossier{ID: id, State: domain.DossierRunning})
	}
	f.seedSignalCluster("local-1", "local-2", now)
	f.update(func(tx store.Tx) error {
		_, err := f.gm.PromotePolicyPack(ctx, tx, human, genome.PromotePolicyRequest{
			Layer: domain.LayerAudit, LadderRung: domain.LadderProbe,
			Diff: domain.PolicyDiff{UpsertLenses: []domain.Lens{{ID: "audit", Kind: "audit", Name: "Audit", Prompt: "Check scope"}}},
		}, now)
		if err != nil {
			return err
		}
		for _, tc := range []struct {
			layer domain.EvolutionLayer
			diff  domain.PolicyDiff
		}{
			{domain.LayerPolicy, domain.PolicyDiff{RemoveLensIDs: []domain.ID{"audit"}}},
			{domain.LayerAudit, domain.PolicyDiff{BriefTemplates: map[domain.RunRole]string{domain.RunWorker: "worker"}}},
			{domain.LayerAudit, domain.PolicyDiff{
				RemoveLensIDs:  []domain.ID{"audit"},
				BriefTemplates: map[domain.RunRole]string{domain.RunWorker: "worker"},
			}},
		} {
			p, err := f.eng.CreateProposal(ctx, tx, human, evolution.ProposalDraft{
				Track: domain.TrackPolicyPack, Layer: tc.layer, LadderRung: domain.LadderProbe,
				Title: "Check policy layer", NamedFailures: []domain.ID{"local-1", "local-2"}, Diff: tc.diff,
			}, now)
			if err == nil || p.ID != "" {
				return fmt.Errorf("invalid %s change was accepted: %+v", tc.layer, p)
			}
		}
		return nil
	})
}
