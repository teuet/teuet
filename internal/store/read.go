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

const objectiveColumns = "id, title, priority, emergency, created_by, created_by_kind, created_at, ordinal, handle, alias, closed, owner, due_on"

func scanObjective(row scanner) (domain.Objective, error) {
	var d domain.Objective
	err := row.Scan(&d.ID, &d.Title, &d.Priority, &d.Emergency, &d.CreatedBy.ID, &d.CreatedBy.Kind, timestampColumn{&d.CreatedAt}, &d.Ordinal, &d.Handle.Handle, textColumn(&d.Alias), &d.Closed, textColumn(&d.Owner), textColumn(&d.DueOn))
	return d, err
}

func (r *ledgerReader) Objective(ctx context.Context, id domain.ID) (domain.Objective, error) {
	return readOne(ctx, r.tx, scanObjective, "SELECT "+objectiveColumns+" FROM objectives WHERE id = ?", id)
}

const keyResultColumns = "id, objective_id, title, paused, created_by, created_by_kind, created_at, ordinal, handle, alias, closed, closed_at, owner, due_on, target_value, current_value"

func scanKeyResult(row scanner) (domain.KeyResult, error) {
	var d domain.KeyResult
	err := row.Scan(&d.ID, &d.ObjectiveID, &d.Title, &d.Paused, &d.CreatedBy.ID, &d.CreatedBy.Kind, timestampColumn{&d.CreatedAt}, &d.Ordinal, &d.Handle.Handle, textColumn(&d.Alias), &d.Closed, timestampColumn{&d.ClosedAt}, textColumn(&d.Owner), textColumn(&d.DueOn), textColumn(&d.TargetValue), textColumn(&d.CurrentValue))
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
const dossierFields = `kr_id, owner, rev, intent_rev, intent_goal, intent_title, acceptance_json, intent_sha256,
	weight, complexity_tier, task_type, tags_json, repo_targets_json, state, waiting_on, attempts_json, rework_count,
	policy_pack_ver, tokens_cap, cost_cap, wall_cap, min_model_tier, required_capabilities_json,
	park_kind, park_text, reactivate_when,
	approach, priority, delivery_sha256, delivery_intent_rev, delivered_at, confirmed_at,
	confirm_basis, created_by, created_by_kind, created_at, ordinal, handle, alias, folded_into, due_on, order_json, first_json`

const dossierColumns = "id, " + dossierFields + ", last_event_at"

func scanDossier(row scanner) (domain.Dossier, error) {
	var d domain.Dossier
	var park domain.ParkReason
	var deliveryHash *domain.Hash
	var deliveryRev *domain.Revision
	var delivered *time.Time

	err := row.Scan(&d.ID, &d.KRID, &d.Owner, &d.Rev, &d.Intent.Rev, &d.Intent.Goal, &d.Intent.Title,
		jsonColumn{value: &d.Intent.Acceptance}, &d.Intent.SHA256, new(string), &d.ComplexityTier,
		textColumn(&d.TaskType), jsonColumn{value: &d.Tags},
		jsonColumn{value: &d.RepoTargets}, &d.State, &d.WaitingOn, jsonColumn{value: &d.Attempts}, &d.ReworkCount,
		&d.PolicyPackVer, &d.Budget.TokensCap, &d.Budget.CostCap, &d.Budget.WallCap,
		&d.MinModelTier, jsonColumn{value: &d.RequiredCapabilities, nullable: true},
		textColumn(&park.Kind), textColumn(&park.Text), timestampColumn{&park.ReactivateWhen}, &d.Approach, &d.Priority,
		&deliveryHash, &deliveryRev, timestampColumn{&delivered}, timestampColumn{&d.ConfirmedAt}, &d.ConfirmBasis,
		&d.CreatedBy.ID, &d.CreatedBy.Kind, timestampColumn{&d.CreatedAt}, &d.Ordinal, &d.Handle.Handle, textColumn(&d.Alias), &d.FoldedInto, textColumn(&d.DueOn),
		jsonColumn{value: &d.Order, nullable: true}, jsonColumn{value: &d.First, nullable: true},
		timestampColumn{&d.LastEventAt}, jsonColumn{value: &d.DependsOn}, jsonColumn{value: &d.MergeAfter})
	if err != nil {
		return d, err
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
	return readOne(ctx, r.tx, scanDossier, r.tx.withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+" WHERE id = ?", id)
}

func (r *ledgerReader) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	return readList(ctx, r.tx, scanDossier, r.tx.withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+" ORDER BY id")
}

func (r *ledgerReader) ActiveDossiers(ctx context.Context) ([]domain.Dossier, error) {
	return readList(ctx, r.tx, scanDossier,
		r.tx.withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+" WHERE state NOT IN ('confirmed', 'cancelled') ORDER BY id")
}

const runColumns = `id, dossier_id, role, runtime, model, model_tier, effort, node_id, lease_epoch,
	lease_expires_at, last_event_at, session_id, pool_id, shard_key, worktree_path, reviewer_independence,
	router_state_ver, policy_pack_ver, intent_rev, tokens, reserved_cost, cost, cost_basis,
	started_at, ended_at, outcome, failover_from, provenance,
	shadow_proposal_id, shadow_of_run_id, trigger_kind, lease_nonce_hash,
	resume_node_id, resume_run_id, resume_brief_delta, instruction_surface_digest, input_tokens, cache_read_tokens, output_tokens, turns,
	cause, tokens_before_first_write, tokens_unavailable, session_usage_json, known_version`

func scanRun(row scanner) (domain.Run, error) {
	var d domain.Run
	var sessionUsageJSON string
	err := row.Scan(&d.ID, &d.DossierID, &d.Role, &d.Runtime, &d.Model, &d.ModelTier, &d.Effort, &d.NodeID, &d.LeaseEpoch,
		timestampColumn{&d.LeaseExpiresAt}, timestampColumn{&d.LastEventAt}, textColumn(&d.SessionID), textColumn(&d.PoolID), textColumn(&d.ShardKey),
		textColumn(&d.WorktreePath), textColumn(&d.ReviewerIndependence),
		&d.RouterStateVer, &d.PolicyPackVer, &d.IntentRev, &d.Tokens, &d.ReservedCost, &d.Cost, &d.CostBasis,
		timestampColumn{&d.StartedAt}, timestampColumn{&d.EndedAt}, &d.Outcome, &d.FailoverFrom, &d.Provenance,
		&d.ShadowProposalID, &d.ShadowOfRunID, textColumn(&d.TriggerKind), &d.LeaseNonceHash,
		textColumn(&d.ResumeNodeID), textColumn(&d.ResumeRunID), textColumn(&d.ResumeBriefDelta),
		textColumn(&d.InstructionSurfaceDigest), &d.Input, &d.CacheRead, &d.Output, &d.Turns,
		textColumn(&d.Cause), &d.TokensBeforeFirstWrite, textColumn(&d.TokensUnavailable), textColumn(&sessionUsageJSON), &d.KnownVersion)
	if err == nil && sessionUsageJSON != "" {
		var su domain.SessionUsage
		if err = json.Unmarshal([]byte(sessionUsageJSON), &su); err == nil {
			d.SessionUsage = &su
		}
	}
	return d, err
}

func (r *ledgerReader) Run(ctx context.Context, id domain.ID) (domain.Run, error) {
	return readOne(ctx, r.tx, scanRun, "SELECT "+runColumns+" FROM runs WHERE id = ?", id)
}

func (r *ledgerReader) Runs(ctx context.Context, dossier *domain.ID) ([]domain.Run, error) {
	return readFilteredList(ctx, r.tx, scanRun, "SELECT "+runColumns+" FROM runs", "dossier_id = ?", "id", dossier)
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

func (r *ledgerReader) AllArtifactLinks(ctx context.Context) ([]domain.ArtifactLink, error) {
	return readList(ctx, r.tx, scanArtifactLink, "SELECT "+artifactLinkColumns+" FROM artifact_links ORDER BY id")
}

const probeColumns = "id, dossier_id, intent_rev, delivery_sha256, check_id, run_id, evidence_sha256, result, recorded_at"

func scanProbe(row scanner) (domain.ProbeResult, error) {
	var d domain.ProbeResult
	err := row.Scan(&d.ID, &d.DossierID, &d.IntentRev, &d.DeliverySHA256, &d.CheckID, &d.RunID, &d.EvidenceSHA256, &d.Result, timestampColumn{&d.RecordedAt})
	return d, err
}

func (r *ledgerReader) ProbeResults(ctx context.Context, dossier domain.ID) ([]domain.ProbeResult, error) {
	return readList(ctx, r.tx, scanProbe, "SELECT "+probeColumns+" FROM probe_results WHERE dossier_id = ? ORDER BY id", dossier)
}

func (r *ledgerReader) AllProbeResults(ctx context.Context) ([]domain.ProbeResult, error) {
	return readList(ctx, r.tx, scanProbe, "SELECT "+probeColumns+" FROM probe_results ORDER BY id")
}

const verdictColumns = `id, artifact_sha256, dossier_id, intent_rev, decision, severity, reason, production_scenario,
	provenance, principal_id, principal_kind, on_behalf_of, source_msg_id, quote, grant_ref,
	spot_checked, denied_at, unsolicited, idempotency_key, created_at`

func scanVerdict(row scanner) (domain.Verdict, error) {
	var d domain.Verdict
	err := row.Scan(&d.ID, &d.ArtifactSHA256, &d.DossierID, &d.IntentRev, &d.Decision, &d.Severity, &d.Reason,
		textColumn(&d.ProductionScenario), &d.Provenance, &d.Principal.ID, &d.Principal.Kind, &d.OnBehalfOf, textColumn(&d.SourceMsgID), textColumn(&d.Quote),
		textColumn(&d.GrantRef), &d.SpotChecked, timestampColumn{&d.DeniedAt}, &d.Unsolicited, &d.IdempotencyKey, timestampColumn{&d.CreatedAt})
	return d, err
}

func (r *ledgerReader) Verdicts(ctx context.Context, dossier domain.ID) ([]domain.Verdict, error) {
	return readList(ctx, r.tx, scanVerdict, "SELECT "+verdictColumns+" FROM verdicts WHERE dossier_id = ? ORDER BY id", dossier)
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
	return readOne(ctx, r.tx, scanAsk, r.tx.withMembers("asks", askColumns, askMembers)+" WHERE id = ?", id)
}

func (r *ledgerReader) Asks(ctx context.Context, dossier *domain.ID) ([]domain.Ask, error) {
	return readFilteredList(ctx, r.tx, scanAsk, r.tx.withMembers("asks", askColumns, askMembers),
		"id IN (SELECT ask_id FROM ask_dossiers WHERE dossier_id = ?)", "id", dossier)
}

const steerColumns = `id, dossier_id, author_id, author_kind, on_behalf_of, source_msg_id, kind, scope,
	base_rev, applied_rev, overrides_json, payload_json, unsolicited, ask_id, disposition, created_at,
	live, target_run_id, delivered_at, reply, replied_at`

func scanSteer(row scanner) (domain.Steer, error) {
	var d domain.Steer
	err := row.Scan(&d.ID, &d.DossierID, &d.Author.ID, &d.Author.Kind, &d.OnBehalfOf, textColumn(&d.SourceMsgID), &d.Kind, &d.Scope,
		&d.BaseRev, &d.AppliedRev, jsonColumn{value: &d.Overrides}, jsonColumn{value: &d.Payload},
		&d.Unsolicited, &d.AskID, &d.Disposition, timestampColumn{&d.CreatedAt},
		&d.Live, &d.TargetRunID, timestampColumn{&d.DeliveredAt}, textColumn(&d.Reply), timestampColumn{&d.RepliedAt})
	return d, err
}

func (r *ledgerReader) Steers(ctx context.Context, dossier domain.ID) ([]domain.Steer, error) {
	return readList(ctx, r.tx, scanSteer, "SELECT "+steerColumns+" FROM steers WHERE dossier_id = ? ORDER BY id", dossier)
}

// PendingLiveMessages returns a dossier's live info steers not yet delivered, in send
// order: ones still awaiting live injection into a running node, or folding into the
// dossier's next run brief (SPEC §2.7).
func (r *ledgerReader) PendingLiveMessages(ctx context.Context, dossier domain.ID) ([]domain.Steer, error) {
	return readList(ctx, r.tx, scanSteer, "SELECT "+steerColumns+" FROM steers WHERE dossier_id = ? AND live = ? AND delivered_at IS NULL ORDER BY id", dossier, true)
}

const conflictColumns = `id, dossier_id, owner, previous_steer_id, challenging_steer_id, effective_steer_id,
	resolution_steer_id, resolution_verdict_id, opened_at, resolved_at`

func scanConflict(row scanner) (domain.SteerConflict, error) {
	var d domain.SteerConflict
	err := row.Scan(&d.ID, &d.DossierID, &d.Owner, &d.PreviousSteerID, &d.ChallengingSteerID, &d.EffectiveSteerID,
		&d.ResolutionSteerID, &d.ResolutionVerdictID, timestampColumn{&d.OpenedAt}, timestampColumn{&d.ResolvedAt})
	return d, err
}

func (r *ledgerReader) Conflicts(ctx context.Context, dossier *domain.ID) ([]domain.SteerConflict, error) {
	return readFilteredList(ctx, r.tx, scanConflict, "SELECT "+conflictColumns+" FROM steer_conflicts", "dossier_id = ?", "id", dossier)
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

const unclaimedColumns = `id, observation_id, state, expires_at, claimed_dossier_id, resolved_at,
	claim_actor_id, claim_actor_kind, claim_idempotency_key, claim_request_sha256`

func scanUnclaimed(row scanner) (domain.UnclaimedWork, error) {
	var d domain.UnclaimedWork
	var actorID *domain.ID
	var req domain.ClaimRequestID
	err := row.Scan(&d.ID, &d.ObservationID, &d.State, timestampColumn{&d.ExpiresAt}, &d.ClaimedDossierID, timestampColumn{&d.ResolvedAt},
		&actorID, textColumn(&req.Actor.Kind), textColumn(&req.IdempotencyKey), textColumn(&req.RequestSHA256))
	if actorID != nil {
		req.Actor.ID = *actorID
	}
	if actorID != nil || req != (domain.ClaimRequestID{}) {
		d.ClaimRequest = &req
	}
	return d, err
}

func (r *ledgerReader) UnclaimedItem(ctx context.Context, id domain.ID) (domain.UnclaimedWork, error) {
	return readOne(ctx, r.tx, scanUnclaimed, "SELECT "+unclaimedColumns+" FROM unclaimed_work WHERE id = ?", id)
}

func (r *ledgerReader) UnclaimedByClaimKey(ctx context.Context, actor domain.ID, key string) (domain.UnclaimedWork, error) {
	return readOne(ctx, r.tx, scanUnclaimed,
		"SELECT "+unclaimedColumns+" FROM unclaimed_work WHERE claim_actor_id = ? AND claim_idempotency_key = ?", actor, key)
}

func (r *ledgerReader) Unclaimed(ctx context.Context, state *domain.UnclaimedState) ([]domain.UnclaimedWork, error) {
	return readFilteredList(ctx, r.tx, scanUnclaimed, "SELECT "+unclaimedColumns+" FROM unclaimed_work", "state = ?", "id", state)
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

// Both edges of a half-open interval round up when compared with stored microseconds.
func auditBound(value time.Time) int64 {
	micros := value.UnixMicro()
	if value.Nanosecond()%int(time.Microsecond) != 0 {
		return micros + 1
	}
	return micros
}

// auditQuery builds the Audit() SQL and its args. It is also used directly by tests that pin
// the query plan to the kind and dossier_id+kind indexes (store/migrations 0027, store/pgmigrations
// 0021): a fresh node_retired or delivery-run audit read runs on every lease pull and sweep, so a
// full table scan here is the kernel's dominant cost on a 66k-row ledger.
func auditQuery(tx ledgerSQL, filter AuditFilter) (string, []any) {
	// Audit rows read in commit order. SQLite keeps it in the append-only table's rowid,
	// so history outlives pruned outbox rows (SPEC §11.2); time-partitioned Postgres
	// takes it from the outbox cursor.
	from, order := " FROM audit_events", "audit_events.rowid"
	if tx.dialect == postgresDialect {
		from, order = tx.auditJoin(), "cursor"
	}
	query := "SELECT audit_events." + auditColumns + from + " WHERE TRUE"
	var args []any
	if !filter.Window.From.IsZero() {
		query += " AND at >= ?"
		args = append(args, auditBound(filter.Window.From))
	}
	if !filter.Window.To.IsZero() {
		query += " AND at < ?"
		args = append(args, auditBound(filter.Window.To))
	}
	if filter.EntityID != nil {
		query += " AND entity_id = ?"
		args = append(args, *filter.EntityID)
	}
	if filter.DossierID != nil {
		query += " AND dossier_id = ?"
		args = append(args, *filter.DossierID)
	}
	if len(filter.Kinds) > 0 {
		query += " AND kind IN (" + placeholders(len(filter.Kinds)) + ")"
		for _, kind := range filter.Kinds {
			args = append(args, kind)
		}
	}
	if filter.AfterRev != nil {
		query += " AND dossier_rev > ?"
		args = append(args, *filter.AfterRev)
	}
	if filter.ThroughRev != nil {
		query += " AND dossier_rev <= ?"
		args = append(args, *filter.ThroughRev)
	}
	return query + " ORDER BY " + order, args
}

func (r *ledgerReader) Audit(ctx context.Context, filter AuditFilter) ([]domain.AuditRow, error) {
	query, args := auditQuery(r.tx, filter)
	return readList(ctx, r.tx, scanAudit, query, args...)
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
	return readList(ctx, r.tx, scanOutbox, "SELECT cursor, audit_events."+auditColumns+r.tx.auditJoin()+
		" WHERE cursor > ? ORDER BY cursor LIMIT ?", after, limit)
}

func scanCursor(row scanner) (int64, error) {
	var cursor int64
	err := row.Scan(&cursor)
	return cursor, err
}

func (r *ledgerReader) LatestCursor(ctx context.Context) (int64, error) {
	return readOne(ctx, r.tx, scanCursor, "SELECT COALESCE(MAX(cursor), 0) FROM outbox")
}

// ActionEntry finds the first event a principal wrote under an operator action token.
func (r *ledgerReader) ActionEntry(ctx context.Context, principal domain.ID, token string) (domain.AuditRow, error) {
	from, order, token_ := " FROM audit_events", "audit_events.rowid", "json_extract(detail_json, '$.action.token')"
	if r.tx.dialect == postgresDialect {
		from, order, token_ = r.tx.auditJoin(), "cursor", "(detail_json::jsonb->'action'->>'token')"
	}
	return readOne(ctx, r.tx, scanAudit, "SELECT audit_events."+auditColumns+from+
		" WHERE actor_id = ? AND "+token_+" = ? ORDER BY "+order+" LIMIT 1", principal, token)
}
