package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type ledgerReader struct {
	tx ledgerSQL
}

type scanner interface {
	Scan(...any) error
}

func readOne[T any](ctx context.Context, tx ledgerSQL, scan func(scanner) (T, error), query string, args ...any) (T, error) {
	record, err := scan(tx.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return record, ErrNotFound
	}
	return record, err
}

func readList[T any](ctx context.Context, tx ledgerSQL, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	records := []T{}
	for rows.Next() {
		record, err := scan(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

// readFilteredList handles the lists with a single optional predicate.
func readFilteredList[T, F any](ctx context.Context, tx ledgerSQL, scan func(scanner) (T, error),
	query, predicate, order string, filter *F) ([]T, error) {
	if filter != nil {
		return readList(ctx, tx, scan, query+" WHERE "+predicate+" ORDER BY "+order, *filter)
	}
	return readList(ctx, tx, scan, query+" ORDER BY "+order)
}

// readListOf reads the records of the given items by ID, or those of every item when dossiers is nil.
func readListOf[T any](ctx context.Context, tx ledgerSQL, scan func(scanner) (T, error), query string, dossiers []domain.ID) ([]T, error) {
	if dossiers == nil {
		return readList(ctx, tx, scan, query+" ORDER BY id")
	}
	return readList(ctx, tx, scan, query+" WHERE dossier_id IN ("+jsonIDs+") ORDER BY id", jsonArray(dossiers))
}

type jsonColumn struct {
	value    any
	nullable bool
}

func (j jsonColumn) Scan(src any) error {
	if src == nil && j.nullable {
		return nil
	}
	value, ok := src.(string)
	if !ok {
		return fmt.Errorf("expected ledger JSON text, got %T", src)
	}
	if err := json.Unmarshal([]byte(value), j.value); err != nil {
		return fmt.Errorf("decode ledger JSON: %w", err)
	}
	return nil
}

func (j jsonColumn) Value() (driver.Value, error) {
	encoded, err := json.Marshal(j.value)
	if j.nullable && string(encoded) == "null" {
		return nil, err
	}
	return string(encoded), err
}

type timestampColumn struct{ target any }

func (c timestampColumn) Scan(src any) error {
	if src == nil {
		// NULL reads as "not set": nil for an optional column, the zero time otherwise (a
		// zero time.Time is written as NULL, e.g. a hosted L3 with no restart scheduled).
		switch target := c.target.(type) {
		case **time.Time:
			*target = nil
			return nil
		case *time.Time:
			*target = time.Time{}
			return nil
		}
	}
	micros, ok := src.(int64)
	if !ok {
		return fmt.Errorf("expected ledger timestamp, got %T", src)
	}
	at := time.UnixMicro(micros).UTC()
	switch target := c.target.(type) {
	case *time.Time:
		*target = at
	case **time.Time:
		*target = &at
	default:
		return fmt.Errorf("invalid ledger timestamp destination %T", c.target)
	}
	return nil
}

type nullableText[T ~string] struct{ target *T }

func textColumn[T ~string](target *T) nullableText[T] {
	return nullableText[T]{target}
}

func (c nullableText[T]) Scan(src any) error {
	var text sql.NullString
	err := text.Scan(src)
	*c.target = T(text.String)
	return err
}

const objectiveColumns = "id, title, priority, created_by, created_by_kind, created_at, ordinal, handle, closed, owner, due_on, starts_on, expected_json"

func scanObjective(row scanner) (domain.Objective, error) {
	var d domain.Objective
	err := row.Scan(&d.ID, &d.Title, &d.Priority, &d.CreatedBy.ID, &d.CreatedBy.Kind, timestampColumn{&d.CreatedAt}, &d.Ordinal, &d.Handle.Handle, &d.Closed, textColumn(&d.Owner), textColumn(&d.DueOn),
		textColumn(&d.StartsOn), jsonColumn{value: &d.Expected, nullable: true})
	return d, err
}

func (r *ledgerReader) Objective(ctx context.Context, id domain.ID) (domain.Objective, error) {
	return readOne(ctx, r.tx, scanObjective, "SELECT "+objectiveColumns+" FROM objectives WHERE id = ?", id)
}

const keyResultColumns = "id, objective_id, title, paused, created_by, created_by_kind, created_at, ordinal, handle, closed, closed_at, owner, due_on, target_value, current_value, recheck, starts_on, expected_json"

func scanKeyResult(row scanner) (domain.KeyResult, error) {
	var d domain.KeyResult
	err := row.Scan(&d.ID, &d.ObjectiveID, &d.Title, &d.Paused, &d.CreatedBy.ID, &d.CreatedBy.Kind, timestampColumn{&d.CreatedAt}, &d.Ordinal, &d.Handle.Handle, &d.Closed, timestampColumn{&d.ClosedAt}, textColumn(&d.Owner), textColumn(&d.DueOn), textColumn(&d.TargetValue), textColumn(&d.CurrentValue), textColumn(&d.Recheck),
		textColumn(&d.StartsOn), jsonColumn{value: &d.Expected, nullable: true})
	return d, err
}

func (r *ledgerReader) KeyResult(ctx context.Context, id domain.ID) (domain.KeyResult, error) {
	return readOne(ctx, r.tx, scanKeyResult, "SELECT "+keyResultColumns+" FROM key_results WHERE id = ?", id)
}

func (r *ledgerReader) RunLimits(ctx context.Context) ([]domain.RunLimit, error) {
	return readList(ctx, r.tx, func(row scanner) (domain.RunLimit, error) {
		var l domain.RunLimit
		err := row.Scan(&l.Scope, &l.Max, jsonColumn{value: &l.Setting})
		return l, err
	}, "SELECT "+runLimitColumns+" FROM run_limits ORDER BY scope")
}

const runLimitColumns = "scope, max_workers, set_json"

func (r *ledgerReader) FormerHandles(ctx context.Context) ([]domain.FormerHandle, error) {
	return readList(ctx, r.tx, func(row scanner) (domain.FormerHandle, error) {
		var h domain.FormerHandle
		err := row.Scan(&h.Handle, &h.Kind, &h.ID, &h.ParentID, &h.Ordinal)
		return h, err
	}, "SELECT handle, kind, entity_id, parent_id, ordinal FROM former_handles ORDER BY handle")
}

// The weight was removed: every row is written as standard, and an older light one reads the same.
const dossierFields = `kr_id, owner, rev, intent_rev, intent_goal, intent_title, acceptance_json, intent_sha256, intent_design_first,
	weight, complexity_tier, task_type, tags_json, repo_targets_json, state, waiting_on, attempts_json, rework_count,
	policy_pack_ver, tokens_cap, cost_cap, wall_cap, min_model_tier, required_capabilities_json,
	park_kind, park_text, reactivate_when,
	approach, priority, delivery_sha256, delivery_intent_rev, delivered_at, confirmed_at,
	confirm_basis, created_by, created_by_kind, created_at, ordinal, handle, folded_into, due_on, order_json, first_json`

const dossierColumns = "id, " + dossierFields + ", last_event_at"

func scanDossier(row scanner) (domain.Dossier, error) {
	var d domain.Dossier
	var designFirst sql.NullBool
	var park domain.ParkReason
	var deliveryHash *domain.Hash
	var deliveryRev *domain.Revision
	var delivered *time.Time

	err := row.Scan(&d.ID, &d.KRID, &d.Owner, &d.Rev, &d.Intent.Rev, &d.Intent.Goal, &d.Intent.Title,
		jsonColumn{value: &d.Intent.Acceptance}, &d.Intent.SHA256, &designFirst, new(string), &d.ComplexityTier,
		textColumn(&d.TaskType), jsonColumn{value: &d.Tags},
		jsonColumn{value: &d.RepoTargets}, &d.State, &d.WaitingOn, jsonColumn{value: &d.Attempts}, &d.ReworkCount,
		&d.PolicyPackVer, &d.Budget.TokensCap, &d.Budget.CostCap, &d.Budget.WallCap,
		&d.MinModelTier, jsonColumn{value: &d.RequiredCapabilities, nullable: true},
		textColumn(&park.Kind), textColumn(&park.Text), timestampColumn{&park.ReactivateWhen}, &d.Approach, &d.Priority,
		&deliveryHash, &deliveryRev, timestampColumn{&delivered}, timestampColumn{&d.ConfirmedAt}, &d.ConfirmBasis,
		&d.CreatedBy.ID, &d.CreatedBy.Kind, timestampColumn{&d.CreatedAt}, &d.Ordinal, &d.Handle.Handle, &d.FoldedInto, textColumn(&d.DueOn),
		jsonColumn{value: &d.Order, nullable: true}, jsonColumn{value: &d.First, nullable: true},
		timestampColumn{&d.LastEventAt}, jsonColumn{value: &d.DependsOn}, jsonColumn{value: &d.MergeAfter})
	if err != nil {
		return d, err
	}
	d.Intent.DesignFirst = designFirst.Bool
	if !designFirst.Valid {
		// Older rows lost the flag but kept the hash of the original intent.
		draft := d.Intent.IntentDraft
		draft.DesignFirst = true
		hash, err := draft.ContentHash()
		if err != nil {
			return d, err
		}
		d.Intent.DesignFirst = hash == d.Intent.SHA256
	}
	if len(d.Tags) == 0 {
		d.Tags = nil
	}
	if len(d.MergeAfter) == 0 {
		d.MergeAfter = nil
	}
	if park.Kind != "" {
		d.ParkReason = &park
	}
	if deliveryHash != nil {
		d.Delivery = &domain.Delivery{ArtifactSHA256: *deliveryHash, IntentRev: *deliveryRev, DeliveredAt: *delivered}
	}
	return d, nil
}

func (r *ledgerReader) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	return readOne(ctx, r.tx, scanDossier, withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+" WHERE id = ?", id)
}

func (r *ledgerReader) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	return readList(ctx, r.tx, scanDossier, withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+" ORDER BY id")
}

func (r *ledgerReader) FoldedDossiers(ctx context.Context, parent domain.ID) ([]domain.Dossier, error) {
	return readList(ctx, r.tx, scanDossier, withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+
		" WHERE folded_into = ? ORDER BY id", parent)
}

func scanID(row scanner) (domain.ID, error) {
	var id domain.ID
	err := row.Scan(&id)
	return id, err
}

func (r *ledgerReader) DossierHandleID(ctx context.Context, handle domain.ID) (domain.ID, error) {
	return readOne(ctx, r.tx, scanID, `SELECT COALESCE(
		(SELECT entity_id FROM former_handles WHERE kind = 'dossier' AND lower(handle) = ? ORDER BY handle LIMIT 1),
		(SELECT id FROM dossiers WHERE folded_into IS NULL AND lower(handle) = ? ORDER BY id LIMIT 1), '')`, handle, handle)
}

func (r *ledgerReader) DossierIDSuffix(ctx context.Context, suffix domain.ID) ([]domain.ID, error) {
	return readList(ctx, r.tx, scanID, `SELECT DISTINCT entity_id FROM audit_events
		WHERE kind = 'dossier.created' AND entity_kind = 'dossier'
		AND (entity_id = ? OR (length(entity_id) > 8 AND substr(entity_id, length(entity_id) - 7) = ?))
		ORDER BY entity_id`, suffix, suffix)
}

func (r *ledgerReader) DerivedTitlePeers(ctx context.Context, kr domain.ID) ([]domain.DAGNode, error) {
	return readList(ctx, r.tx, func(row scanner) (domain.DAGNode, error) {
		n := domain.DAGNode{KRID: kr}
		err := row.Scan(&n.DossierID, &n.Handle, &n.Goal)
		return n, err
	}, "SELECT id, handle, intent_goal FROM dossiers WHERE kr_id = ? AND intent_title = '' AND folded_into IS NULL ORDER BY id", kr)
}

func (r *ledgerReader) ActiveDossiers(ctx context.Context) ([]domain.Dossier, error) {
	return readList(ctx, r.tx, scanDossier,
		withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+" WHERE state NOT IN ('confirmed', 'cancelled') ORDER BY id")
}

const runColumns = `id, dossier_id, role, runtime, model, model_tier, effort, node_id, lease_epoch,
	lease_expires_at, last_event_at, session_id, pool_id, shard_key, worktree_path, reviewer_independence,
	router_state_ver, policy_pack_ver, intent_rev, tokens, reserved_cost, cost, cost_basis,
	queued_at, leased_at, ended_at, outcome, failover_from, provenance,
	shadow_proposal_id, shadow_of_run_id, trigger_kind, lease_nonce_hash,
	resume_node_id, resume_run_id, resume_brief_delta, instruction_surface_digest, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, turns,
	cause, tokens_before_first_write, tokens_unavailable, session_usage_json, known_version, check_progress, step_usage, resources, memory_repo`

func scanRun(row scanner) (domain.Run, error) {
	var d domain.Run
	var sessionUsageJSON string
	err := row.Scan(&d.ID, &d.DossierID, &d.Role, &d.Runtime, &d.Model, &d.ModelTier, &d.Effort, &d.NodeID, &d.LeaseEpoch,
		timestampColumn{&d.LeaseExpiresAt}, timestampColumn{&d.LastEventAt}, textColumn(&d.SessionID), textColumn(&d.PoolID), textColumn(&d.ShardKey),
		textColumn(&d.WorktreePath), textColumn(&d.ReviewerIndependence),
		&d.RouterStateVer, &d.PolicyPackVer, &d.IntentRev, &d.Tokens, &d.ReservedCost, &d.Cost, &d.CostBasis,
		timestampColumn{&d.QueuedAt}, timestampColumn{&d.LeasedAt}, timestampColumn{&d.EndedAt}, &d.Outcome, &d.FailoverFrom, &d.Provenance,
		&d.ShadowProposalID, &d.ShadowOfRunID, textColumn(&d.TriggerKind), &d.LeaseNonceHash,
		textColumn(&d.ResumeNodeID), textColumn(&d.ResumeRunID), textColumn(&d.ResumeBriefDelta),
		textColumn(&d.InstructionSurfaceDigest), &d.Input, &d.CacheWrite, &d.CacheRead, &d.Output, &d.Turns,
		textColumn(&d.Cause), &d.TokensBeforeFirstWrite, textColumn(&d.TokensUnavailable), textColumn(&sessionUsageJSON), &d.KnownVersion, jsonColumn{value: &d.Checks, nullable: true}, jsonColumn{value: &d.StepUsage, nullable: true}, jsonColumn{value: &d.Resources, nullable: true}, textColumn(&d.MemoryRepo))
	if err == nil && sessionUsageJSON != "" {
		var su domain.SessionUsage
		if err = json.Unmarshal([]byte(sessionUsageJSON), &su); err == nil {
			d.SessionUsage = &su
		}
	}
	return d.Classified(), err
}

func (r *ledgerReader) Run(ctx context.Context, id domain.ID) (domain.Run, error) {
	return readOne(ctx, r.tx, scanRun, "SELECT "+runColumns+" FROM runs WHERE id = ?", id)
}

func (r *ledgerReader) Runs(ctx context.Context, dossier *domain.ID) ([]domain.Run, error) {
	return readFilteredList(ctx, r.tx, scanRun, "SELECT "+runColumns+" FROM runs", "dossier_id = ?", "id", dossier)
}

func (r *ledgerReader) RunsOf(ctx context.Context, dossiers []domain.ID, since time.Time) ([]domain.Run, error) {
	return readList(ctx, r.tx, scanRun, "SELECT "+runColumns+" FROM runs WHERE id IN (SELECT id FROM runs WHERE dossier_id IN ("+jsonIDs+")"+
		" UNION SELECT id FROM runs WHERE ended_at IS NULL UNION SELECT id FROM runs WHERE ended_at >= ?) ORDER BY id",
		jsonArray(dossiers), auditBound(since))
}

// WorkingSeconds adds lease intervals in run ID order, exactly as the
// historical tier calculation does. SUM can round fractional seconds differently.
func (r *ledgerReader) WorkingSeconds(ctx context.Context, at time.Time) (map[domain.ID]float64, error) {
	const query = `WITH RECURSIVE intervals AS (
		SELECT dossier_id, id, ended_at, leased_at,
			CASE WHEN ended_at > leased_at THEN ended_at - leased_at ELSE 0 END AS us
		FROM runs WHERE shadow_proposal_id IS NULL AND
			(role <> 'reviewer' OR trigger_kind IS NULL OR trigger_kind <> 'random_sample')
			AND dossier_id IN (SELECT id FROM dossiers WHERE state = 'confirmed'
				AND complexity_tier IS NOT NULL AND confirmed_at < ?)
	), groups AS (
		SELECT dossier_id, SUM(us / 1000000) AS whole, MAX(us % 1000000) AS fraction
		FROM intervals GROUP BY dossier_id
		HAVING count(ended_at) = count(*) AND count(leased_at) > 0
	), elapsed AS (
		SELECT dossier_id, row_number() OVER (PARTITION BY dossier_id ORDER BY id) AS n,
			count(*) OVER (PARTITION BY dossier_id) AS total,
			us / 1000000 + CAST(us % 1000000 AS DOUBLE PRECISION) / 1000000.0 AS seconds
		FROM intervals WHERE dossier_id IN (SELECT dossier_id FROM groups WHERE fraction > 0)
	), totals AS (
		SELECT dossier_id, n, total, seconds FROM elapsed WHERE n = 1
		UNION ALL
		SELECT e.dossier_id, e.n, e.total, t.seconds + e.seconds
		FROM totals t JOIN elapsed e ON e.dossier_id = t.dossier_id AND e.n = t.n + 1
	)
	SELECT dossier_id, CAST(whole AS DOUBLE PRECISION) FROM groups WHERE fraction = 0
	UNION ALL SELECT dossier_id, seconds FROM totals WHERE n = total`
	rows, err := r.tx.QueryContext(ctx, query, auditBound(at))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[domain.ID]float64)
	for rows.Next() {
		var id domain.ID
		var seconds float64
		if err := rows.Scan(&id, &seconds); err != nil {
			return nil, err
		}
		out[id] = seconds
	}
	return out, rows.Err()
}

func (r *ledgerReader) RecentResourceRuns(ctx context.Context, repo domain.ID, role domain.RunRole) ([]domain.Run, error) {
	return readList(ctx, r.tx, scanRun, "SELECT "+runColumns+`
		FROM runs WHERE memory_repo = ? AND role = ? AND ended_at IS NOT NULL AND lease_epoch > 0
		ORDER BY ended_at DESC, id DESC LIMIT 16`, repo, role)
}

func (r *ledgerReader) ActiveRuns(ctx context.Context) ([]domain.Run, error) {
	return readList(ctx, r.tx, scanRun, "SELECT "+runColumns+" FROM runs WHERE ended_at IS NULL ORDER BY id")
}

const artifactColumns = "sha256, type, schema_ver, cas_ref, size, retention_class, secret_scan"

func scanArtifact(row scanner) (domain.Artifact, error) {
	var d domain.Artifact
	err := row.Scan(&d.SHA256, &d.Type, &d.SchemaVer, &d.CASRef, &d.Size, &d.RetentionClass, &d.SecretScan)
	return d, err
}

func (r *ledgerReader) Artifact(ctx context.Context, hash domain.Hash) (domain.Artifact, error) {
	return readOne(ctx, r.tx, scanArtifact, "SELECT "+artifactColumns+" FROM artifacts WHERE sha256 = ?", hash)
}

func (r *ledgerReader) Artifacts(ctx context.Context) ([]domain.Artifact, error) {
	return readList(ctx, r.tx, scanArtifact, "SELECT "+artifactColumns+" FROM artifacts ORDER BY sha256")
}

const artifactLinkColumns = "id, artifact_sha256, dossier_id, intent_rev, run_id, observation_id, linked_at"

func scanArtifactLink(row scanner) (domain.ArtifactLink, error) {
	var d domain.ArtifactLink
	err := row.Scan(&d.ID, &d.ArtifactSHA256, &d.DossierID, &d.IntentRev, &d.RunID, &d.ObservationID, timestampColumn{&d.LinkedAt})
	return d, err
}

func (r *ledgerReader) ArtifactLinks(ctx context.Context, dossier domain.ID) ([]domain.ArtifactLink, error) {
	return readList(ctx, r.tx, scanArtifactLink, "SELECT "+artifactLinkColumns+" FROM artifact_links WHERE dossier_id = ? ORDER BY id", dossier)
}

func (r *ledgerReader) NotesOf(ctx context.Context, dossiers []domain.ID) ([]Note, error) {
	return readListOf(ctx, r.tx, func(row scanner) (Note, error) {
		var n Note
		err := row.Scan(&n.ID, &n.ArtifactSHA256, &n.DossierID, &n.IntentRev, &n.RunID, &n.ObservationID, timestampColumn{&n.LinkedAt}, &n.Type)
		return n, err
	}, "SELECT "+artifactLinkColumns+", type FROM (SELECT l.*, a.type FROM artifact_links l JOIN artifacts a ON a.sha256 = l.artifact_sha256"+
		" WHERE a.type IN ('plan', 'design')) notes", dossiers)
}

const probeColumns = "id, dossier_id, intent_rev, delivery_sha256, check_id, run_id, evidence_sha256, result, recorded_at, duration_ms, package_durations_json, scoped_timeout_json"

func scanProbe(row scanner) (domain.ProbeResult, error) {
	var d domain.ProbeResult
	err := row.Scan(&d.ID, &d.DossierID, &d.IntentRev, &d.DeliverySHA256, &d.CheckID, &d.RunID, &d.EvidenceSHA256, &d.Result, timestampColumn{&d.RecordedAt}, &d.DurationMs, jsonColumn{value: &d.PackageDurations, nullable: true}, jsonColumn{value: &d.ScopedTimeout, nullable: true})
	return d, err
}

func (r *ledgerReader) ProbeResults(ctx context.Context, dossier domain.ID) ([]domain.ProbeResult, error) {
	return r.ProbeResultsIn(ctx, dossier, domain.TimeRange{})
}

func (r *ledgerReader) ProbeResultsIn(ctx context.Context, dossier domain.ID, w domain.TimeRange) ([]domain.ProbeResult, error) {
	query, args := timePredicate("SELECT "+probeColumns+" FROM probe_results WHERE dossier_id = ?", []any{dossier}, "recorded_at", w)
	return readList(ctx, r.tx, scanProbe, query+" ORDER BY id", args...)
}

func (r *ledgerReader) ProbeResultsByID(ctx context.Context, ids []domain.ID) ([]domain.ProbeResult, error) {
	return readList(ctx, r.tx, scanProbe, "SELECT "+probeColumns+" FROM probe_results WHERE id IN ("+jsonIDs+") ORDER BY id", jsonArray(ids))
}

func (r *ledgerReader) ProbeResultsOf(ctx context.Context, dossiers []domain.ID) ([]domain.ProbeResult, error) {
	return readListOf(ctx, r.tx, scanProbe, "SELECT "+probeColumns+" FROM probe_results", dossiers)
}

const verdictColumns = `id, artifact_sha256, dossier_id, intent_rev, decision, severity, reason, production_scenario,
	provenance, principal_id, principal_kind, on_behalf_of, source_msg_id, quote, grant_ref,
	spot_checked, denied_at, unsolicited, idempotency_key, created_at, findings_json, repair_json`

func scanVerdict(row scanner) (domain.Verdict, error) {
	var d domain.Verdict
	err := row.Scan(&d.ID, &d.ArtifactSHA256, &d.DossierID, &d.IntentRev, &d.Decision, &d.Severity, &d.Reason,
		textColumn(&d.ProductionScenario), &d.Provenance, &d.Principal.ID, &d.Principal.Kind, &d.OnBehalfOf, textColumn(&d.SourceMsgID), textColumn(&d.Quote),
		textColumn(&d.GrantRef), &d.SpotChecked, timestampColumn{&d.DeniedAt}, &d.Unsolicited, &d.IdempotencyKey, timestampColumn{&d.CreatedAt},
		jsonColumn{value: &d.Findings, nullable: true}, jsonColumn{value: &d.Repair, nullable: true})
	return d, err
}

func (r *ledgerReader) Verdicts(ctx context.Context, dossier domain.ID) ([]domain.Verdict, error) {
	return r.VerdictsIn(ctx, dossier, domain.TimeRange{})
}

func (r *ledgerReader) VerdictsIn(ctx context.Context, dossier domain.ID, w domain.TimeRange) ([]domain.Verdict, error) {
	query, args := timePredicate("SELECT "+verdictColumns+" FROM verdicts WHERE dossier_id = ?", []any{dossier}, "created_at", w)
	return readList(ctx, r.tx, scanVerdict, query+" ORDER BY id", args...)
}

func (r *ledgerReader) VerdictByKey(ctx context.Context, principal domain.ID, key string) (domain.Verdict, error) {
	return readOne(ctx, r.tx, scanVerdict, "SELECT "+verdictColumns+" FROM verdicts WHERE principal_id = ? AND idempotency_key = ?", principal, key)
}

const askColumns = `id, kind, addressee, root_cause_key, question, options_json, deadline, timeout_default,
	tier, state, answer_verdict_id, answer_option, opened_at, closed_at, uniquely_human`

func scanAsk(row scanner) (domain.Ask, error) {
	var d domain.Ask
	err := row.Scan(&d.ID, &d.Kind, &d.Addressee, textColumn(&d.RootCauseKey), &d.Question, jsonColumn{value: &d.Options}, timestampColumn{&d.Deadline},
		&d.TimeoutDefault, &d.Tier, &d.State, &d.AnswerVerdict, &d.AnswerOption, timestampColumn{&d.OpenedAt}, timestampColumn{&d.ClosedAt}, textColumn(&d.UniquelyHuman), jsonColumn{value: &d.DossierIDs})
	return d, err
}

func (r *ledgerReader) Ask(ctx context.Context, id domain.ID) (domain.Ask, error) {
	return readOne(ctx, r.tx, scanAsk, withMembers("asks", askColumns, askMembers)+" WHERE id = ?", id)
}

func (r *ledgerReader) Asks(ctx context.Context, dossier *domain.ID) ([]domain.Ask, error) {
	return readFilteredList(ctx, r.tx, scanAsk, withMembers("asks", askColumns, askMembers),
		"id IN (SELECT ask_id FROM ask_dossiers WHERE dossier_id = ?)", "id", dossier)
}

func (r *ledgerReader) PendingAsks(ctx context.Context) ([]domain.Ask, error) {
	return readList(ctx, r.tx, scanAsk, withMembers("asks", askColumns, askMembers)+
		" WHERE state IN ('open', 'timed_out') OR (id, COALESCE(root_cause_key, '')) IN"+
		" (SELECT peer.ask_id, COALESCE(late.root_cause_key, '') FROM asks AS late"+
		" JOIN ask_dossiers AS own ON own.ask_id = late.id JOIN ask_dossiers AS peer ON peer.dossier_id = own.dossier_id"+
		" WHERE late.state = 'timed_out') ORDER BY id")
}

func (r *ledgerReader) OldestPressingAsk(ctx context.Context, owner domain.ID) (time.Time, error) {
	return readOne(ctx, r.tx, func(row scanner) (time.Time, error) {
		var at time.Time
		err := row.Scan(timestampColumn{&at})
		return at, err
	}, "SELECT MIN(opened_at) FROM asks WHERE addressee = ? AND state = 'open' AND tier IN ('P0', 'P1')", owner)
}

const steerColumns = `id, dossier_id, author_id, author_kind, on_behalf_of, source_msg_id, kind, scope,
	base_rev, applied_rev, overrides_json, payload_json, unsolicited, ask_id, disposition, created_at,
	live, target_run_id, delivered_at, reply, replied_at`

func scanSteer(row scanner) (domain.Steer, error) {
	var d domain.Steer
	var ignoredOverrides string
	err := row.Scan(&d.ID, &d.DossierID, &d.Author.ID, &d.Author.Kind, &d.OnBehalfOf, textColumn(&d.SourceMsgID), &d.Kind, &d.Scope,
		&d.BaseRev, &d.AppliedRev, &ignoredOverrides, jsonColumn{value: &d.Payload},
		&d.Unsolicited, &d.AskID, &d.Disposition, timestampColumn{&d.CreatedAt},
		&d.Live, &d.TargetRunID, timestampColumn{&d.DeliveredAt}, textColumn(&d.Reply), timestampColumn{&d.RepliedAt})
	return d, err
}

func (r *ledgerReader) Steer(ctx context.Context, id domain.ID) (domain.Steer, error) {
	return readOne(ctx, r.tx, scanSteer, "SELECT "+steerColumns+" FROM steers WHERE id = ?", id)
}

func (r *ledgerReader) Steers(ctx context.Context, dossier domain.ID) ([]domain.Steer, error) {
	return r.SteersIn(ctx, dossier, domain.TimeRange{})
}

func (r *ledgerReader) SteersIn(ctx context.Context, dossier domain.ID, w domain.TimeRange) ([]domain.Steer, error) {
	query, args := timePredicate("SELECT "+steerColumns+" FROM steers WHERE dossier_id = ?", []any{dossier}, "created_at", w)
	return readList(ctx, r.tx, scanSteer, query+" ORDER BY created_at, id", args...)
}

// PendingLiveMessages returns a dossier's live info steers not yet delivered, in send
// order: ones still awaiting live injection into a running node, or folding into the
// dossier's next run brief (SPEC §2.7).
func (r *ledgerReader) PendingLiveMessages(ctx context.Context, dossier domain.ID) ([]domain.Steer, error) {
	return readList(ctx, r.tx, scanSteer, "SELECT "+steerColumns+" FROM steers WHERE dossier_id = ? AND live = ? AND delivered_at IS NULL ORDER BY created_at, id", dossier, true)
}

const repositoryColumns = "id, root, rev, ref_tips_json, bindings_json, registered_at, last_scan_at, retro_since, targets_json"

func scanRepository(row scanner) (domain.Repository, error) {
	var d domain.Repository
	err := row.Scan(&d.ID, &d.Root, &d.Rev, jsonColumn{value: &d.RefTips}, jsonColumn{value: &d.Bindings}, timestampColumn{&d.RegisteredAt}, timestampColumn{&d.LastScanAt}, timestampColumn{&d.RetroSince}, jsonColumn{value: &d.Targets})
	return d, err
}

func (r *ledgerReader) Repository(ctx context.Context, id domain.ID) (domain.Repository, error) {
	return readOne(ctx, r.tx, scanRepository, "SELECT "+repositoryColumns+" FROM repositories WHERE id = ?", id)
}

func (r *ledgerReader) Repositories(ctx context.Context) ([]domain.Repository, error) {
	return readList(ctx, r.tx, scanRepository, "SELECT "+repositoryColumns+" FROM repositories ORDER BY id")
}

const observationColumns = "id, repo_id, ref, git_oid, artifact_sha256, auto_linked_dossier_id, observed_at, baseline"

func scanObservation(row scanner) (domain.Observation, error) {
	var d domain.Observation
	err := row.Scan(&d.ID, &d.RepoID, textColumn(&d.Ref), &d.GitOID, &d.ArtifactSHA256, &d.AutoLinkedDossierID, timestampColumn{&d.ObservedAt}, &d.Baseline)
	return d, err
}

func (r *ledgerReader) Observation(ctx context.Context, id domain.ID) (domain.Observation, error) {
	return readOne(ctx, r.tx, scanObservation, "SELECT "+observationColumns+" FROM observations WHERE id = ?", id)
}

func (r *ledgerReader) ObservationByKey(ctx context.Context, repo domain.ID, oid string) (domain.Observation, error) {
	return readOne(ctx, r.tx, scanObservation, "SELECT "+observationColumns+" FROM observations WHERE repo_id = ? AND git_oid = ?", repo, oid)
}

func (r *ledgerReader) Observations(ctx context.Context, repo *domain.ID) ([]domain.Observation, error) {
	return readFilteredList(ctx, r.tx, scanObservation, "SELECT "+observationColumns+" FROM observations", "repo_id = ?", "id", repo)
}

const auditColumns = "event_id, kind, entity_kind, entity_id, dossier_id, dossier_rev, actor_id, actor_kind, at, detail_json"

func auditDestinations(d *domain.AuditRow) []any {
	return []any{&d.EventID, &d.Kind, &d.EntityKind, &d.EntityID, &d.DossierID, &d.DossierRev,
		&d.Actor.ID, &d.Actor.Kind, timestampColumn{&d.At}, jsonColumn{value: &d.Detail}}
}

func scanAudit(row scanner) (domain.AuditRow, error) {
	var d domain.AuditRow
	err := row.Scan(auditDestinations(&d)...)
	return d, err
}

func scanPositionedAudit(row scanner) (domain.AuditRow, error) {
	var d domain.AuditRow
	err := row.Scan(append([]any{&d.Position}, auditDestinations(&d)...)...)
	return d, err
}

// Both edges of a half-open interval round up when compared with stored microseconds.
func auditBound(value time.Time) int64 {
	micros := value.UnixMicro()
	if value.Nanosecond()%int(time.Microsecond) != 0 {
		return micros + 1
	}
	return micros
}

const jsonIDs = `SELECT trim(value, '"') FROM json_each(?, '$')`

func timePredicate(query string, args []any, column string, w domain.TimeRange) (string, []any) {
	if !w.From.IsZero() {
		query += " AND " + column + " >= ?"
		args = append(args, auditBound(w.From))
	}
	if !w.To.IsZero() {
		query += " AND " + column + " < ?"
		args = append(args, auditBound(w.To))
	}
	return query, args
}

const metricFlags = `(CAST(json_extract(detail_json, '$.active_correction') AS TEXT) IN ('1','true')
 OR CAST(json_extract(detail_json, '$.human_intervention') AS TEXT) IN ('1','true'))`

// auditQuery uses the audit kind, time and dossier indexes to find matching rows.
func auditQuery(filter AuditFilter, postgres bool) (string, []any) {
	columns := auditColumns
	if filter.Summary {
		columns = `event_id, kind, entity_kind, entity_id, dossier_id, NULL, '', '', at,
 CASE WHEN entity_kind = 'key_result' THEN detail_json ELSE '{}' END`
	}
	if filter.Limit > 0 {
		columns = "rowid, " + columns
	}
	return auditSelection(filter, postgres, columns, "")
}

func auditSelection(filter AuditFilter, postgres bool, fields, extra string) (string, []any) {
	bounds, args := timePredicate("TRUE", nil, "at", filter.Window)
	if filter.MetricActions != nil {
		bounds += " AND (" + metricFlags
		if len(filter.MetricActions) > 0 {
			bounds += " OR entity_kind = ? OR kind IN (" + placeholders(len(filter.MetricActions)) + ")"
			args = append(args, domain.EntityAlert)
			for _, kind := range filter.MetricActions {
				args = append(args, kind)
			}
		}
		bounds += ")"
	}
	predicate := " WHERE " + bounds
	if len(filter.HistoryKinds) > 0 && (len(args) > 0 || filter.MetricActions != nil) {
		history := "kind IN (" + placeholders(len(filter.HistoryKinds)) + ")"
		var kinds []any
		for _, kind := range filter.HistoryKinds {
			kinds = append(kinds, kind)
		}
		if filter.MetricActions != nil {
			// Read in commit order. An indexed OR can fetch and sort the entire
			// history before it returns the first row.
			predicate = " WHERE CASE WHEN " + history + " THEN TRUE ELSE (" + bounds + ") END"
			args = append(kinds, args...)
		} else {
			predicate = " WHERE ((" + bounds + ") OR " + history + ")"
			args = append(args, kinds...)
		}
	}
	if len(filter.At) > 0 {
		predicate += " AND at IN (SELECT CAST(value AS BIGINT) FROM json_each(?, '$'))"
		args = append(args, jsonArray(filter.At))
	}
	if filter.EntityID != nil {
		predicate += " AND entity_id = ?"
		args = append(args, *filter.EntityID)
	}
	if len(filter.EventIDs) > 0 {
		predicate += " AND event_id IN (" + jsonIDs + ")"
		args = append(args, jsonArray(filter.EventIDs))
	}
	if len(filter.EntityIDs) > 0 {
		predicate += " AND entity_id IN (" + jsonIDs + ")"
		args = append(args, jsonArray(filter.EntityIDs))
	}
	if filter.DossierID != nil {
		predicate += " AND dossier_id = ?"
		args = append(args, *filter.DossierID)
	}
	if len(filter.DossierIDs) > 0 {
		predicate += " AND dossier_id IN (" + jsonIDs + ")"
		args = append(args, jsonArray(filter.DossierIDs))
	}
	if filter.TokenItem != "" {
		predicate += " AND json_extract(detail_json, '$.token_increase.item') = ?"
		args = append(args, filter.TokenItem)
	}
	if len(filter.Kinds) > 0 {
		predicate += " AND kind IN (" + placeholders(len(filter.Kinds)) + ")"
		for _, kind := range filter.Kinds {
			args = append(args, kind)
		}
	}
	if filter.AfterPosition != 0 {
		predicate += " AND rowid > ?"
		args = append(args, filter.AfterPosition)
	}
	if filter.AfterRev != nil {
		predicate += " AND dossier_rev > ?"
		args = append(args, *filter.AfterRev)
	}
	if filter.ThroughRev != nil {
		predicate += " AND dossier_rev <= ?"
		args = append(args, *filter.ThroughRev)
	}
	predicate += extra
	// SQLite can spill a sort of full audit rows to disk. Collect only the matching rowids
	// and let SQLite look up their payloads in rowid order. A single kind without time or
	// revision bounds is already ordered by rowid in the kind (or dossier+kind) index.
	hasRange := len(filter.At) > 0 || !filter.Window.From.IsZero() || !filter.Window.To.IsZero() || filter.AfterRev != nil || filter.ThroughRev != nil
	order := " ORDER BY rowid"
	if filter.Limit > 0 {
		order += " LIMIT ?"
	}
	if !postgres && (filter.MetricActions == nil || len(filter.HistoryKinds) == 0) && filter.AfterPosition == 0 && len(args) > 0 && (len(filter.Kinds) != 1 || hasRange) {
		table := "audit_events"
		if filter.DossierID == nil && len(filter.DossierIDs) == 0 && len(filter.HistoryKinds) == 0 &&
			(len(filter.At) > 0 || !filter.Window.From.IsZero()) {
			// Without statistics SQLite can choose audit_kind and walk every
			// occurrence of a common event, despite a narrow time bound.
			table += " INDEXED BY audit_window"
		}
		if filter.Limit > 0 {
			// Bound the rowids before fetching their payloads.
			predicate += order
			order = " ORDER BY rowid"
		}
		predicate = " WHERE rowid IN (SELECT rowid FROM " + table + predicate + ")"
	}
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
	}
	// Audit rows read in commit order. The append-only table's rowid keeps it, so history
	// outlives pruned outbox rows (SPEC §11.2).
	return "SELECT " + fields + " FROM audit_events" + predicate + order, args
}

func (r *ledgerReader) Audit(ctx context.Context, filter AuditFilter) ([]domain.AuditRow, error) {
	if len(filter.HistoryKinds) > 0 && filter.MetricActions != nil && filter.Limit == 0 && !filter.Summary {
		return r.metricAudit(ctx, filter)
	}
	query, args := auditQuery(filter, r.tx.postgres)
	if filter.Limit > 0 {
		return readList(ctx, r.tx, scanPositionedAudit, query, args...)
	}
	return readList(ctx, r.tx, scanAudit, query, args...)
}

func (r *ledgerReader) LatestAudit(ctx context.Context, filter AuditFilter) (domain.AuditRow, error) {
	filter.Limit = 0
	query, args := auditQuery(filter, r.tx.postgres)
	return readOne(ctx, r.tx, scanAudit, query+" DESC LIMIT 1", args...)
}

func scanOutbox(row scanner) (domain.OutboxRow, error) {
	var d domain.OutboxRow
	err := row.Scan(append([]any{&d.Cursor}, auditDestinations(&d.Event)...)...)
	return d, err
}

func (r *ledgerReader) Outbox(ctx context.Context, after int64, limit int) ([]domain.OutboxRow, error) {
	if limit <= 0 {
		return nil, errors.New("outbox limit must be positive")
	}
	return readList(ctx, r.tx, scanOutbox, "SELECT cursor, audit_events."+auditColumns+" FROM outbox JOIN audit_events USING (event_id)"+
		" WHERE cursor > ? ORDER BY cursor LIMIT ?", after, limit)
}

func scanCursor(row scanner) (int64, error) {
	var cursor int64
	err := row.Scan(&cursor)
	return cursor, err
}

func (r *ledgerReader) LatestAuditPosition(ctx context.Context) (int64, error) {
	return readOne(ctx, r.tx, scanCursor, "SELECT COALESCE(MAX(rowid), 0) FROM audit_events")
}

func (r *ledgerReader) LatestCursor(ctx context.Context) (int64, error) {
	return readOne(ctx, r.tx, scanCursor, "SELECT COALESCE(MAX(cursor), 0) FROM outbox")
}

// ActionEntry finds the first event a principal wrote under an operator action token.
func (r *ledgerReader) ActionEntry(ctx context.Context, principal domain.Principal, token string) (domain.AuditRow, error) {
	return readOne(ctx, r.tx, scanAudit, "SELECT "+auditColumns+" FROM audit_events"+
		" WHERE actor_id = ? AND actor_kind = ? AND json_extract(detail_json, '$.action.token') = ? ORDER BY rowid LIMIT 1", principal.ID, principal.Kind, token)
}
