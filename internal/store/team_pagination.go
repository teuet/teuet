package store

import (
	"context"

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

// CountRelayedVerdicts implements Reader (see its doc comment).
func (r *ledgerReader) CountRelayedVerdicts(ctx context.Context, dossierID *domain.ID) (int, error) {
	where, args := relayedVerdictsWhere(dossierID)
	var n int
	err := r.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM verdicts"+where, args...).Scan(&n)
	return n, err
}
