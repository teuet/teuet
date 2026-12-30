package store

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// LatestOutboxCursor implements Reader (see its doc comment): a single MAX over the outbox's
// primary key, never a scan of the tables it fingerprints.
func (r *ledgerReader) LatestOutboxCursor(ctx context.Context) (int64, error) {
	var cursor int64
	err := r.tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(cursor), 0) FROM outbox").Scan(&cursor)
	return cursor, err
}

func steersWhere(dossierID *domain.ID) (string, []any) {
	if dossierID == nil {
		return "", nil
	}
	return " WHERE dossier_id = ?", []any{*dossierID}
}

// RecentSteers implements Reader (see its doc comment).
func (r *ledgerReader) RecentSteers(ctx context.Context, dossierID *domain.ID, limit, offset int) ([]domain.Steer, error) {
	where, args := steersWhere(dossierID)
	args = append(args, limit, offset)
	return readList(ctx, r.tx, scanSteer, "SELECT "+steerColumns+" FROM steers"+where+" ORDER BY created_at DESC, id ASC LIMIT ? OFFSET ?", args...)
}

// CountSteers implements Reader (see its doc comment).
func (r *ledgerReader) CountSteers(ctx context.Context, dossierID *domain.ID) (int, error) {
	where, args := steersWhere(dossierID)
	var n int
	err := r.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM steers"+where, args...).Scan(&n)
	return n, err
}

func relayedVerdictsWhere(dossierID *domain.ID) (string, []any) {
	clause := "provenance IN (?, ?)"
	args := []any{domain.VerdictHumanRelayed, domain.VerdictL3Delegated}
	if dossierID != nil {
		clause += " AND dossier_id = ?"
		args = append(args, *dossierID)
	}
	return " WHERE " + clause, args
}

// RecentRelayedVerdicts implements Reader (see its doc comment).
func (r *ledgerReader) RecentRelayedVerdicts(ctx context.Context, dossierID *domain.ID, limit, offset int) ([]domain.Verdict, error) {
	where, args := relayedVerdictsWhere(dossierID)
	args = append(args, limit, offset)
	return readList(ctx, r.tx, scanVerdict, "SELECT "+verdictColumns+" FROM verdicts"+where+" ORDER BY created_at DESC, id ASC LIMIT ? OFFSET ?", args...)
}

// RelayedVerdictsSince implements Reader (see its doc comment).
func (r *ledgerReader) RelayedVerdictsSince(ctx context.Context, since time.Time, except []domain.ID) ([]domain.Verdict, error) {
	where, args := relayedVerdictsWhere(nil)
	args = append(args, auditBound(since), jsonArray(except))
	return readList(ctx, r.tx, scanVerdict, "SELECT "+verdictColumns+" FROM verdicts"+where+
		" AND created_at >= ? AND id NOT IN ("+jsonIDs+") ORDER BY created_at DESC, id ASC", args...)
}

// CountRelayedVerdicts implements Reader (see its doc comment).
func (r *ledgerReader) CountRelayedVerdicts(ctx context.Context, dossierID *domain.ID) (int, error) {
	where, args := relayedVerdictsWhere(dossierID)
	var n int
	err := r.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM verdicts"+where, args...).Scan(&n)
	return n, err
}

const latestWakeCursorSQL = `SELECT COALESCE((
	SELECT cursor FROM outbox WHERE wake_shard = ? ORDER BY cursor DESC LIMIT 1
), 0)`

func (r *ledgerReader) LatestWakeCursor(ctx context.Context, shard string) (int64, error) {
	var cursor int64
	err := r.tx.QueryRowContext(ctx, latestWakeCursorSQL, shard).Scan(&cursor)
	return cursor, err
}

// OutboxRetentionCursor finds the first recent event. Event times can go
// backward, so later cursors stay deliverable even when individually older.
func (r *ledgerReader) OutboxRetentionCursor(ctx context.Context, horizon time.Time) (int64, error) {
	var cursor int64
	err := r.tx.QueryRowContext(ctx, `SELECT COALESCE(min(cursor), 0) FROM outbox
		JOIN audit_events USING (event_id) WHERE at >= ?`, horizon.UnixMicro()).Scan(&cursor)
	return cursor, err
}

// PruneOutbox finds the boundary without holding the writer, then deletes only
// its prefix. Any newly committed events follow the boundary.
func PruneOutbox(ctx context.Context, db Store, horizon time.Time) error {
	var cursor int64
	err := db.View(ctx, func(r Reader) error {
		var err error
		cursor, err = r.OutboxRetentionCursor(ctx, horizon)
		return err
	})
	if err != nil || cursor == 0 {
		return err
	}
	return db.Update(ctx, func(tx Tx) error { return tx.PruneOutboxBefore(ctx, cursor) })
}
