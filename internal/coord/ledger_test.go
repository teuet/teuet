package coord

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
	_ "modernc.org/sqlite"
)

// The test ledger admits fixtures such as missing dependencies while enforcing
// SQLite constraints for runs, wake triggers, and shard locks.
type ledger struct {
	db   *sql.DB
	path string
}

type ledgerTx struct {
	store.Tx
	tx *sql.Tx
}

func openLedger(t *testing.T) *ledger {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.db")
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	dsn.RawQuery = url.Values{"_foreign_keys": {"on"}, "_busy_timeout": {"5000"}}.Encode()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatalf("enable foreign keys: %v", err)
	}
	if _, err := db.Exec(ledgerSchema); err != nil {
		t.Fatalf("create ledger schema: %v", err)
	}
	return &ledger{db: db, path: path}
}

func (l *ledger) transact(ctx context.Context, fn func(*ledgerTx) error) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&ledgerTx{tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

func (l *ledgerTx) putDossier(ctx context.Context, dossier domain.Dossier) error {
	body, err := json.Marshal(dossier)
	if err != nil {
		return err
	}
	_, err = l.tx.ExecContext(ctx, `INSERT INTO dossiers (id, body_json) VALUES (?, ?)
		ON CONFLICT(id) DO UPDATE SET body_json = excluded.body_json`, dossier.ID, string(body))
	return err
}

func (l *ledgerTx) putSteer(ctx context.Context, steer domain.Steer) error {
	body, err := json.Marshal(steer)
	if err != nil {
		return err
	}
	_, err = l.tx.ExecContext(ctx, `INSERT INTO steers (id, dossier_id, created_at, body_json) VALUES (?, ?, ?, ?)`,
		steer.ID, steer.DossierID, steer.CreatedAt.UnixMicro(), string(body))
	return err
}

func (l *ledgerTx) putObjective(ctx context.Context, id domain.ID) error {
	_, err := l.tx.ExecContext(ctx, `INSERT INTO objectives (id) VALUES (?)`, id)
	return err
}

func (l *ledgerTx) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	var body string
	err := l.tx.QueryRowContext(ctx, `SELECT body_json FROM dossiers WHERE id = ?`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Dossier{}, store.ErrNotFound
	}
	if err != nil {
		return domain.Dossier{}, err
	}
	var dossier domain.Dossier
	err = json.Unmarshal([]byte(body), &dossier)
	return dossier, err
}

func (l *ledgerTx) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	rows, err := l.tx.QueryContext(ctx, `SELECT body_json FROM dossiers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Dossier
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var dossier domain.Dossier
		if err := json.Unmarshal([]byte(body), &dossier); err != nil {
			return nil, err
		}
		out = append(out, dossier)
	}
	if out == nil {
		out = []domain.Dossier{}
	}
	return out, rows.Err()
}

func (l *ledgerTx) Run(ctx context.Context, id domain.ID) (domain.Run, error) {
	row := l.tx.QueryRowContext(ctx, `SELECT `+runSelect+` FROM runs WHERE id = ?`, id)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, store.ErrNotFound
	}
	return run, err
}

func (l *ledgerTx) ActiveRuns(ctx context.Context) ([]domain.Run, error) {
	return l.readRuns(ctx, ` WHERE ended_at IS NULL`)
}

func (l *ledgerTx) Runs(ctx context.Context, dossier *domain.ID) ([]domain.Run, error) {
	if dossier != nil {
		return l.readRuns(ctx, ` WHERE dossier_id = ?`, *dossier)
	}
	return l.readRuns(ctx, "")
}

func (l *ledgerTx) readRuns(ctx context.Context, where string, args ...any) ([]domain.Run, error) {
	query := `SELECT ` + runSelect + ` FROM runs` + where + ` ORDER BY id`
	rows, err := l.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuns(rows)
}

func (l *ledgerTx) Steers(ctx context.Context, dossierID domain.ID) ([]domain.Steer, error) {
	rows, err := l.tx.QueryContext(ctx, `SELECT body_json FROM steers WHERE dossier_id = ? ORDER BY created_at, id`, dossierID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Steer{}
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var steer domain.Steer
		if err := json.Unmarshal([]byte(body), &steer); err != nil {
			return nil, err
		}
		out = append(out, steer)
	}
	return out, rows.Err()
}

func (l *ledgerTx) Objectives(ctx context.Context) ([]domain.Objective, error) {
	rows, err := l.tx.QueryContext(ctx, `SELECT id FROM objectives ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Objective{}
	for rows.Next() {
		var id domain.ID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, domain.Objective{ID: id})
	}
	return out, rows.Err()
}

func (l *ledgerTx) WakeTriggers(ctx context.Context, shardKey string, pendingOnly bool) ([]domain.WakeTrigger, error) {
	pending := 0
	if pendingOnly {
		pending = 1
	}
	rows, err := l.tx.QueryContext(ctx, `SELECT id, shard_key, dossier_id, intent_rev, cause, detail, created_at,
		consumed_by_run_id, consumed_at FROM wake_triggers
		WHERE (? = '' OR shard_key = ?) AND (? = 0 OR consumed_at IS NULL)
		ORDER BY created_at, id`, shardKey, shardKey, pending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.WakeTrigger{}
	for rows.Next() {
		var trigger domain.WakeTrigger
		var created int64
		var consumedID sql.NullString
		var consumedAt sql.NullInt64
		if err := rows.Scan(&trigger.ID, &trigger.ShardKey, &trigger.DossierID, &trigger.IntentRev, &trigger.Cause,
			&trigger.Detail, &created, &consumedID, &consumedAt); err != nil {
			return nil, err
		}
		trigger.CreatedAt = time.UnixMicro(created).UTC()
		if consumedID.Valid {
			id := domain.ID(consumedID.String)
			trigger.ConsumedByRunID = &id
		}
		if consumedAt.Valid {
			at := time.UnixMicro(consumedAt.Int64).UTC()
			trigger.ConsumedAt = &at
		}
		out = append(out, trigger)
	}
	return out, rows.Err()
}

func (l *ledgerTx) ShardLock(ctx context.Context, key string) (domain.ShardLock, error) {
	row := l.tx.QueryRowContext(ctx, `SELECT `+lockSelect+` FROM shard_locks WHERE shard_key = ?`, key)
	lock, err := scanLock(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ShardLock{}, store.ErrNotFound
	}
	return lock, err
}

func (l *ledgerTx) ShardLocks(ctx context.Context) ([]domain.ShardLock, error) {
	rows, err := l.tx.QueryContext(ctx, `SELECT `+lockSelect+` FROM shard_locks ORDER BY shard_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ShardLock{}
	for rows.Next() {
		lock, err := scanLock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, lock)
	}
	return out, rows.Err()
}

func (l *ledgerTx) LatestOutboxCursor(ctx context.Context) (int64, error) {
	var cursor int64
	err := l.tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(cursor), 0) FROM outbox").Scan(&cursor)
	return cursor, err
}

func (l *ledgerTx) LatestWakeCursor(ctx context.Context, shard string) (int64, error) {
	var cursor int64
	err := l.tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(o.cursor), 0)
		FROM outbox o JOIN audit_events a ON a.event_id = o.event_id
		JOIN runs r ON r.id = a.entity_id WHERE a.kind = ? AND r.shard_key = ?`,
		domain.EventL2Woken, shard).Scan(&cursor)
	return cursor, err
}

func (l *ledgerTx) Outbox(ctx context.Context, afterCursor int64, limit int) ([]domain.OutboxRow, error) {
	if limit <= 0 {
		return []domain.OutboxRow{}, nil
	}
	rows, err := l.tx.QueryContext(ctx, `SELECT o.cursor, a.event_id, a.kind, a.entity_kind, a.entity_id, a.dossier_id,
		a.dossier_rev, a.actor_id, a.actor_kind, a.at, a.detail_json
		FROM outbox o JOIN audit_events a ON a.event_id = o.event_id
		WHERE o.cursor > ? ORDER BY o.cursor LIMIT ?`, afterCursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.OutboxRow{}
	for rows.Next() {
		row, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (l *ledgerTx) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	rows, err := l.Outbox(ctx, 0, 100000)
	if err != nil {
		return nil, err
	}
	out := []domain.AuditRow{}
	for _, row := range rows {
		event := row.Event
		if filter.DossierID != nil && (event.DossierID == nil || *event.DossierID != *filter.DossierID) {
			continue
		}
		if len(filter.Kinds) > 0 && !kindListed(filter.Kinds, event.Kind) {
			continue
		}
		out = append(out, event)
	}
	return out, nil
}

func (l *ledgerTx) InsertRun(ctx context.Context, run domain.Run, event domain.AuditRow) error {
	if err := insertRun(ctx, l.tx, run); err != nil {
		return err
	}
	return l.writeAudit(ctx, event)
}

func (l *ledgerTx) Artifact(context.Context, domain.Hash) (domain.Artifact, error) {
	return domain.Artifact{}, store.ErrNotFound
}

func (l *ledgerTx) InsertArtifact(ctx context.Context, _ domain.Artifact, event domain.AuditRow) error {
	return l.writeAudit(ctx, event)
}

func (l *ledgerTx) AppendEvent(ctx context.Context, event domain.AuditRow) error {
	return l.writeAudit(ctx, event)
}

func (l *ledgerTx) InsertWakeTrigger(ctx context.Context, trigger domain.WakeTrigger, event domain.AuditRow) error {
	_, err := l.tx.ExecContext(ctx, `INSERT INTO wake_triggers
		(id, shard_key, dossier_id, intent_rev, cause, detail, created_at, consumed_by_run_id, consumed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL, NULL)`,
		trigger.ID, trigger.ShardKey, trigger.DossierID, trigger.IntentRev, trigger.Cause, trigger.Detail, trigger.CreatedAt.UnixMicro())
	if err != nil {
		return err
	}
	return l.writeAudit(ctx, event)
}

func (l *ledgerTx) ConsumeWakeTriggers(ctx context.Context, ids []domain.ID, runID domain.ID, consumedAt time.Time, event domain.AuditRow) error {
	if len(ids) == 0 {
		return store.ErrConflict
	}
	for _, id := range ids {
		res, err := l.tx.ExecContext(ctx, `UPDATE wake_triggers SET consumed_by_run_id = ?, consumed_at = ?
			WHERE id = ? AND consumed_by_run_id IS NULL`, runID, consumedAt.UnixMicro(), id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return store.ErrConflict
		}
	}
	return l.writeAudit(ctx, event)
}

func (l *ledgerTx) ResolvePendingWakeTriggers(ctx context.Context, dossierID domain.ID, event domain.AuditRow) error {
	if _, err := l.tx.ExecContext(ctx, `DELETE FROM wake_triggers WHERE dossier_id = ? AND consumed_by_run_id IS NULL`, dossierID); err != nil {
		return err
	}
	return l.writeAudit(ctx, event)
}

func (l *ledgerTx) UpsertShardLock(ctx context.Context, expectedEpoch int64, lock domain.ShardLock, event domain.AuditRow) error {
	var current int64
	err := l.tx.QueryRowContext(ctx, `SELECT epoch FROM shard_locks WHERE shard_key = ?`, lock.ShardKey).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		if expectedEpoch != 0 {
			return store.ErrConflict
		}
		_, err = l.tx.ExecContext(ctx, `INSERT INTO shard_locks
			(shard_key, epoch, holder_run_id, lease_expires_at, buckets, under_merge_since, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, lockArgs(lock)...)
		if err != nil {
			return err
		}
		return l.writeAudit(ctx, event)
	}
	if err != nil {
		return err
	}
	if current != expectedEpoch {
		return store.ErrConflict
	}
	res, err := l.tx.ExecContext(ctx, `UPDATE shard_locks SET epoch = ?, holder_run_id = ?, lease_expires_at = ?,
		buckets = ?, under_merge_since = ?, updated_at = ? WHERE shard_key = ? AND epoch = ?`,
		lock.Epoch, nullString(idString(lock.HolderRunID)), nullTime(lock.LeaseExpiresAt), lock.Buckets,
		nullTime(lock.UnderMergeSince), lock.UpdatedAt.UnixMicro(), lock.ShardKey, expectedEpoch)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return store.ErrConflict
	}
	return l.writeAudit(ctx, event)
}

func (l *ledgerTx) writeAudit(ctx context.Context, event domain.AuditRow) error {
	if event.EventID == "" || event.Kind == "" || event.EntityKind == "" || event.EntityID == "" || event.Actor.ID == "" || event.Actor.Kind == "" {
		return errors.Join(errors.New("incomplete ledger event"), store.ErrConflict)
	}
	if event.DossierRev != nil {
		return errors.Join(errors.New("protocol event cannot write a dossier revision"), store.ErrConflict)
	}
	detail, err := json.Marshal(event.Detail)
	if err != nil {
		return err
	}
	_, err = l.tx.ExecContext(ctx, `INSERT INTO audit_events
		(event_id, kind, entity_kind, entity_id, dossier_id, dossier_rev, actor_id, actor_kind, at, detail_json)
		VALUES (?, ?, ?, ?, ?, NULL, ?, ?, ?, ?)`,
		event.EventID, event.Kind, event.EntityKind, event.EntityID, nullString(idString(event.DossierID)),
		event.Actor.ID, event.Actor.Kind, event.At.UnixMicro(), string(detail))
	if err != nil {
		return err
	}
	_, err = l.tx.ExecContext(ctx, `INSERT INTO outbox (event_id) VALUES (?)`, event.EventID)
	return err
}

func insertRun(ctx context.Context, tx *sql.Tx, run domain.Run) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO runs (`+runSelect+`) VALUES
		(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID, nullString(idString(run.DossierID)), run.Role, run.Runtime, run.Model, run.ModelTier, run.NodeID, run.LeaseEpoch,
		nullTime(run.LeaseExpiresAt), nullString(run.SessionID), nullString(string(run.PoolID)), nullString(run.ShardKey),
		nullString(run.WorktreePath), nullString(string(run.ReviewerIndependence)), run.RouterStateVer, run.PolicyPackVer,
		run.IntentRev, run.Tokens, run.ReservedCost, run.Cost, run.CostBasis, run.QueuedAt.UnixMicro(), nullTime(run.LeasedAt), nullTime(run.EndedAt),
		run.Outcome, nullString(idString(run.FailoverFrom)), run.Provenance)
	return err
}

const runSelect = `id, dossier_id, role, runtime, model, model_tier, node_id, lease_epoch,
	lease_expires_at, session_id, pool_id, shard_key, worktree_path, reviewer_independence,
	router_state_ver, policy_pack_ver, intent_rev, tokens, reserved_cost, cost, cost_basis,
	queued_at, leased_at, ended_at, outcome, failover_from, provenance`

const lockSelect = `shard_key, epoch, holder_run_id, lease_expires_at, buckets, under_merge_since, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRuns(rows *sql.Rows) ([]domain.Run, error) {
	out := []domain.Run{}
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func scanRun(row rowScanner) (domain.Run, error) {
	var run domain.Run
	var dossier, session, pool, shard, worktree, reviewer, failover sql.NullString
	var model, tier, basis, outcome, provenance sql.NullString
	var lease, leased, ended sql.NullInt64
	var tokens sql.NullInt64
	var cost sql.NullFloat64
	var queued int64
	err := row.Scan(&run.ID, &dossier, &run.Role, &run.Runtime, &model, &tier, &run.NodeID, &run.LeaseEpoch,
		&lease, &session, &pool, &shard, &worktree, &reviewer, &run.RouterStateVer, &run.PolicyPackVer,
		&run.IntentRev, &tokens, &run.ReservedCost, &cost, &basis, &queued, &leased, &ended, &outcome, &failover, &provenance)
	if err != nil {
		return domain.Run{}, err
	}
	run.DossierID = idPtr(dossier)
	run.Model = strPtr(model)
	run.ModelTier = strPtr(tier)
	run.LeaseExpiresAt = timePtr(lease)
	run.SessionID = session.String
	run.PoolID = domain.ID(pool.String)
	run.ShardKey = shard.String
	run.WorktreePath = worktree.String
	run.ReviewerIndependence = domain.ReviewerIndependence(reviewer.String)
	if tokens.Valid {
		run.Tokens = &tokens.Int64
	}
	if cost.Valid {
		run.Cost = &cost.Float64
	}
	if basis.Valid {
		value := domain.Basis(basis.String)
		run.CostBasis = &value
	}
	run.QueuedAt = time.UnixMicro(queued).UTC()
	run.LeasedAt = timePtr(leased)
	run.EndedAt = timePtr(ended)
	if outcome.Valid {
		value := domain.RunOutcome(outcome.String)
		run.Outcome = &value
	}
	run.FailoverFrom = idPtr(failover)
	if provenance.Valid {
		value := domain.RunProvenance(provenance.String)
		run.Provenance = &value
	}
	return run.Classified(), nil
}

func scanLock(row rowScanner) (domain.ShardLock, error) {
	var lock domain.ShardLock
	var holder sql.NullString
	var lease, under sql.NullInt64
	var updated int64
	err := row.Scan(&lock.ShardKey, &lock.Epoch, &holder, &lease, &lock.Buckets, &under, &updated)
	if err != nil {
		return domain.ShardLock{}, err
	}
	lock.HolderRunID = idPtr(holder)
	lock.LeaseExpiresAt = timePtr(lease)
	lock.UnderMergeSince = timePtr(under)
	lock.UpdatedAt = time.UnixMicro(updated).UTC()
	return lock, nil
}

func scanOutbox(row rowScanner) (domain.OutboxRow, error) {
	var out domain.OutboxRow
	var dossier sql.NullString
	var rev sql.NullInt64
	var at int64
	var detail string
	err := row.Scan(&out.Cursor, &out.Event.EventID, &out.Event.Kind, &out.Event.EntityKind, &out.Event.EntityID,
		&dossier, &rev, &out.Event.Actor.ID, &out.Event.Actor.Kind, &at, &detail)
	if err != nil {
		return domain.OutboxRow{}, err
	}
	out.Event.DossierID = idPtr(dossier)
	if rev.Valid {
		value := domain.Revision(rev.Int64)
		out.Event.DossierRev = &value
	}
	out.Event.At = time.UnixMicro(at).UTC()
	if err := json.Unmarshal([]byte(detail), &out.Event.Detail); err != nil {
		return domain.OutboxRow{}, err
	}
	return out, nil
}

func lockArgs(lock domain.ShardLock) []any {
	buckets := lock.Buckets
	if buckets < 1 {
		buckets = 1
	}
	return []any{lock.ShardKey, lock.Epoch, nullString(idString(lock.HolderRunID)), nullTime(lock.LeaseExpiresAt),
		buckets, nullTime(lock.UnderMergeSince), lock.UpdatedAt.UnixMicro()}
}

func idString(id *domain.ID) string {
	if id == nil {
		return ""
	}
	return string(*id)
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UnixMicro()
}

func idPtr(value sql.NullString) *domain.ID {
	if !value.Valid || value.String == "" {
		return nil
	}
	id := domain.ID(value.String)
	return &id
}

func strPtr(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	text := value.String
	return &text
}

func timePtr(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	at := time.UnixMicro(value.Int64).UTC()
	return &at
}

func kindListed(kinds []domain.EventKind, kind domain.EventKind) bool {
	for _, item := range kinds {
		if item == kind {
			return true
		}
	}
	return false
}

var _ store.Tx = (*ledgerTx)(nil)

const ledgerSchema = `
CREATE TABLE dossiers (
    id TEXT PRIMARY KEY,
    body_json TEXT NOT NULL
) STRICT;

CREATE TABLE runs (
    id TEXT PRIMARY KEY,
    dossier_id TEXT REFERENCES dossiers(id),
    role TEXT NOT NULL CHECK (role IN ('worker', 'reviewer', 'coordinator', 'auditor', 'proposer', 'verifier', 'merge')),
    runtime TEXT NOT NULL,
    model TEXT,
    model_tier TEXT,
    node_id TEXT NOT NULL,
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch >= 0),
    lease_expires_at INTEGER,
    session_id TEXT,
    pool_id TEXT,
    shard_key TEXT,
    worktree_path TEXT,
    reviewer_independence TEXT CHECK (reviewer_independence IN ('cross_vendor', 'session_only')),
    router_state_ver TEXT NOT NULL,
    policy_pack_ver TEXT NOT NULL,
    intent_rev INTEGER NOT NULL CHECK (intent_rev >= 0),
    tokens INTEGER CHECK (tokens >= 0),
    reserved_cost REAL NOT NULL CHECK (reserved_cost >= 0),
    cost REAL CHECK (cost >= 0),
    cost_basis TEXT CHECK (cost_basis IN ('measured', 'estimated')),
    queued_at INTEGER NOT NULL,
    leased_at INTEGER,
    ended_at INTEGER CHECK (ended_at >= queued_at),
    outcome TEXT CHECK (outcome IN ('succeeded', 'failed', 'cancelled', 'lease_lost', 'outcome_unknown')),
    failover_from TEXT REFERENCES runs(id),
    provenance TEXT CHECK (provenance IN ('audit', 'steer', 'rework', 'scheduled')),
    CHECK (lease_epoch > 0 OR node_id = ''),
    CHECK (lease_epoch = 0 OR length(node_id) > 0 OR outcome IS NOT NULL),
    CHECK (lease_expires_at IS NULL OR lease_epoch > 0),
    CHECK ((outcome IS NULL) = (ended_at IS NULL)),
    CHECK ((cost IS NULL) = (cost_basis IS NULL)),
    CHECK (role NOT IN ('verifier', 'merge') OR model IS NULL),
    CHECK (dossier_id IS NOT NULL OR role IN ('coordinator', 'auditor', 'proposer', 'merge')),
    CHECK (dossier_id IS NULL OR intent_rev > 0)
) STRICT;

CREATE TABLE wake_triggers (
    id TEXT PRIMARY KEY,
    shard_key TEXT NOT NULL CHECK (length(shard_key) > 0),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    cause TEXT NOT NULL CHECK (cause IN (
        'acceptance_failure', 'inconclusive', 'coordination', 'review_block', 'l3_request',
        'worker_stopped', 'run_silent', 'merge_conflict', 'post_merge_failure', 'upstream_changed'
    )),
    detail TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    consumed_by_run_id TEXT REFERENCES runs(id),
    consumed_at INTEGER CHECK (consumed_at >= created_at),
    CHECK ((consumed_by_run_id IS NULL) = (consumed_at IS NULL))
) STRICT;

CREATE TABLE shard_locks (
    shard_key TEXT PRIMARY KEY CHECK (length(shard_key) > 0),
    epoch INTEGER NOT NULL CHECK (epoch >= 0),
    holder_run_id TEXT REFERENCES runs(id),
    lease_expires_at INTEGER,
    buckets INTEGER NOT NULL DEFAULT 1 CHECK (buckets >= 1),
    under_merge_since INTEGER,
    updated_at INTEGER NOT NULL,
    CHECK ((holder_run_id IS NULL) = (lease_expires_at IS NULL))
) STRICT;

CREATE TABLE steers (
    id TEXT PRIMARY KEY,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    created_at INTEGER NOT NULL,
    body_json TEXT NOT NULL
) STRICT;

CREATE TABLE objectives (
    id TEXT PRIMARY KEY
) STRICT;

CREATE TABLE audit_events (
    event_id TEXT PRIMARY KEY REFERENCES outbox(event_id) DEFERRABLE INITIALLY DEFERRED,
    kind TEXT NOT NULL,
    entity_kind TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    dossier_id TEXT REFERENCES dossiers(id),
    dossier_rev INTEGER CHECK (dossier_rev > 0),
    actor_id TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    at INTEGER NOT NULL,
    detail_json TEXT NOT NULL CHECK (json_valid(detail_json) AND json_type(detail_json) = 'object'),
    CHECK (dossier_rev IS NULL OR dossier_id IS NOT NULL)
) STRICT;

CREATE TABLE outbox (
    cursor INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL UNIQUE REFERENCES audit_events(event_id)
) STRICT;
`

func TestSQLiteLedgerFile(t *testing.T) {
	db := openLedger(t)
	info, err := os.Stat(db.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() || info.Size() == 0 {
		t.Fatalf("ledger file = %+v", info)
	}
	file, err := os.Open(db.path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	header := make([]byte, 15)
	if _, err := file.Read(header); err != nil {
		t.Fatal(err)
	}
	if string(header) != "SQLite format 3" {
		t.Fatalf("header = %q", header)
	}
	err = db.transact(t.Context(), func(tx *ledgerTx) error {
		if err := tx.putDossier(t.Context(), testDossier("d1", "kr-1")); err != nil {
			return err
		}
		_, err := tx.tx.ExecContext(t.Context(), `INSERT INTO wake_triggers
			(id, shard_key, dossier_id, intent_rev, cause, detail, created_at) VALUES ('t1', 'KR:kr-1', 'd1', 1, 'nope', '', 1)`)
		return err
	})
	if err == nil {
		t.Fatal("invalid wake cause was stored")
	}
	err = db.transact(t.Context(), func(tx *ledgerTx) error {
		_, err := tx.tx.ExecContext(t.Context(), `INSERT INTO shard_locks
			(shard_key, epoch, holder_run_id, lease_expires_at, buckets, updated_at)
			VALUES ('KR:kr-1', 0, NULL, 1, 1, 1)`)
		return err
	})
	if err == nil {
		t.Fatal("shard lock accepted a lease without a holder")
	}
}

// The harness keeps no goal rows: every key result and objective reads as open.
func (l *ledgerTx) KeyResult(context.Context, domain.ID) (domain.KeyResult, error) {
	return domain.KeyResult{}, store.ErrNotFound
}

func (l *ledgerTx) Objective(context.Context, domain.ID) (domain.Objective, error) {
	return domain.Objective{}, store.ErrNotFound
}
