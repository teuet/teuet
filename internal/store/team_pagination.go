package store

import (
	"context"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// LatestOutboxCursor implements Reader (see its doc comment): a single MAX over the outbox's
// primary key, never a scan of the tables it fingerprints.
func (r *ledgerReader) LatestOutboxCursor(ctx context.Context) (int64, error) {
	var cursor int64
	err := r.tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(cursor), 0) FROM outbox").Scan(&cursor)
	return cursor, err
}

func steersWhere(dossierID *domain.ID, dissentOnly bool) (string, []any) {
	var clauses []string
	var args []any
	if dossierID != nil {
		clauses = append(clauses, "dossier_id = ?")
		args = append(args, *dossierID)
	}
	if dissentOnly {
		clauses = append(clauses, "disposition = ?")
		args = append(args, domain.SteerDissent)
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// RecentSteers implements Reader (see its doc comment).
func (r *ledgerReader) RecentSteers(ctx context.Context, dossierID *domain.ID, dissentOnly bool, limit, offset int) ([]domain.Steer, error) {
	where, args := steersWhere(dossierID, dissentOnly)
	args = append(args, limit, offset)
	return readList(ctx, r.tx, scanSteer, "SELECT "+steerColumns+" FROM steers"+where+" ORDER BY created_at DESC, id ASC LIMIT ? OFFSET ?", args...)
}

// CountSteers implements Reader (see its doc comment).
func (r *ledgerReader) CountSteers(ctx context.Context, dossierID *domain.ID, dissentOnly bool) (int, error) {
	where, args := steersWhere(dossierID, dissentOnly)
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

// RecentConflicts implements Reader (see its doc comment).
func (r *ledgerReader) RecentConflicts(ctx context.Context, dossierID *domain.ID, limit, offset int) ([]domain.SteerConflict, error) {
	where, args := "", []any{}
	if dossierID != nil {
		where = " WHERE dossier_id = ?"
		args = append(args, *dossierID)
	}
	args = append(args, limit, offset)
	return readList(ctx, r.tx, scanConflict, "SELECT "+conflictColumns+" FROM steer_conflicts"+where+" ORDER BY opened_at DESC, id ASC LIMIT ? OFFSET ?", args...)
}

// CountConflicts implements Reader (see its doc comment).
func (r *ledgerReader) CountConflicts(ctx context.Context, dossierID *domain.ID) (int, error) {
	where, args := "", []any{}
	if dossierID != nil {
		where = " WHERE dossier_id = ?"
		args = append(args, *dossierID)
	}
	var n int
	err := r.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM steer_conflicts"+where, args...).Scan(&n)
	return n, err
}
