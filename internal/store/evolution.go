package store

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func optionalPrincipal(p *domain.Principal) (any, any) {
	if p == nil {
		return nil, nil
	}
	return nullString(string(p.ID)), nullString(string(p.Kind))
}

func utcPtr(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	at := domain.UTC(*value)
	return &at
}

func normalizeArmITTStats(s domain.ArmITTStats) domain.ArmITTStats {
	s.ConfirmedRate = normalizeReading(s.ConfirmedRate)
	s.MeanCostUSD = normalizeReading(s.MeanCostUSD)
	s.CorrectionsPerConfirm = normalizeReading(s.CorrectionsPerConfirm)
	s.DefectRate = normalizeReading(s.DefectRate)
	return s
}

func normalizeReplayReport(r *domain.ReplayReport) *domain.ReplayReport {
	if r == nil {
		return nil
	}
	cp := *r
	cp.EvaluatedAt = domain.UTC(cp.EvaluatedAt)
	return &cp
}

func normalizeShadowReport(r *domain.ShadowReport) *domain.ShadowReport {
	if r == nil {
		return nil
	}
	cp := *r
	cp.BaselineMeanCost = normalizeReading(cp.BaselineMeanCost)
	cp.CandidateMeanCost = normalizeReading(cp.CandidateMeanCost)
	cp.EvaluatedAt = domain.UTC(cp.EvaluatedAt)
	return &cp
}

func normalizeCanaryReport(r *domain.CanaryReport) *domain.CanaryReport {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Control = normalizeArmITTStats(cp.Control)
	cp.Treatment = normalizeArmITTStats(cp.Treatment)
	cp.EvaluatedAt = domain.UTC(cp.EvaluatedAt)
	return &cp
}

func normalizePolicyDiff(d domain.PolicyDiff) domain.PolicyDiff {
	d.AddVerifierScripts = slices.Clone(d.AddVerifierScripts)
	for i := range d.AddVerifierScripts {
		d.AddVerifierScripts[i].AddedAt = domain.UTC(d.AddVerifierScripts[i].AddedAt)
	}
	d.AddAntiPatterns = slices.Clone(d.AddAntiPatterns)
	for i := range d.AddAntiPatterns {
		d.AddAntiPatterns[i].AddedAt = domain.UTC(d.AddAntiPatterns[i].AddedAt)
		d.AddAntiPatterns[i].LastMatchedAt = utcPtr(d.AddAntiPatterns[i].LastMatchedAt)
	}
	d.AddGlobalRules = slices.Clone(d.AddGlobalRules)
	for i := range d.AddGlobalRules {
		d.AddGlobalRules[i].AddedAt = domain.UTC(d.AddGlobalRules[i].AddedAt)
		d.AddGlobalRules[i].LastMatchedAt = utcPtr(d.AddGlobalRules[i].LastMatchedAt)
	}
	d.UpsertLenses = slices.Clone(d.UpsertLenses)
	for i := range d.UpsertLenses {
		d.UpsertLenses[i].ValidatedAt = utcPtr(d.UpsertLenses[i].ValidatedAt)
	}
	if d.RouterOverrides != nil {
		ro := *d.RouterOverrides
		ro.Arms = slices.Clone(ro.Arms)
		for i := range ro.Arms {
			ro.Arms[i].LastUpdatedAt = domain.UTC(ro.Arms[i].LastUpdatedAt)
		}
		d.RouterOverrides = &ro
	}
	return d
}

const auditFindingColumns = `id, dossier_id, category, severity, evidence_refs_json, evidence_hash, dedupe_key,
	recommended_action, scope, addressee, shard_key, auditor_run_id, policy_pack_ver, state, held_from_digest,
	decision_by_id, decision_by_kind, dismissal_source, source_msg_id, quote, created_at, expires_at, decided_at`

func scanAuditFinding(row scanner) (domain.AuditFinding, error) {
	var d domain.AuditFinding
	var decisionByID *domain.ID
	var decisionByKind domain.PrincipalKind
	err := row.Scan(&d.ID, &d.DossierID, &d.Category, &d.Severity, jsonColumn{value: &d.EvidenceRefs},
		&d.EvidenceHash, &d.DedupeKey, &d.RecommendedAction, &d.Scope, &d.Addressee, &d.ShardKey,
		&d.AuditorRunID, &d.PolicyPackVer, &d.State, &d.HeldFromDigest,
		&decisionByID, textColumn(&decisionByKind), textColumn(&d.DismissalSource),
		textColumn(&d.SourceMsgID), textColumn(&d.Quote),
		timestampColumn{&d.CreatedAt}, timestampColumn{&d.ExpiresAt}, timestampColumn{&d.DecidedAt})
	if err != nil {
		return d, err
	}
	if decisionByID != nil {
		d.DecisionBy = &domain.Principal{ID: *decisionByID, Kind: decisionByKind}
	}
	return d, nil
}

func auditFindingValues(d domain.AuditFinding) []any {
	decByID, decByKind := optionalPrincipal(d.DecisionBy)
	return []any{d.ID, d.DossierID, d.Category, d.Severity, jsonArray(d.EvidenceRefs),
		d.EvidenceHash, d.DedupeKey, d.RecommendedAction, d.Scope, d.Addressee, d.ShardKey,
		d.AuditorRunID, d.PolicyPackVer, d.State, d.HeldFromDigest,
		decByID, decByKind, nullString(string(d.DismissalSource)),
		nullString(d.SourceMsgID), nullString(d.Quote),
		d.CreatedAt.UnixMicro(), d.ExpiresAt.UnixMicro(), unixMicro(d.DecidedAt)}
}

func (r *ledgerReader) AuditFinding(ctx context.Context, id domain.ID) (domain.AuditFinding, error) {
	return readOne(ctx, r.tx, scanAuditFinding, "SELECT "+auditFindingColumns+" FROM audit_findings WHERE id = ?", id)
}

func (r *ledgerReader) AuditFindings(ctx context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error) {
	return readFilteredList(ctx, r.tx, scanAuditFinding, "SELECT "+auditFindingColumns+" FROM audit_findings", "dossier_id = ?", "id", dossierID)
}

const blindSampleColumns = `id, week_key, dossier_id, state, missed_category, notes, evidence_refs_json,
	reviewer_id, reviewer_kind, selected_at, reviewed_at`

func scanBlindSample(row scanner) (domain.BlindSample, error) {
	var d domain.BlindSample
	var reviewerID *domain.ID
	var reviewerKind domain.PrincipalKind
	err := row.Scan(&d.ID, &d.WeekKey, &d.DossierID, &d.State, &d.MissedCategory, &d.Notes,
		jsonColumn{value: &d.EvidenceRefs}, &reviewerID, textColumn(&reviewerKind),
		timestampColumn{&d.SelectedAt}, timestampColumn{&d.ReviewedAt})
	if err != nil {
		return d, err
	}
	if reviewerID != nil {
		d.Reviewer = &domain.Principal{ID: *reviewerID, Kind: reviewerKind}
	}
	return d, nil
}

func blindSampleValues(d domain.BlindSample) []any {
	revID, revKind := optionalPrincipal(d.Reviewer)
	return []any{d.ID, d.WeekKey, d.DossierID, d.State, d.MissedCategory, d.Notes,
		jsonArray(d.EvidenceRefs), revID, revKind, d.SelectedAt.UnixMicro(), unixMicro(d.ReviewedAt)}
}

func (r *ledgerReader) BlindSample(ctx context.Context, id domain.ID) (domain.BlindSample, error) {
	return readOne(ctx, r.tx, scanBlindSample, "SELECT "+blindSampleColumns+" FROM blind_samples WHERE id = ?", id)
}

func (r *ledgerReader) BlindSamples(ctx context.Context, weekKey string) ([]domain.BlindSample, error) {
	query := "SELECT " + blindSampleColumns + " FROM blind_samples"
	if weekKey != "" {
		return readList(ctx, r.tx, scanBlindSample, query+" WHERE week_key = ? ORDER BY id", weekKey)
	}
	return readList(ctx, r.tx, scanBlindSample, query+" ORDER BY id")
}

const evalCaseColumns = `id, dossier_id, source, category, expected_finding, evidence_refs_json,
	description, pattern_tags_json, recorded_at, curated_by, curated_by_kind, created_at`

func scanEvalCase(row scanner) (domain.EvalCase, error) {
	var d domain.EvalCase
	err := row.Scan(&d.ID, &d.DossierID, &d.Source, &d.Category, &d.ExpectedFinding,
		jsonColumn{value: &d.EvidenceRefs}, &d.Description, jsonColumn{value: &d.PatternTags},
		timestampColumn{&d.RecordedAt}, &d.CuratedBy.ID, &d.CuratedBy.Kind, timestampColumn{&d.CreatedAt})
	return d, err
}

func evalCaseValues(d domain.EvalCase) []any {
	return []any{d.ID, d.DossierID, d.Source, d.Category, d.ExpectedFinding,
		jsonArray(d.EvidenceRefs), d.Description, jsonArray(d.PatternTags),
		d.RecordedAt.UnixMicro(), d.CuratedBy.ID, d.CuratedBy.Kind, d.CreatedAt.UnixMicro()}
}

func (r *ledgerReader) EvalCase(ctx context.Context, id domain.ID) (domain.EvalCase, error) {
	return readOne(ctx, r.tx, scanEvalCase, "SELECT "+evalCaseColumns+" FROM eval_cases WHERE id = ?", id)
}

func (r *ledgerReader) EvalCases(ctx context.Context) ([]domain.EvalCase, error) {
	return readList(ctx, r.tx, scanEvalCase, "SELECT "+evalCaseColumns+" FROM eval_cases ORDER BY id")
}

const genomeVersionColumns = `track, ver, label, sha256, parent_ver, created_by, created_by_kind,
	proposal_id, layer, active, rolled_back_from, diff_json, payload_json, created_at`

func scanGenomeVersion(row scanner) (domain.GenomeVersion, error) {
	var d domain.GenomeVersion
	err := row.Scan(&d.Track, &d.Version, &d.Label, &d.SHA256, &d.ParentVer,
		&d.CreatedBy.ID, &d.CreatedBy.Kind, &d.ProposalID, &d.Layer, &d.Active,
		&d.RolledBackFrom, &d.DiffJSON, &d.PayloadJSON, timestampColumn{&d.CreatedAt})
	return d, err
}

func genomeVersionValues(d domain.GenomeVersion) []any {
	return []any{d.Track, d.Version, d.Label, d.SHA256, d.ParentVer,
		d.CreatedBy.ID, d.CreatedBy.Kind, d.ProposalID, d.Layer, d.Active,
		d.RolledBackFrom, d.DiffJSON, d.PayloadJSON, d.CreatedAt.UnixMicro()}
}

func (r *ledgerReader) GenomeVersion(ctx context.Context, track domain.GenomeTrack, ver int64) (domain.GenomeVersion, error) {
	return readOne(ctx, r.tx, scanGenomeVersion,
		"SELECT "+genomeVersionColumns+" FROM genome_versions WHERE track = ? AND ver = ?", track, ver)
}

func (r *ledgerReader) ActiveGenome(ctx context.Context, track domain.GenomeTrack) (domain.GenomeVersion, error) {
	return readOne(ctx, r.tx, scanGenomeVersion,
		"SELECT "+genomeVersionColumns+" FROM genome_versions WHERE track = ? AND active = ?", track, true)
}

func (r *ledgerReader) GenomeVersions(ctx context.Context, track domain.GenomeTrack) ([]domain.GenomeVersion, error) {
	query := "SELECT " + genomeVersionColumns + " FROM genome_versions"
	if track != "" {
		return readList(ctx, r.tx, scanGenomeVersion, query+" WHERE track = ? ORDER BY track, ver", track)
	}
	return readList(ctx, r.tx, scanGenomeVersion, query+" ORDER BY track, ver")
}

const proposalColumns = `id, track, layer, ladder_rung, skip_justification, title, diff_json, named_failures_json,
	replace_rule_id, deletes_rule_id, proposer_run_id, created_by, created_by_kind, base_genome_ver,
	promoted_genome_ver, replay_report_json, shadow_report_json, canary_report_json,
	state, decision_reason, created_at, expires_at, updated_at, source_citation, source_date`

func scanProposal(row scanner) (domain.Proposal, error) {
	var d domain.Proposal
	err := row.Scan(&d.ID, &d.Track, &d.Layer, &d.LadderRung, &d.SkipJustification, &d.Title,
		jsonColumn{value: &d.Diff}, jsonColumn{value: &d.NamedFailures},
		&d.ReplaceRuleID, &d.DeletesRuleID, &d.ProposerRunID, &d.CreatedBy.ID, &d.CreatedBy.Kind,
		&d.BaseGenomeVer, &d.PromotedGenomeVer,
		jsonColumn{value: &d.ReplayReport, nullable: true},
		jsonColumn{value: &d.ShadowReport, nullable: true},
		jsonColumn{value: &d.CanaryReport, nullable: true},
		&d.State, &d.DecisionReason,
		timestampColumn{&d.CreatedAt}, timestampColumn{&d.ExpiresAt}, timestampColumn{&d.UpdatedAt},
		&d.SourceCitation, timestampColumn{&d.SourceDate})
	return d, err
}

func proposalValues(d domain.Proposal) []any {
	return []any{d.ID, d.Track, d.Layer, d.LadderRung, d.SkipJustification, d.Title,
		jsonColumn{value: normalizePolicyDiff(d.Diff)}, jsonArray(d.NamedFailures),
		d.ReplaceRuleID, d.DeletesRuleID, d.ProposerRunID, d.CreatedBy.ID, d.CreatedBy.Kind,
		d.BaseGenomeVer, d.PromotedGenomeVer,
		jsonColumn{value: normalizeReplayReport(d.ReplayReport), nullable: true},
		jsonColumn{value: normalizeShadowReport(d.ShadowReport), nullable: true},
		jsonColumn{value: normalizeCanaryReport(d.CanaryReport), nullable: true},
		d.State, d.DecisionReason,
		d.CreatedAt.UnixMicro(), d.ExpiresAt.UnixMicro(), d.UpdatedAt.UnixMicro(), d.SourceCitation, unixMicro(d.SourceDate)}
}

func (r *ledgerReader) Proposal(ctx context.Context, id domain.ID) (domain.Proposal, error) {
	return readOne(ctx, r.tx, scanProposal, "SELECT "+proposalColumns+" FROM proposals WHERE id = ?", id)
}

func (r *ledgerReader) Proposals(ctx context.Context, state *domain.ProposalState) ([]domain.Proposal, error) {
	return readFilteredList(ctx, r.tx, scanProposal, "SELECT "+proposalColumns+" FROM proposals", "state = ?", "id", state)
}

const experimentColumns = `id, proposal_id, layer, state, control_ver, treatment_ver,
	frozen_metric_def_ver, frozen_opposing_ver, canary_share, min_meaningful_effect,
	observation_window_ns, stop_loss_line, defect_margin_pp, correction_margin_rel, alpha,
	started_at, window_ends_at, ended_at, stop_reason, control_instruction_digest, treatment_instruction_digest`

func scanExperiment(row scanner) (domain.Experiment, error) {
	var d domain.Experiment
	err := row.Scan(&d.ID, &d.ProposalID, &d.Layer, &d.State, &d.ControlVer, &d.TreatmentVer,
		&d.FrozenMetricDefVer, &d.FrozenOpposingVer, &d.CanaryShare, &d.MinMeaningfulEffect,
		&d.ObservationWindow, &d.StopLossLine, &d.DefectMarginPP, &d.CorrectionMarginRel, &d.Alpha,
		timestampColumn{&d.StartedAt}, timestampColumn{&d.WindowEndsAt}, timestampColumn{&d.EndedAt}, &d.StopReason, &d.ControlInstructionDigest, &d.TreatmentInstructionDigest)
	return d, err
}

func experimentValues(d domain.Experiment) []any {
	return []any{d.ID, d.ProposalID, d.Layer, d.State, d.ControlVer, d.TreatmentVer,
		d.FrozenMetricDefVer, d.FrozenOpposingVer, d.CanaryShare, d.MinMeaningfulEffect,
		d.ObservationWindow, d.StopLossLine, d.DefectMarginPP, d.CorrectionMarginRel, d.Alpha,
		d.StartedAt.UnixMicro(), d.WindowEndsAt.UnixMicro(), unixMicro(d.EndedAt), d.StopReason, d.ControlInstructionDigest, d.TreatmentInstructionDigest}
}

func (r *ledgerReader) Experiment(ctx context.Context, id domain.ID) (domain.Experiment, error) {
	return readOne(ctx, r.tx, scanExperiment, "SELECT "+experimentColumns+" FROM experiments WHERE id = ?", id)
}

func (r *ledgerReader) Experiments(ctx context.Context, activeOnly bool) ([]domain.Experiment, error) {
	query := "SELECT " + experimentColumns + " FROM experiments"
	if activeOnly {
		return readList(ctx, r.tx, scanExperiment, query+" WHERE state = 'active' ORDER BY id")
	}
	return readList(ctx, r.tx, scanExperiment, query+" ORDER BY id")
}

const experimentAssignmentColumns = `experiment_id, dossier_id, cluster_key, stratum, arm,
	assigned_policy_ver, pool_id, assigned_at, pin_deviations`

func scanExperimentAssignment(row scanner) (domain.ExperimentAssignment, error) {
	var d domain.ExperimentAssignment
	err := row.Scan(&d.ExperimentID, &d.DossierID, &d.ClusterKey, &d.Stratum, &d.Arm,
		&d.AssignedPolicyVer, &d.PoolID, timestampColumn{&d.AssignedAt}, &d.PinDeviations)
	return d, err
}

func experimentAssignmentValues(d domain.ExperimentAssignment) []any {
	return []any{d.ExperimentID, d.DossierID, d.ClusterKey, d.Stratum, d.Arm,
		d.AssignedPolicyVer, d.PoolID, d.AssignedAt.UnixMicro(), d.PinDeviations}
}

func (r *ledgerReader) ExperimentAssignments(ctx context.Context, experimentID domain.ID) ([]domain.ExperimentAssignment, error) {
	return readList(ctx, r.tx, scanExperimentAssignment,
		"SELECT "+experimentAssignmentColumns+" FROM experiment_assignments WHERE experiment_id = ? ORDER BY experiment_id, dossier_id",
		experimentID)
}

func (r *ledgerReader) DossierAssignments(ctx context.Context, dossierID domain.ID) ([]domain.ExperimentAssignment, error) {
	return readList(ctx, r.tx, scanExperimentAssignment,
		"SELECT "+experimentAssignmentColumns+" FROM experiment_assignments WHERE dossier_id = ? ORDER BY experiment_id, dossier_id",
		dossierID)
}

const shadowObservationColumns = `id, proposal_id, dossier_id, baseline_run_id, shadow_run_id,
	baseline_first_pass, shadow_first_pass, baseline_cost, shadow_cost,
	baseline_blocking_p0_p1, shadow_blocking_p0_p1, recorded_at, instruction_pin_deviation`

func scanShadowObservation(row scanner) (domain.ShadowObservation, error) {
	var d domain.ShadowObservation
	err := row.Scan(&d.ID, &d.ProposalID, &d.DossierID, &d.BaselineRunID, &d.ShadowRunID,
		&d.BaselineFirstPass, &d.ShadowFirstPass, &d.BaselineCost, &d.ShadowCost,
		&d.BaselineBlockingP0P1, &d.ShadowBlockingP0P1, timestampColumn{&d.RecordedAt}, jsonColumn{value: &d.InstructionPinDeviation, nullable: true})
	return d, err
}

func shadowObservationValues(d domain.ShadowObservation) []any {
	return []any{d.ID, d.ProposalID, d.DossierID, d.BaselineRunID, d.ShadowRunID,
		d.BaselineFirstPass, d.ShadowFirstPass, d.BaselineCost, d.ShadowCost,
		d.BaselineBlockingP0P1, d.ShadowBlockingP0P1, d.RecordedAt.UnixMicro(), jsonColumn{value: d.InstructionPinDeviation}}
}

func (r *ledgerReader) ShadowObservations(ctx context.Context, proposalID domain.ID) ([]domain.ShadowObservation, error) {
	return readList(ctx, r.tx, scanShadowObservation,
		"SELECT "+shadowObservationColumns+" FROM shadow_observations WHERE proposal_id = ? ORDER BY id",
		proposalID)
}

func (t *ledgerTx) InsertAuditFinding(ctx context.Context, d domain.AuditFinding, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityFinding, d.ID, "audit_findings", auditFindingColumns, auditFindingValues(d)...)
}

func (t *ledgerTx) UpdateAuditFinding(ctx context.Context, expected domain.FindingState, d domain.AuditFinding, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityFinding, d.ID, nil, func() (bool, error) {
		return t.replace(ctx, "audit_findings", auditFindingColumns, "state = ?", expected, auditFindingValues(d))
	})
}

func (t *ledgerTx) InsertBlindSample(ctx context.Context, d domain.BlindSample, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityBlindSample, d.ID, "blind_samples", blindSampleColumns, blindSampleValues(d)...)
}

func (t *ledgerTx) UpdateBlindSample(ctx context.Context, expected domain.BlindSampleState, d domain.BlindSample, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityBlindSample, d.ID, nil, func() (bool, error) {
		return t.replace(ctx, "blind_samples", blindSampleColumns, "state = ?", expected, blindSampleValues(d))
	})
}

func (t *ledgerTx) InsertEvalCase(ctx context.Context, d domain.EvalCase, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityEvalCase, d.ID, "eval_cases", evalCaseColumns, evalCaseValues(d)...)
}

func (t *ledgerTx) InsertGenomeVersion(ctx context.Context, d domain.GenomeVersion, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityGenome, domain.ID(d.Label), nil, func() (bool, error) {
		values := genomeVersionValues(d)
		var identical bool
		err := t.matchRecord(ctx, "genome_versions", genomeVersionColumns, "track, ver", values).Scan(&identical)
		if err != sql.ErrNoRows {
			if err == nil && !identical {
				err = ErrConflict
			}
			return false, err
		}
		if d.Active {
			if _, err := t.tx.ExecContext(ctx, "UPDATE genome_versions SET active = ? WHERE track = ? AND active = ?", false, d.Track, true); err != nil {
				return false, err
			}
		}
		_, err = t.tx.ExecContext(ctx, insertSQL("genome_versions", genomeVersionColumns, len(values)), values...)
		return err == nil, err
	})
}

func (t *ledgerTx) InsertProposal(ctx context.Context, d domain.Proposal, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityProposal, d.ID, "proposals", proposalColumns, proposalValues(d)...)
}

func (t *ledgerTx) UpdateProposal(ctx context.Context, expected domain.ProposalState, d domain.Proposal, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityProposal, d.ID, nil, func() (bool, error) {
		return t.replace(ctx, "proposals", proposalColumns, "state = ?", expected, proposalValues(d))
	})
}

func (t *ledgerTx) InsertExperiment(ctx context.Context, d domain.Experiment, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityExperiment, d.ID, "experiments", experimentColumns, experimentValues(d)...)
}

func (t *ledgerTx) UpdateExperiment(ctx context.Context, expected domain.ExperimentState, d domain.Experiment, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityExperiment, d.ID, nil, func() (bool, error) {
		return t.replace(ctx, "experiments", experimentColumns, "state = ?", expected, experimentValues(d))
	})
}

func (t *ledgerTx) InsertExperimentAssignment(ctx context.Context, d domain.ExperimentAssignment, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityExperiment, d.ExperimentID, nil, func() (bool, error) {
		return t.insertByKey(ctx, "experiment_assignments", experimentAssignmentColumns, "experiment_id, dossier_id", experimentAssignmentValues(d))
	})
}

func (t *ledgerTx) IncrementAssignmentDeviation(ctx context.Context, experimentID, dossierID domain.ID, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityExperiment, experimentID, nil, func() (bool, error) {
		return t.requireChange(ctx,
			"UPDATE experiment_assignments SET pin_deviations = pin_deviations + 1 WHERE experiment_id = ? AND dossier_id = ?",
			experimentID, dossierID)
	})
}

func (t *ledgerTx) InsertShadowObservation(ctx context.Context, d domain.ShadowObservation, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityShadow, d.ID, "shadow_observations", shadowObservationColumns, shadowObservationValues(d)...)
}
