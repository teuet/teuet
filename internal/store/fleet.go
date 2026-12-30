package store

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func normalizeReading[T any](r domain.Reading[T]) domain.Reading[T] {
	r.Freshness = utcPtr(r.Freshness)
	return r
}

// nullableMicro stores a zero time.Time as SQL NULL rather than the epoch, for a plain
// (non-pointer) timestamp field that is genuinely optional, like HostedL3Heartbeat.StartedAt
// and NextRestartAt.
func nullableMicro(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMicro()
}

// upsert inserts a record by its primary key (the first column in columns), or updates
// it when an existing row differs. Identical replays leave history unchanged.
func (t *ledgerTx) upsert(ctx context.Context, table, columns string, values []any) (bool, error) {
	key, fields, _ := strings.Cut(columns, ", ")
	incoming := qualifyFields("excluded", fields)
	current := qualifyFields(table, fields)
	return t.execChanged(ctx, insertSQL(table, columns, len(values))+
		" ON CONFLICT("+key+") DO UPDATE SET ("+fields+") = ("+incoming+")"+
		" WHERE ("+current+") IS DISTINCT FROM ("+incoming+")", values...)
}

func (t *ledgerTx) RecordNodeHeartbeat(ctx context.Context, hb domain.NodeHeartbeat, leaseExpiresAt time.Time, leases []domain.LeaseHeartbeat, preserveWorker bool) error {
	nodeID, at := hb.NodeID, hb.LastSeenAt
	var buildChangedAt *time.Time
	if hb.Build != "" {
		buildChangedAt = &at
	}
	tx := t.tx
	// instance_changed_at, superseded_instance, and superseded_since let the node_duplicate
	// detector (SPEC §5.1, kernel.Heartbeat) tell a real duplicate (the instance it
	// superseded heartbeats again while this one is still live, past the overlap grace) from
	// an ordinary restart or rolling swap. SupersededInstance clears to '' and
	// SupersededSince clears to NULL on a draining transfer; SupersededSince stays fixed
	// while the same two instances alternate, while InstanceChangedAt moves whenever
	// Instance changes so single-instance resolution still waits a full lease TTL. Both are
	// pure functions of the stored row and this heartbeat's own (instance, draining, at).
	// version and upgrade_policy (SPEC requirement 1-3) are plain last-reported facts, like
	// instance: an empty report (an older node) leaves the stored value untouched rather
	// than clearing it.
	affected, err := execAffected(ctx, tx, `INSERT INTO node_heartbeats (node_id, last_seen_at, build, build_changed_at, instance, draining, instance_changed_at, superseded_instance, superseded_since, version, upgrade_policy, capacity)
		SELECT id, ?, ?, ?, ?, ?, ?, '', NULL, ?, ?, ? FROM nodes WHERE id = ?
		ON CONFLICT(node_id) DO UPDATE SET last_seen_at = max(node_heartbeats.last_seen_at, excluded.last_seen_at),
			build = CASE WHEN excluded.build = '' THEN node_heartbeats.build ELSE excluded.build END,
			build_changed_at = CASE WHEN excluded.build <> '' AND excluded.build <> node_heartbeats.build
				THEN excluded.last_seen_at ELSE node_heartbeats.build_changed_at END,
			instance = excluded.instance, draining = excluded.draining, capacity = excluded.capacity, legacy_host = FALSE,
			instance_changed_at = CASE WHEN excluded.instance <> node_heartbeats.instance
				THEN excluded.last_seen_at ELSE node_heartbeats.instance_changed_at END,
			superseded_instance = CASE WHEN excluded.instance = node_heartbeats.instance THEN node_heartbeats.superseded_instance
				WHEN node_heartbeats.draining THEN '' ELSE node_heartbeats.instance END,
			superseded_since = CASE WHEN excluded.instance = node_heartbeats.instance THEN node_heartbeats.superseded_since
				WHEN node_heartbeats.draining OR node_heartbeats.instance = '' THEN NULL
				WHEN excluded.instance = node_heartbeats.superseded_instance AND node_heartbeats.superseded_since IS NOT NULL THEN node_heartbeats.superseded_since
				ELSE excluded.last_seen_at END,
			version = CASE WHEN excluded.version = '' THEN node_heartbeats.version ELSE excluded.version END,
			upgrade_policy = CASE WHEN excluded.upgrade_policy = '' THEN node_heartbeats.upgrade_policy ELSE excluded.upgrade_policy END
		WHERE (NOT ? OR node_heartbeats.instance = '')
			AND NOT (excluded.draining AND node_heartbeats.instance <> '' AND excluded.instance <> '' AND node_heartbeats.instance <> excluded.instance)`,
		at.UnixMicro(), hb.Build, unixMicro(buildChangedAt), hb.Instance, hb.Draining, at.UnixMicro(), hb.Version, hb.UpgradePolicy, jsonColumn{value: hb.Capacity, nullable: true}, nodeID, preserveWorker)
	if err != nil {
		return fmt.Errorf("record node heartbeat %q: %w", nodeID, err)
	}
	if affected == 0 {
		// A report can preserve the current worker row and still renew
		// its own leases. Only an unknown node is an error.
		r := ledgerReader{tx: tx}
		if _, err := r.NodeHeartbeat(ctx, nodeID); err != nil {
			return err
		}
	}
	expiresMicros := leaseExpiresAt.UnixMicro()
	for _, lease := range leases {
		if lease.LeaseEpoch <= 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs
			SET lease_expires_at = max(lease_expires_at, ?),
			    check_progress = CASE WHEN role IN ('merge', 'verifier') THEN ? ELSE NULL END
			WHERE id = ? AND node_id = ? AND lease_epoch = ? AND ended_at IS NULL AND lease_expires_at > ?`,
			expiresMicros, jsonColumn{value: lease.Checks, nullable: true}, lease.RunID, nodeID, lease.LeaseEpoch, at.UnixMicro()); err != nil {
			return fmt.Errorf("extend run lease %q: %w", lease.RunID, err)
		}
		// last_event_at only ever moves forward (SPEC §8.3, §5.1 run_silent); a lease
		// reporting no event this heartbeat (zero LastEventAt) leaves the stored value
		// alone. COALESCE covers a still-NULL column (a run leased before this field
		// existed): SQLite's scalar max(), unlike its MAX() aggregate, returns NULL
		// if either argument is NULL.
		if lease.LastEventAt.IsZero() {
			continue
		}
		eventMicros := lease.LastEventAt.UnixMicro()
		if _, err := tx.ExecContext(ctx, `UPDATE runs
			SET last_event_at = COALESCE(max(last_event_at, ?), ?)
			WHERE id = ? AND node_id = ? AND lease_epoch = ? AND ended_at IS NULL`,
			eventMicros, eventMicros, lease.RunID, nodeID, lease.LeaseEpoch); err != nil {
			return fmt.Errorf("record run last event %q: %w", lease.RunID, err)
		}
	}
	for _, lease := range leases {
		// The runtime session id, once the adapter has emitted it, is recorded on the
		// run the first heartbeat that carries it so it survives even if the run is
		// later revoked or crashes before any receipt (SPEC §8.3, §8.7).
		// Set-once: a later heartbeat never overwrites an already-recorded session.
		if lease.LeaseEpoch <= 0 || lease.SessionID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs
			SET session_id = ?
			WHERE id = ? AND node_id = ? AND lease_epoch = ? AND ended_at IS NULL
				AND (session_id IS NULL OR session_id = '')`,
			lease.SessionID, lease.RunID, nodeID, lease.LeaseEpoch); err != nil {
			return fmt.Errorf("record run session %q: %w", lease.RunID, err)
		}
	}
	return nil
}

func (r *ledgerReader) Objectives(ctx context.Context) ([]domain.Objective, error) {
	return readList(ctx, r.tx, scanObjective, "SELECT "+objectiveColumns+" FROM objectives ORDER BY id")
}

func (r *ledgerReader) KeyResults(ctx context.Context) ([]domain.KeyResult, error) {
	return readList(ctx, r.tx, scanKeyResult, "SELECT "+keyResultColumns+" FROM key_results ORDER BY id")
}

const nodeColumns = `id, rev, owner, token_hash, accept_from_json, repos_json, runtimes_json,
	capabilities_json, quota_sharing, registered_at, lost_at`

func scanNode(row scanner) (domain.Node, error) {
	var d domain.Node
	err := row.Scan(&d.ID, &d.Rev, &d.Owner, &d.TokenHash, jsonColumn{value: &d.AcceptFrom}, jsonColumn{value: &d.Repos},
		jsonColumn{value: &d.Runtimes}, jsonColumn{value: &d.Capabilities}, &d.QuotaSharing, timestampColumn{&d.RegisteredAt}, timestampColumn{&d.LostAt})
	return d, err
}

func nodeValues(d domain.Node) []any {
	return []any{d.ID, d.Rev, d.Owner, d.TokenHash, jsonArray(d.AcceptFrom), jsonArray(d.Repos),
		jsonArray(d.Runtimes), jsonArray(d.Capabilities), cmp.Or(d.QuotaSharing, domain.QuotaOwnOnly), d.RegisteredAt.UnixMicro(), unixMicro(d.LostAt)}
}

func (r *ledgerReader) Node(ctx context.Context, id domain.ID) (domain.Node, error) {
	return readOne(ctx, r.tx, scanNode, "SELECT "+nodeColumns+" FROM nodes WHERE id = ?", id)
}

func (r *ledgerReader) NodeByTokenHash(ctx context.Context, hash domain.Hash) (domain.Node, error) {
	return readOne(ctx, r.tx, scanNode, "SELECT "+nodeColumns+" FROM nodes WHERE token_hash = ?", hash)
}

func (r *ledgerReader) Nodes(ctx context.Context) ([]domain.Node, error) {
	return readList(ctx, r.tx, scanNode, "SELECT "+nodeColumns+" FROM nodes ORDER BY id")
}

const nodeHeartbeatColumns = "node_id, last_seen_at, build, build_changed_at, instance, draining, instance_changed_at, superseded_instance, superseded_since, version, upgrade_policy, host_instance, host_seen_at, capacity"

func scanNodeHeartbeat(row scanner) (domain.NodeHeartbeat, error) {
	var d domain.NodeHeartbeat
	err := row.Scan(&d.NodeID, timestampColumn{&d.LastSeenAt}, &d.Build, timestampColumn{&d.BuildChangedAt}, &d.Instance, &d.Draining,
		timestampColumn{&d.InstanceChangedAt}, &d.SupersededInstance, timestampColumn{&d.SupersededSince}, &d.Version, &d.UpgradePolicy, &d.HostInstance, timestampColumn{&d.HostSeenAt}, jsonColumn{value: &d.Capacity, nullable: true})
	return d, err
}

func (r *ledgerReader) NodeHeartbeat(ctx context.Context, nodeID domain.ID) (domain.NodeHeartbeat, error) {
	return readOne(ctx, r.tx, scanNodeHeartbeat, "SELECT "+nodeHeartbeatColumns+" FROM node_heartbeats WHERE node_id = ?", nodeID)
}

func (r *ledgerReader) NodeHeartbeats(ctx context.Context) ([]domain.NodeHeartbeat, error) {
	return readList(ctx, r.tx, scanNodeHeartbeat, "SELECT "+nodeHeartbeatColumns+" FROM node_heartbeats ORDER BY node_id")
}

const poolColumns = `id, node_id, runtime, vendor, models_json, model_capabilities_json, allowed_repos_json, circuit, incident_id, retry_at,
	remaining_units_json, remaining_fraction_json, last_probe_at, probe_ok, updated_at, unavailable, instruction_surface_digest, declarations_at`

// Keep the window with its fraction in the existing reading document.
type poolFraction struct {
	domain.Reading[float64]
	domain.QuotaWindow
	EffortInModel bool `json:"effort_in_model,omitempty"`
}

func scanPool(row scanner) (domain.PoolSnapshot, error) {
	var d domain.PoolSnapshot
	var fraction poolFraction
	err := row.Scan(&d.ID, &d.NodeID, &d.Runtime, &d.Vendor, jsonColumn{value: &d.Models}, jsonColumn{value: &d.ModelCapabilities}, jsonColumn{value: &d.AllowedRepos},
		&d.Circuit, textColumn(&d.IncidentID), timestampColumn{&d.RetryAt}, jsonColumn{value: &d.RemainingUnits}, jsonColumn{value: &fraction},
		timestampColumn{&d.LastProbeAt}, &d.ProbeOK, timestampColumn{&d.UpdatedAt}, &d.Unavailable, textColumn(&d.InstructionSurfaceDigest), timestampColumn{&d.DeclarationsAt})
	d.RemainingFraction, d.QuotaWindow, d.EffortInModel = fraction.Reading, fraction.QuotaWindow, fraction.EffortInModel
	if len(d.ModelCapabilities) == 0 {
		d.ModelCapabilities = nil
	}
	return d, err
}

func poolValues(d domain.PoolSnapshot) []any {
	return []any{d.ID, d.NodeID, d.Runtime, d.Vendor, jsonArray(d.Models), jsonArray(d.ModelCapabilities), jsonArray(d.AllowedRepos),
		d.Circuit, nullString(string(d.IncidentID)), unixMicro(d.RetryAt),
		jsonColumn{value: normalizeReading(d.RemainingUnits)}, jsonColumn{value: poolFraction{normalizeReading(d.RemainingFraction), d.QuotaWindow, d.EffortInModel}},
		unixMicro(d.LastProbeAt), d.ProbeOK, d.UpdatedAt.UnixMicro(), d.Unavailable, nullString(d.InstructionSurfaceDigest), unixMicro(d.DeclarationsAt)}
}

func (r *ledgerReader) Pool(ctx context.Context, id domain.ID) (domain.PoolSnapshot, error) {
	return readOne(ctx, r.tx, scanPool, "SELECT "+poolColumns+" FROM pools WHERE id = ?", id)
}

func (r *ledgerReader) Pools(ctx context.Context, nodeID *domain.ID) ([]domain.PoolSnapshot, error) {
	return readFilteredList(ctx, r.tx, scanPool, "SELECT "+poolColumns+" FROM pools", "node_id = ?", "id", nodeID)
}

const pathClaimColumns = "id, repo_id, dossier_id, run_id, paths_json, claimed_at, released_at"

func scanPathClaim(row scanner) (domain.PathClaim, error) {
	var d domain.PathClaim
	err := row.Scan(&d.ID, &d.RepoID, &d.DossierID, &d.RunID, jsonColumn{value: &d.Paths}, timestampColumn{&d.ClaimedAt}, timestampColumn{&d.ReleasedAt})
	return d, err
}

func (r *ledgerReader) PathClaims(ctx context.Context, repoID *domain.ID) ([]domain.PathClaim, error) {
	return readFilteredList(ctx, r.tx, scanPathClaim, "SELECT "+pathClaimColumns+" FROM path_claims", "repo_id = ?", "id", repoID)
}

func (r *ledgerReader) ActivePathClaims(ctx context.Context) ([]domain.PathClaim, error) {
	return readList(ctx, r.tx, scanPathClaim, "SELECT "+pathClaimColumns+" FROM path_claims WHERE released_at IS NULL ORDER BY repo_id, id")
}

func (r *ledgerReader) DossierPathClaims(ctx context.Context, id domain.ID) ([]domain.PathClaim, error) {
	return readList(ctx, r.tx, scanPathClaim, "SELECT "+pathClaimColumns+" FROM path_claims WHERE dossier_id = ? ORDER BY id", id)
}

const sideEffectColumns = `op_id, dossier_id, run_id, lease_epoch, intent_rev, action, target,
	irreversible, state, result_ref, reason, requested_at, updated_at, lease_nonce_hash, node_id, held_predicate`

func scanSideEffect(row scanner) (domain.SideEffect, error) {
	var d domain.SideEffect
	err := row.Scan(&d.OpID, &d.DossierID, &d.RunID, &d.LeaseEpoch, &d.IntentRev, &d.Action, &d.Target,
		&d.Irreversible, &d.State, textColumn(&d.ResultRef), textColumn(&d.Reason), timestampColumn{&d.RequestedAt}, timestampColumn{&d.UpdatedAt},
		&d.LeaseNonceHash, &d.NodeID, textColumn(&d.HeldPredicate))
	return d, err
}

func sideEffectValues(d domain.SideEffect) []any {
	return []any{d.OpID, d.DossierID, d.RunID, d.LeaseEpoch, d.IntentRev, d.Action, d.Target,
		d.Irreversible, d.State, nullString(d.ResultRef), nullString(d.Reason),
		d.RequestedAt.UnixMicro(), d.UpdatedAt.UnixMicro(), d.LeaseNonceHash, d.NodeID, nullString(d.HeldPredicate)}
}

func (r *ledgerReader) SideEffect(ctx context.Context, opID domain.Hash) (domain.SideEffect, error) {
	return readOne(ctx, r.tx, scanSideEffect, "SELECT "+sideEffectColumns+" FROM side_effects WHERE op_id = ?", opID)
}

// The partial index uses the same predicate. Keep it in sync when changing the probe candidates.
const mergeProbePredicate = `(action = 'merge' AND (
    state = 'outcome_unknown'
    OR (state = 'committed' AND COALESCE(result_ref, '') = '' AND replace(target, 'refs/heads/', '') <> target)
    OR (replace(target, 'refs/heads/', '') = target AND (
        state = 'submitted'
        OR (state = 'fence_rejected' AND COALESCE(result_ref, '') <> ''
            AND substr(COALESCE(reason, '') || ':', 1, length('external_closed:')) <> 'external_closed:'
            AND substr(COALESCE(reason, '') || ':', 1, length('external_withdrawn:')) <> 'external_withdrawn:'
            AND substr(COALESCE(reason, '') || ':', 1, length('external_content_mismatch:')) <> 'external_content_mismatch:')
    ))
)) IS TRUE`

func (r *ledgerReader) SideEffects(ctx context.Context, filter SideEffectFilter) ([]domain.SideEffect, error) {
	query := "SELECT " + sideEffectColumns + " FROM side_effects"
	if filter.DossierIDs != nil {
		return readList(ctx, r.tx, scanSideEffect, query+" WHERE dossier_id IN ("+jsonIDs+") ORDER BY op_id", jsonArray(filter.DossierIDs))
	}
	if filter.Scope == SideEffectsAll {
		return readFilteredList(ctx, r.tx, scanSideEffect, query, "dossier_id = ?", "op_id", filter.DossierID)
	}
	predicate := mergeProbePredicate
	if filter.Scope == SideEffectsMergeProbesOrRequested {
		predicate = "(" + predicate + " OR state = 'requested')"
	}
	query += " WHERE " + predicate
	var args []any
	if filter.DossierID != nil {
		query += " AND dossier_id = ?"
		args = append(args, *filter.DossierID)
	}
	return readList(ctx, r.tx, scanSideEffect, query+" ORDER BY op_id", args...)
}

const alertColumns = "id, kind, root_cause_key, addressee, tier, message, pool_id, state, opened_at, resolved_at, answer"

func scanAlert(row scanner) (domain.Alert, error) {
	var d domain.Alert
	err := row.Scan(&d.ID, &d.Kind, &d.RootCauseKey, &d.Addressee, &d.Tier, &d.Message,
		&d.PoolID, &d.State, timestampColumn{&d.OpenedAt}, timestampColumn{&d.ResolvedAt}, jsonColumn{value: &d.Answer, nullable: true}, jsonColumn{value: &d.DossierIDs})
	return d, err
}

func alertValues(d domain.Alert) []any {
	return []any{d.ID, d.Kind, d.RootCauseKey, d.Addressee, d.Tier, d.Message,
		d.PoolID, d.State, d.OpenedAt.UnixMicro(), unixMicro(d.ResolvedAt), jsonColumn{value: d.Answer, nullable: true}}
}

func (r *ledgerReader) Alert(ctx context.Context, id domain.ID) (domain.Alert, error) {
	return readOne(ctx, r.tx, scanAlert, withMembers("alerts", alertColumns, alertMembers)+" WHERE id = ?", id)
}

func (r *ledgerReader) Alerts(ctx context.Context, state *domain.AlertState) ([]domain.Alert, error) {
	return readFilteredList(ctx, r.tx, scanAlert, withMembers("alerts", alertColumns, alertMembers), "state = ?", "id", state)
}

func (r *ledgerReader) DossierAlerts(ctx context.Context, id domain.ID) ([]domain.Alert, error) {
	return readList(ctx, r.tx, scanAlert, withMembers("alerts", alertColumns, alertMembers)+
		" WHERE state = 'open' AND id IN (SELECT alert_id FROM alert_dossiers WHERE dossier_id = ?) ORDER BY id", id)
}

// InboxPeers reads live inputs that can affect the groups of the supplied roots.
func (r *ledgerReader) InboxPeers(ctx context.Context, roots, signIns []string) ([]domain.Ask, []domain.Alert, []domain.AuditFinding, error) {
	value := "value"
	if r.tx.postgres {
		value = "json_extract(value, '$')"
	}
	const values = " FROM json_each(?, '$')"
	rootSet := " IN (SELECT " + value + values + ")"
	keys := jsonArray(roots)
	asks, err := readList(ctx, r.tx, scanAsk, withMembers("asks", askColumns, askMembers)+
		" WHERE state = 'open' AND root_cause_key"+rootSet+" ORDER BY id", keys)
	if err != nil {
		return nil, nil, nil, err
	}
	alerts, err := readList(ctx, r.tx, scanAlert, withMembers("alerts", alertColumns, alertMembers)+
		" WHERE state = 'open' AND (root_cause_key"+rootSet+" OR (kind = 'notice' AND EXISTS ("+
		"SELECT 1"+values+" WHERE substr(root_cause_key, 1, length("+value+")) = "+value+"))) ORDER BY id",
		keys, jsonArray(signIns))
	if err != nil {
		return nil, nil, nil, err
	}
	// The root expressions match inbox.findingRootCauseKey.
	findings, err := readList(ctx, r.tx, scanAuditFinding, "SELECT "+auditFindingColumns+" FROM audit_findings"+`
		WHERE (state = 'open' AND ('audit:' || category || ':' || dossier_id)`+rootSet+`)
		   OR (state = 'acknowledged' AND decision_by_kind = 'kernel' AND ('closed_findings:' || shard_key)`+rootSet+`)
		ORDER BY id`, keys, keys)
	return asks, alerts, findings, err
}

const digestColumns = "id, kind, addressee, period_key, item_count, delivered, unavailable, sent_at"

func scanDigest(row scanner) (domain.Digest, error) {
	var d domain.Digest
	err := row.Scan(&d.ID, &d.Kind, &d.Addressee, &d.PeriodKey, &d.ItemCount, &d.Delivered, textColumn(&d.Unavailable), timestampColumn{&d.SentAt})
	return d, err
}

func (r *ledgerReader) Digests(ctx context.Context, kind string) ([]domain.Digest, error) {
	query := "SELECT " + digestColumns + " FROM digests"
	if kind != "" {
		return readList(ctx, r.tx, scanDigest, query+" WHERE kind = ? ORDER BY id", kind)
	}
	return readList(ctx, r.tx, scanDigest, query+" ORDER BY id")
}

const wakeTriggerColumns = "id, shard_key, dossier_id, intent_rev, cause, detail, created_at, consumed_by_run_id, consumed_at"

func scanWakeTrigger(row scanner) (domain.WakeTrigger, error) {
	var d domain.WakeTrigger
	err := row.Scan(&d.ID, &d.ShardKey, &d.DossierID, &d.IntentRev, &d.Cause, &d.Detail, timestampColumn{&d.CreatedAt}, &d.ConsumedByRunID, timestampColumn{&d.ConsumedAt})
	return d, err
}

func (r *ledgerReader) WakeTriggers(ctx context.Context, shardKey string, pendingOnly bool) ([]domain.WakeTrigger, error) {
	query := "SELECT " + wakeTriggerColumns + " FROM wake_triggers WHERE TRUE"
	var args []any
	if shardKey != "" {
		query += " AND shard_key = ?"
		args = append(args, shardKey)
	}
	if pendingOnly {
		query += " AND consumed_by_run_id IS NULL"
	}
	return readList(ctx, r.tx, scanWakeTrigger, query+" ORDER BY id", args...)
}

const shardLockColumns = "shard_key, epoch, holder_run_id, lease_expires_at, buckets, under_merge_since, updated_at"

func scanShardLock(row scanner) (domain.ShardLock, error) {
	var d domain.ShardLock
	err := row.Scan(&d.ShardKey, &d.Epoch, &d.HolderRunID, timestampColumn{&d.LeaseExpiresAt}, &d.Buckets, timestampColumn{&d.UnderMergeSince}, timestampColumn{&d.UpdatedAt})
	return d, err
}

func shardLockValues(d domain.ShardLock) []any {
	return []any{d.ShardKey, d.Epoch, d.HolderRunID, unixMicro(d.LeaseExpiresAt),
		cmp.Or(d.Buckets, 1), unixMicro(d.UnderMergeSince), d.UpdatedAt.UnixMicro()}
}

func (r *ledgerReader) ShardLock(ctx context.Context, shardKey string) (domain.ShardLock, error) {
	return readOne(ctx, r.tx, scanShardLock, "SELECT "+shardLockColumns+" FROM shard_locks WHERE shard_key = ?", shardKey)
}

func (r *ledgerReader) ShardLocks(ctx context.Context) ([]domain.ShardLock, error) {
	return readList(ctx, r.tx, scanShardLock, "SELECT "+shardLockColumns+" FROM shard_locks ORDER BY shard_key")
}

const hostedL3LeaseColumns = "member_id, node_id, epoch, expires_at, updated_at, mode, runtime, instance, proof_hash"

func scanHostedL3Lease(row scanner) (domain.HostedL3Lease, error) {
	var d domain.HostedL3Lease
	err := row.Scan(&d.MemberID, &d.NodeID, &d.Epoch, timestampColumn{&d.ExpiresAt}, timestampColumn{&d.UpdatedAt}, &d.Mode, &d.Runtime, &d.Instance, &d.ProofHash)
	return d, err
}

func hostedL3LeaseValues(d domain.HostedL3Lease) []any {
	return []any{d.MemberID, d.NodeID, d.Epoch, d.ExpiresAt.UnixMicro(), d.UpdatedAt.UnixMicro(), d.Mode, d.Runtime, d.Instance, d.ProofHash}
}

func (r *ledgerReader) HostedL3Lease(ctx context.Context, memberID domain.ID) (domain.HostedL3Lease, error) {
	return readOne(ctx, r.tx, scanHostedL3Lease, "SELECT "+hostedL3LeaseColumns+" FROM hosted_l3_leases WHERE member_id = ?", memberID)
}

func (r *ledgerReader) HostedL3Leases(ctx context.Context) ([]domain.HostedL3Lease, error) {
	return readList(ctx, r.tx, scanHostedL3Lease, "SELECT "+hostedL3LeaseColumns+" FROM hosted_l3_leases ORDER BY member_id")
}

const hostedL3HeartbeatColumns = "member_id, node_id, epoch, session_id, started_at, last_seen_at, restart_count, next_restart_at, unavailable, attention_kind, attention_since, last_rotated_at, context_left_pct, context_unavailable_reason, usage_json, problem"

func scanHostedL3Heartbeat(row scanner) (domain.HostedL3Heartbeat, error) {
	var d domain.HostedL3Heartbeat
	err := row.Scan(&d.MemberID, &d.NodeID, &d.Epoch, &d.SessionID, timestampColumn{&d.StartedAt}, timestampColumn{&d.LastSeenAt},
		&d.RestartCount, timestampColumn{&d.NextRestartAt}, &d.Unavailable, &d.AttentionKind, timestampColumn{&d.AttentionSince},
		timestampColumn{&d.LastRotatedAt}, &d.ContextLeftPct, &d.ContextUnavailableReason, jsonColumn{value: &d.Usage, nullable: true}, &d.Problem)
	return d, err
}

func (r *ledgerReader) HostedL3Heartbeat(ctx context.Context, memberID domain.ID) (domain.HostedL3Heartbeat, error) {
	return readOne(ctx, r.tx, scanHostedL3Heartbeat, "SELECT "+hostedL3HeartbeatColumns+" FROM hosted_l3_heartbeats WHERE member_id = ?", memberID)
}

func (r *ledgerReader) HostedL3Heartbeats(ctx context.Context) ([]domain.HostedL3Heartbeat, error) {
	return readList(ctx, r.tx, scanHostedL3Heartbeat, "SELECT "+hostedL3HeartbeatColumns+" FROM hosted_l3_heartbeats ORDER BY member_id")
}

func (t *ledgerTx) RecordHostInstance(ctx context.Context, hb domain.NodeHeartbeat) error {
	// A migrated instance might belong to the old standalone host. Only
	// advance liveness until an ordinary heartbeat clears the flag above.
	seen := nullableMicro(hb.HostSeenAt)
	_, err := t.execChanged(ctx, `UPDATE node_heartbeats SET host_instance = ?, host_seen_at = ?,
		last_seen_at = CASE WHEN legacy_host AND last_seen_at < ? THEN ? ELSE last_seen_at END
		WHERE node_id = ?`, hb.HostInstance, seen, seen, seen, hb.NodeID)
	return t.poison(err)
}

func (t *ledgerTx) RecordHostedL3Heartbeat(ctx context.Context, hb domain.HostedL3Heartbeat) error {
	_, err := t.upsert(ctx, "hosted_l3_heartbeats", hostedL3HeartbeatColumns, []any{
		hb.MemberID, hb.NodeID, hb.Epoch, hb.SessionID, nullableMicro(hb.StartedAt), hb.LastSeenAt.UnixMicro(),
		hb.RestartCount, nullableMicro(hb.NextRestartAt), hb.Unavailable, hb.AttentionKind, nullableMicro(hb.AttentionSince),
		nullableMicro(hb.LastRotatedAt), hb.ContextLeftPct, hb.ContextUnavailableReason, jsonColumn{value: hb.Usage, nullable: true}, hb.Problem,
	})
	return t.poison(err)
}

const budgetPolicyColumns = "scope, daily_cap_usd, default_run_cap, default_dossier_cap, updated_by, updated_by_kind, updated_at"

func scanBudgetPolicy(row scanner) (domain.BudgetPolicy, error) {
	var d domain.BudgetPolicy
	err := row.Scan(&d.Scope, &d.DailyCapUSD, &d.DefaultRunCap, &d.DefaultDossierCap,
		&d.UpdatedBy.ID, &d.UpdatedBy.Kind, timestampColumn{&d.UpdatedAt})
	return d, err
}

func budgetPolicyValues(d domain.BudgetPolicy) []any {
	return []any{d.Scope, d.DailyCapUSD, d.DefaultRunCap, d.DefaultDossierCap,
		d.UpdatedBy.ID, d.UpdatedBy.Kind, d.UpdatedAt.UnixMicro()}
}

func (r *ledgerReader) BudgetPolicy(ctx context.Context, scope string) (domain.BudgetPolicy, error) {
	return readOne(ctx, r.tx, scanBudgetPolicy, "SELECT "+budgetPolicyColumns+" FROM budget_policies WHERE scope = ?", scope)
}

func (r *ledgerReader) BudgetPolicies(ctx context.Context) ([]domain.BudgetPolicy, error) {
	return readList(ctx, r.tx, scanBudgetPolicy, "SELECT "+budgetPolicyColumns+" FROM budget_policies ORDER BY scope")
}

func (t *ledgerTx) InsertNode(ctx context.Context, d domain.Node, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityNode, d.ID, "nodes", nodeColumns, nodeValues(d)...)
}

func (t *ledgerTx) UpdateNode(ctx context.Context, base domain.Revision, d domain.Node, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityNode, d.ID, nil, func() (bool, error) {
		if d.Rev <= base || d.Rev-1 != base {
			return false, ErrConflict
		}
		return t.replace(ctx, "nodes", nodeColumns, "rev = ?", base, nodeValues(d))
	})
}

func (t *ledgerTx) UpsertPool(ctx context.Context, d domain.PoolSnapshot, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityPool, d.ID, nil, func() (bool, error) {
		return t.upsert(ctx, "pools", poolColumns, poolValues(d))
	})
}

func (t *ledgerTx) InsertPathClaim(ctx context.Context, d domain.PathClaim, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityPathClaim, d.ID, "path_claims", pathClaimColumns,
		d.ID, d.RepoID, d.DossierID, d.RunID, jsonArray(d.Paths), d.ClaimedAt.UnixMicro(), unixMicro(d.ReleasedAt))
}

func (t *ledgerTx) ReleasePathClaim(ctx context.Context, id domain.ID, releasedAt time.Time, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityPathClaim, id, nil, func() (bool, error) {
		return t.requireChange(ctx, "UPDATE path_claims SET released_at = ? WHERE id = ? AND released_at IS NULL",
			releasedAt.UnixMicro(), id)
	})
}

func (t *ledgerTx) InsertSideEffect(ctx context.Context, d domain.SideEffect, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntitySideEffect, domain.ID(d.OpID), "side_effects", sideEffectColumns, sideEffectValues(d)...)
}

func (t *ledgerTx) UpdateSideEffect(ctx context.Context, expected domain.SideEffectState, d domain.SideEffect, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntitySideEffect, domain.ID(d.OpID), nil, func() (bool, error) {
		return t.replace(ctx, "side_effects", sideEffectColumns, "state = ?", expected, sideEffectValues(d))
	})
}

func (t *ledgerTx) InsertAlert(ctx context.Context, d domain.Alert, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityAlert, d.ID, nil, func() (bool, error) {
		return t.insertWithMembers(ctx, "alerts", alertColumns, alertValues(d), alertMembers, d.ID, d.DossierIDs)
	})
}

func (t *ledgerTx) UpdateAlert(ctx context.Context, expected domain.AlertState, d domain.Alert, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityAlert, d.ID, nil, func() (bool, error) {
		changed, err := t.replace(ctx, "alerts", alertColumns, "state = ?", expected, alertValues(d))
		if err != nil {
			return false, err
		}
		membersChanged, err := t.syncMembers(ctx, alertMembers, d.ID, d.DossierIDs, true)
		return changed || membersChanged, err
	})
}

func (t *ledgerTx) InsertDigest(ctx context.Context, d domain.Digest, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityDigest, d.ID, "digests", digestColumns,
		d.ID, d.Kind, d.Addressee, d.PeriodKey, d.ItemCount, d.Delivered, nullString(d.Unavailable), d.SentAt.UnixMicro())
}

func (t *ledgerTx) UpdateDigestDelivery(ctx context.Context, id domain.ID, delivered bool, reason string, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityDigest, id, nil, func() (bool, error) {
		return t.execChanged(ctx, `UPDATE digests SET delivered = ?, unavailable = ? WHERE id = ? AND delivered = ?`,
			delivered, nullString(reason), id, false)
	})
}

func (t *ledgerTx) InsertWakeTrigger(ctx context.Context, d domain.WakeTrigger, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityWakeTrigger, d.ID, "wake_triggers", wakeTriggerColumns,
		d.ID, d.ShardKey, d.DossierID, d.IntentRev, d.Cause, d.Detail, d.CreatedAt.UnixMicro(),
		d.ConsumedByRunID, unixMicro(d.ConsumedAt))
}

func (t *ledgerTx) ConsumeWakeTriggers(ctx context.Context, triggerIDs []domain.ID, runID domain.ID, consumedAt time.Time, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityRun, runID, nil, func() (bool, error) {
		ids := domain.OrderedIDs(triggerIDs)
		if len(ids) == 0 {
			return false, ErrConflict
		}
		consumedMicros := consumedAt.UnixMicro()
		args := make([]any, 0, len(ids)+2)
		args = append(args, runID, consumedMicros)
		for _, id := range ids {
			args = append(args, id)
		}
		byID := "id IN (" + placeholders(len(ids)) + ")"
		affected, err := execAffected(ctx, t.tx, "UPDATE wake_triggers SET consumed_by_run_id = ?, consumed_at = ?"+
			" WHERE consumed_by_run_id IS NULL AND "+byID, args...)
		if err != nil || affected == int64(len(ids)) {
			return affected == int64(len(ids)), err
		}
		if affected != 0 {
			return false, ErrConflict
		}
		var matched int
		err = t.tx.QueryRowContext(ctx,
			"SELECT count(*) FROM wake_triggers WHERE consumed_by_run_id = ? AND consumed_at = ? AND "+byID,
			args...).Scan(&matched)
		if err == nil && matched != len(ids) {
			err = ErrConflict
		}
		return false, err
	})
}

func (t *ledgerTx) ResolvePendingWakeTriggers(ctx context.Context, dossierID domain.ID, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityDossier, dossierID, nil, func() (bool, error) {
		_, err := t.tx.ExecContext(ctx, "DELETE FROM wake_triggers WHERE dossier_id = ? AND consumed_by_run_id IS NULL", dossierID)
		return true, err // The decision is recorded even if L2 already took every trigger.
	})
}

func (t *ledgerTx) UpsertShardLock(ctx context.Context, expectedEpoch int64, d domain.ShardLock, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityShardLock, domain.ID(d.ShardKey), nil, func() (bool, error) {
		if expectedEpoch < 0 || d.Epoch < expectedEpoch {
			return false, ErrConflict
		}
		values := shardLockValues(d)
		if expectedEpoch == 0 {
			inserted, err := t.execChanged(ctx,
				insertSQL("shard_locks", shardLockColumns, len(values))+" ON CONFLICT(shard_key) DO NOTHING", values...)
			if err != nil || inserted {
				return inserted, err
			}
		}
		return t.replace(ctx, "shard_locks", shardLockColumns, "epoch = ?", expectedEpoch, values)
	})
}

const l3JournalColumns = "member_id, version, content, ready, created_at, created_by, created_by_kind"

func scanL3Journal(row scanner) (domain.L3Journal, error) {
	var d domain.L3Journal
	err := row.Scan(&d.MemberID, &d.Version, &d.Content, &d.Ready, timestampColumn{&d.CreatedAt}, &d.CreatedBy.ID, &d.CreatedBy.Kind)
	return d, err
}

func l3JournalValues(d domain.L3Journal) []any {
	return []any{d.MemberID, d.Version, d.Content, d.Ready, d.CreatedAt.UnixMicro(), d.CreatedBy.ID, d.CreatedBy.Kind}
}

func (r *ledgerReader) LatestL3Journal(ctx context.Context, memberID domain.ID) (domain.L3Journal, error) {
	return readOne(ctx, r.tx, scanL3Journal,
		"SELECT "+l3JournalColumns+" FROM l3_journals WHERE member_id = ? ORDER BY version DESC LIMIT 1", memberID)
}

func (r *ledgerReader) L3Journals(ctx context.Context, memberID domain.ID) ([]domain.L3Journal, error) {
	return readList(ctx, r.tx, scanL3Journal,
		"SELECT "+l3JournalColumns+" FROM l3_journals WHERE member_id = ? ORDER BY version ASC", memberID)
}

func (r *ledgerReader) RecentL3Journals(ctx context.Context, memberID domain.ID, limit int) ([]domain.L3Journal, error) {
	if limit <= 0 {
		return []domain.L3Journal{}, nil
	}
	return readList(ctx, r.tx, scanL3Journal,
		"SELECT "+l3JournalColumns+" FROM l3_journals WHERE member_id = ? ORDER BY version DESC LIMIT ?", memberID, limit)
}

// InsertL3Journal appends the next version of a member's journal artifact (SPEC §7.8,
// requirement 1): versions are append-only per member, like a genome version, never edited in
// place; the caller computes the next version from LatestL3Journal within the same write.
func (t *ledgerTx) InsertL3Journal(ctx context.Context, d domain.L3Journal, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityL3Journal, d.MemberID, nil, func() (bool, error) {
		return t.insertByKey(ctx, "l3_journals", l3JournalColumns, "member_id, version", l3JournalValues(d))
	})
}

func (t *ledgerTx) UpsertHostedL3Lease(ctx context.Context, expectedEpoch int64, d domain.HostedL3Lease, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityHostL3Lease, d.MemberID, nil, func() (bool, error) {
		if expectedEpoch < 0 || d.Epoch < expectedEpoch {
			return false, ErrConflict
		}
		values := hostedL3LeaseValues(d)
		if expectedEpoch == 0 {
			inserted, err := t.execChanged(ctx,
				insertSQL("hosted_l3_leases", hostedL3LeaseColumns, len(values))+" ON CONFLICT(member_id) DO NOTHING", values...)
			if err != nil || inserted {
				return inserted, err
			}
		}
		return t.replace(ctx, "hosted_l3_leases", hostedL3LeaseColumns, "epoch = ?", expectedEpoch, values)
	})
}

func (t *ledgerTx) RenewHostedL3Lease(ctx context.Context, d domain.HostedL3Lease) error {
	_, err := t.requireChange(ctx, "UPDATE hosted_l3_leases SET expires_at = ?, updated_at = ? WHERE member_id = ? AND epoch = ?",
		d.ExpiresAt.UnixMicro(), d.UpdatedAt.UnixMicro(), d.MemberID, d.Epoch)
	return t.poison(err)
}

func (t *ledgerTx) UpsertBudgetPolicy(ctx context.Context, d domain.BudgetPolicy, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityBudget, domain.ID(d.Scope), nil, func() (bool, error) {
		return t.upsert(ctx, "budget_policies", budgetPolicyColumns, budgetPolicyValues(d))
	})
}
