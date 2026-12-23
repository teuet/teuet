package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type ledgerTx struct {
	ledgerReader
	failed   error
	appended bool
}

func nonNilSlice[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func jsonArray[T any](items []T) jsonColumn {
	return jsonColumn{value: nonNilSlice(items)}
}

func unixMicro(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UnixMicro()
}

func nullString(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}

func placeholders(count int) string {
	return strings.Repeat("?, ", count-1) + "?"
}

func (t *ledgerTx) poison(err error) error {
	if t.failed == nil {
		t.failed = constraintError(err)
	}
	return t.failed
}

func (t *ledgerTx) change(ctx context.Context, event domain.AuditRow, kind domain.EntityKind, id domain.ID,
	rev *domain.Revision, mutation func() (bool, error)) error {
	if t.failed != nil {
		return t.failed
	}
	if event.EntityKind != kind || event.EntityID != id || !sameRevision(event.DossierRev, rev) {
		return t.poison(fmt.Errorf("audit event does not match %s %q: %w", kind, id, ErrConflict))
	}
	if rev != nil && (event.DossierID == nil || *event.DossierID != id) {
		return t.poison(fmt.Errorf("audit event does not name its dossier: %w", ErrConflict))
	}

	changed, err := mutation()
	if err != nil {
		return t.poison(fmt.Errorf("write %s %q: %w", kind, id, err))
	}
	if !changed {
		return t.poison(t.checkEventReplay(ctx, event))
	}
	inserted, err := t.appendPair(ctx, event)
	if err != nil {
		return t.poison(err)
	}
	if !inserted {
		return t.poison(fmt.Errorf("audit event %q already records a mutation: %w", event.EventID, ErrConflict))
	}
	return nil
}

func sameRevision(a, b *domain.Revision) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func execAffected(ctx context.Context, tx ledgerSQL, query string, args ...any) (int64, error) {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (t *ledgerTx) execChanged(ctx context.Context, query string, args ...any) (bool, error) {
	count, err := execAffected(ctx, t.tx, query, args...)
	return count != 0, err
}

func insertSQL(table, columns string, count int) string {
	return "INSERT INTO " + table + " (" + columns + ") VALUES (" + placeholders(count) + ")"
}

func (t *ledgerTx) insert(ctx context.Context, table, columns string, values ...any) (bool, error) {
	key, _, _ := strings.Cut(columns, ",")
	return t.insertByKey(ctx, table, columns, key, values)
}

// insertByKey compares all persisted values on a primary key replay. Secondary unique
// keys still reject a different record. The key columns lead the persisted values.
func (t *ledgerTx) insertByKey(ctx context.Context, table, columns, key string, values []any) (bool, error) {
	inserted, err := t.execChanged(ctx, insertSQL(table, columns, len(values))+" ON CONFLICT DO NOTHING", values...)
	if err != nil || inserted {
		return inserted, err
	}
	return false, requireRowMatch(t.matchRecord(ctx, table, columns, key, values))
}

func (t *ledgerTx) matchRecord(ctx context.Context, table, columns, key string, values []any) *sql.Row {
	keyValues := values[:strings.Count(key, ",")+1]
	return t.tx.QueryRowContext(ctx, "SELECT ("+columns+") IS NOT DISTINCT FROM ("+placeholders(len(values))+") FROM "+
		table+" WHERE ("+key+") = ("+placeholders(len(keyValues))+")", append(slices.Clone(values), keyValues...)...)
}

func (t *ledgerTx) insertRecord(ctx context.Context, event domain.AuditRow, kind domain.EntityKind, id domain.ID,
	table, columns string, values ...any) error {
	return t.change(ctx, event, kind, id, nil, func() (bool, error) {
		return t.insert(ctx, table, columns, values...)
	})
}

func (t *ledgerTx) requireChange(ctx context.Context, query string, args ...any) (bool, error) {
	changed, err := t.execChanged(ctx, query, args...)
	if err == nil && !changed {
		return false, ErrConflict
	}
	return changed, err
}

// replace updates a full record using its first column as the key and an explicit CAS predicate.
func (t *ledgerTx) replace(ctx context.Context, table, columns, guard string, expected any, values []any) (bool, error) {
	key, fields, _ := strings.Cut(columns, ", ")
	params := placeholders(len(values) - 1)
	match := "(" + fields + ") IS NOT DISTINCT FROM (" + params + ")"
	where := " WHERE " + key + " = ? AND " + guard
	args := append(slices.Clone(values[1:]), values[0], expected)
	changed, err := t.execChanged(ctx, "UPDATE "+table+" SET ("+fields+") = ("+params+")"+where+
		" AND NOT ("+match+")", append(slices.Clone(args), values[1:]...)...)
	if err != nil || changed {
		return changed, err
	}
	return false, requireRowMatch(t.tx.QueryRowContext(ctx, "SELECT "+match+" FROM "+table+where, args...))
}

func requireRowMatch(row *sql.Row) error {
	var identical bool
	err := row.Scan(&identical)
	if err == sql.ErrNoRows || err == nil && !identical {
		return ErrConflict
	}
	return err
}

func auditValues(e domain.AuditRow) []any {
	return []any{e.EventID, e.Kind, e.EntityKind, e.EntityID, e.DossierID, e.DossierRev,
		e.Actor.ID, e.Actor.Kind, e.At.UnixMicro(), jsonColumn{value: e.Detail}}
}

func (t *ledgerTx) checkEventReplay(ctx context.Context, e domain.AuditRow) error {
	var identical bool
	err := t.matchRecord(ctx, "audit_events", auditColumns, "event_id", auditValues(e)).Scan(&identical)
	if err == sql.ErrNoRows {
		return nil
	}
	if err == nil && !identical {
		err = fmt.Errorf("audit event %q already has different contents: %w", e.EventID, ErrConflict)
	}
	return err
}

func (t *ledgerTx) appendPair(ctx context.Context, e domain.AuditRow) (bool, error) {
	if e.EventID == "" || e.Kind == "" || e.EntityKind == "" || e.EntityID == "" || e.Actor.ID == "" {
		return false, fmt.Errorf("incomplete ledger event: %w", ErrConflict)
	}
	inserted, err := t.insert(ctx, "audit_events", auditColumns, auditValues(e)...)
	if err != nil {
		return false, fmt.Errorf("insert audit event %q: %w", e.EventID, err)
	}
	if !inserted {
		return false, nil
	}
	columns, outbox := "event_id", []any{e.EventID}
	if t.tx.dialect == postgresDialect {
		columns = "event_id, event_at, rev_dossier_id, rev_dossier_rev"
		outbox = append(outbox, e.At.UnixMicro(), e.DossierID, e.DossierRev)
	}
	if _, err := t.tx.ExecContext(ctx, insertSQL("outbox", columns, len(outbox)), outbox...); err != nil {
		return false, fmt.Errorf("insert outbox event %q: %w", e.EventID, err)
	}
	t.appended = true
	return true, nil
}

func (t *ledgerTx) AppendEvent(ctx context.Context, e domain.AuditRow) error {
	if t.failed != nil {
		return t.failed
	}
	if e.DossierRev != nil {
		return t.poison(fmt.Errorf("protocol event cannot write a dossier revision: %w", ErrConflict))
	}
	_, err := t.appendPair(ctx, e)
	return t.poison(err)
}

func (t *ledgerTx) PruneOutbox(ctx context.Context, horizon time.Time) error {
	if t.failed != nil || t.tx.dialect == postgresDialect {
		return t.failed
	}
	// Event times need not grow with the cursor after a clock correction, so only the
	// prefix before the first recent event goes and retained rows stay contiguous.
	_, err := t.tx.ExecContext(ctx, `DELETE FROM outbox WHERE cursor < (SELECT min(cursor) FROM outbox
		JOIN audit_events USING (event_id) WHERE at >= ?)`, horizon.UnixMicro())
	return t.poison(err)
}

func (t *ledgerTx) InsertObjective(ctx context.Context, d domain.Objective, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityObjective, d.ID, "objectives", objectiveColumns,
		d.ID, d.Title, d.Priority, d.Emergency, d.CreatedBy.ID, d.CreatedBy.Kind, d.CreatedAt.UnixMicro(), d.Ordinal, d.Handle.Handle, nullString(d.Alias), d.Closed, nullString(string(d.Owner)), nullString(d.DueOn))
}

func (t *ledgerTx) SetObjectivePriority(ctx context.Context, id domain.ID, priority int, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityObjective, id, nil, func() (bool, error) {
		changed, err := t.execChanged(ctx, "UPDATE objectives SET priority = ? WHERE id = ? AND priority <> ?", priority, id, priority)
		if err != nil || changed {
			return changed, err
		}
		_, err = t.Objective(ctx, id)
		return false, err
	})
}

func (t *ledgerTx) SetObjectiveEmergency(ctx context.Context, id domain.ID, emergency bool, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityObjective, id, nil, func() (bool, error) {
		changed, err := t.execChanged(ctx, "UPDATE objectives SET emergency = ? WHERE id = ? AND emergency <> ?", emergency, id, emergency)
		if err != nil || changed {
			return changed, err
		}
		_, err = t.Objective(ctx, id)
		return false, err
	})
}

func (t *ledgerTx) InsertKeyResult(ctx context.Context, d domain.KeyResult, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityKeyResult, d.ID, "key_results", keyResultColumns,
		d.ID, d.ObjectiveID, d.Title, d.Paused, d.CreatedBy.ID, d.CreatedBy.Kind, d.CreatedAt.UnixMicro(), d.Ordinal, d.Handle.Handle, nullString(d.Alias), d.Closed, unixMicro(d.ClosedAt), nullString(string(d.Owner)), nullString(d.DueOn), nullString(d.TargetValue), nullString(d.CurrentValue))
}

// NextOrdinal returns the next ordinal under parent: objectives are numbered among all objectives
// (parent is ignored), key results within their objective, dossiers within their key result. It
// exceeds every live ordinal and every former handle's, so a handle is never reissued after a move.
func (t *ledgerTx) NextOrdinal(ctx context.Context, kind domain.EntityKind, parent domain.ID) (int, error) {
	if kind == domain.EntityObjective {
		var n int
		err := t.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM objectives").Scan(&n)
		return n + 1, err
	}
	live := "SELECT MAX(ordinal) AS m FROM dossiers WHERE kr_id = ?"
	if kind == domain.EntityKeyResult {
		live = "SELECT MAX(ordinal) AS m FROM key_results WHERE objective_id = ?"
	}
	var max int
	err := t.tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(m), 0) FROM ("+live+" UNION ALL SELECT MAX(ordinal) AS m FROM former_handles WHERE kind = ? AND parent_id = ?) AS ordinals",
		parent, kind, parent).Scan(&max)
	return max + 1, err
}

func (t *ledgerTx) SetObjective(ctx context.Context, o domain.Objective, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityObjective, o.ID, nil, func() (bool, error) {
		old, err := t.Objective(ctx, o.ID)
		if err != nil {
			return false, err
		}
		if old.Title == o.Title && old.Closed == o.Closed && old.Handle.Handle == o.Handle.Handle && old.Owner == o.Owner && old.DueOn == o.DueOn {
			return false, nil
		}
		if old.Handle.Handle != o.Handle.Handle {
			if err := t.renumberObjectiveHandle(ctx, old, o.Handle.Handle); err != nil {
				return false, err
			}
		}
		return t.execChanged(ctx, "UPDATE objectives SET title = ?, closed = ?, handle = ?, owner = ?, due_on = ? WHERE id = ?", o.Title, o.Closed, o.Handle.Handle, nullString(string(o.Owner)), nullString(o.DueOn), o.ID)
	})
}

// renumberObjectiveHandle rehomes every live Key Result and dossier handle under o to the new
// Objective handle, and keeps every replaced handle (objective, its Key Results, their dossiers)
// resolving as a former handle whose ordinal stays taken (SPEC §2.6).
func (t *ledgerTx) renumberObjectiveHandle(ctx context.Context, old domain.Objective, newHandle string) error {
	if err := t.RememberHandle(ctx, domain.FormerHandle{Handle: old.Handle.Handle, Kind: domain.EntityObjective, ID: old.ID, Ordinal: old.Ordinal}); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(ctx, `INSERT INTO former_handles (handle, kind, entity_id, parent_id, ordinal)
		SELECT handle, CAST(? AS TEXT), id, objective_id, ordinal FROM key_results WHERE objective_id = ? ON CONFLICT DO NOTHING`,
		domain.EntityKeyResult, old.ID); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(ctx, `INSERT INTO former_handles (handle, kind, entity_id, parent_id, ordinal)
		SELECT d.handle, CAST(? AS TEXT), d.id, d.kr_id, d.ordinal FROM dossiers d JOIN key_results k ON k.id = d.kr_id
		WHERE k.objective_id = ? ON CONFLICT DO NOTHING`, domain.EntityDossier, old.ID); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(ctx, "UPDATE key_results SET handle = CAST(? AS TEXT) || '.KR' || CAST(ordinal AS TEXT) WHERE objective_id = ?",
		newHandle, old.ID); err != nil {
		return err
	}
	_, err := t.tx.ExecContext(ctx, `UPDATE dossiers SET handle = (SELECT k.handle FROM key_results k WHERE k.id = dossiers.kr_id) || '.W' || CAST(dossiers.ordinal AS TEXT)
		WHERE kr_id IN (SELECT id FROM key_results WHERE objective_id = ?)`, old.ID)
	return err
}

func (t *ledgerTx) SetKeyResult(ctx context.Context, kr domain.KeyResult, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityKeyResult, kr.ID, nil, func() (bool, error) {
		old, err := t.KeyResult(ctx, kr.ID)
		if err != nil {
			return false, err
		}
		if old.Title == kr.Title && old.Closed == kr.Closed && equalTimePtr(old.ClosedAt, kr.ClosedAt) &&
			old.ObjectiveID == kr.ObjectiveID && old.Handle.Handle == kr.Handle.Handle &&
			old.Owner == kr.Owner && old.DueOn == kr.DueOn && old.TargetValue == kr.TargetValue && old.CurrentValue == kr.CurrentValue {
			return false, nil
		}
		if old.Handle.Handle != kr.Handle.Handle {
			if err := t.RememberHandle(ctx, domain.FormerHandle{Handle: old.Handle.Handle, Kind: domain.EntityKeyResult,
				ID: kr.ID, ParentID: old.ObjectiveID, Ordinal: old.Ordinal}); err != nil {
				return false, err
			}
			if _, err := t.tx.ExecContext(ctx, `INSERT INTO former_handles (handle, kind, entity_id, parent_id, ordinal)
				SELECT handle, CAST(? AS TEXT), id, kr_id, ordinal FROM dossiers WHERE kr_id = ? ON CONFLICT DO NOTHING`, domain.EntityDossier, kr.ID); err != nil {
				return false, err
			}
			if _, err := t.tx.ExecContext(ctx, "UPDATE dossiers SET handle = CAST(? AS TEXT) || '.W' || CAST(ordinal AS TEXT) WHERE kr_id = ?", kr.Handle.Handle, kr.ID); err != nil {
				return false, err
			}
		}
		return t.execChanged(ctx, "UPDATE key_results SET title = ?, closed = ?, closed_at = ?, objective_id = ?, ordinal = ?, handle = ?, owner = ?, due_on = ?, target_value = ?, current_value = ? WHERE id = ?",
			kr.Title, kr.Closed, unixMicro(kr.ClosedAt), kr.ObjectiveID, kr.Ordinal, kr.Handle.Handle, nullString(string(kr.Owner)), nullString(kr.DueOn), nullString(kr.TargetValue), nullString(kr.CurrentValue), kr.ID)
	})
}

// DeleteKeyResult removes a closed Key Result `teuet okr prune` found no dossier has ever
// referenced (SPEC §2.6); the Key Result must still exist for the event to land (K3).
func (t *ledgerTx) DeleteKeyResult(ctx context.Context, id domain.ID, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityKeyResult, id, nil, func() (bool, error) {
		return t.execChanged(ctx, "DELETE FROM key_results WHERE id = ?", id)
	})
}

// DeleteObjective removes a closed Objective `teuet okr prune` found no dossier has ever
// referenced (SPEC §2.6). Its Key Results must already be gone (deleted in the same transaction,
// before this call) or the foreign key rejects it.
func (t *ledgerTx) DeleteObjective(ctx context.Context, id domain.ID, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityObjective, id, nil, func() (bool, error) {
		return t.execChanged(ctx, "DELETE FROM objectives WHERE id = ?", id)
	})
}

// dossierOwnedTables lists every table whose rows exist only because of one dossier, in an order
// safe to delete in: each only ever points at tables later in the list (or at artifacts/pools/
// repositories, which `teuet okr prune` never touches), so by the time a later statement runs,
// nothing earlier in the list can still be pointing the other way.
var dossierOwnedTables = []string{
	"steer_conflicts", "steers", "path_claims", "side_effects", "shadow_observations",
	"probe_results", "artifact_links", "wake_triggers", "audit_findings", "blind_samples",
	"eval_cases", "experiment_assignments", "dossier_dependencies", "alert_dossiers",
}

// DeleteDossier removes a cancelled dossier `teuet okr prune` found nothing open points at (SPEC
// §2.6), together with every row across the ledger that exists only because of it. A closed Ask
// that named only this dossier is removed too (deleteOrphanedAsks); one that also names a
// surviving dossier just loses this one membership. Its runs go last, since several of the tables
// above point at them. Audit history is untouched (K3, SPEC §11.2): audit_events keeps every row
// it ever wrote for this dossier — the foreign key that would otherwise block the delete was
// dropped by migration, not the data.
func (t *ledgerTx) DeleteDossier(ctx context.Context, id domain.ID, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityDossier, id, nil, func() (bool, error) {
		for _, table := range dossierOwnedTables {
			if _, err := t.tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE dossier_id = ?", id); err != nil {
				return false, err
			}
		}
		if err := t.deleteOrphanedAsks(ctx, id); err != nil {
			return false, err
		}
		if _, err := t.tx.ExecContext(ctx, "DELETE FROM verdicts WHERE dossier_id = ?", id); err != nil {
			return false, err
		}
		if _, err := t.tx.ExecContext(ctx,
			"UPDATE observations SET auto_linked_dossier_id = NULL WHERE auto_linked_dossier_id = ?", id); err != nil {
			return false, err
		}
		// A dossier that still holds an unresolved claim has open work, which already blocks
		// pruning; a resolved claim just loses the dossier it once named, the same way a closed
		// claim can already expire without one.
		if _, err := t.tx.ExecContext(ctx,
			`UPDATE unclaimed_work SET state = 'expired', claimed_dossier_id = NULL, resolved_at = coalesce(resolved_at, ?)
				WHERE claimed_dossier_id = ?`, e.At.UnixMicro(), id); err != nil {
			return false, err
		}
		if _, err := t.tx.ExecContext(ctx, "DELETE FROM runs WHERE dossier_id = ?", id); err != nil {
			return false, err
		}
		return t.execChanged(ctx, "DELETE FROM dossiers WHERE id = ?", id)
	})
}

// deleteOrphanedAsks drops this dossier's membership in every Ask that named it, then removes any
// Ask left naming no dossier at all, since an Ask naming nothing can never be shown or answered.
// `teuet okr prune` only reaches a dossier once no open Ask points at it (SPEC §2.6), so every Ask
// touched here is already closed.
func (t *ledgerTx) deleteOrphanedAsks(ctx context.Context, id domain.ID) error {
	rows, err := t.tx.QueryContext(ctx, "SELECT ask_id FROM ask_dossiers WHERE dossier_id = ?", id)
	if err != nil {
		return err
	}
	var askIDs []domain.ID
	for rows.Next() {
		var askID domain.ID
		if err := rows.Scan(&askID); err != nil {
			rows.Close()
			return err
		}
		askIDs = append(askIDs, askID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(ctx, "DELETE FROM ask_dossiers WHERE dossier_id = ?", id); err != nil {
		return err
	}
	for _, askID := range askIDs {
		var remaining int
		if err := t.tx.QueryRowContext(ctx, "SELECT count(*) FROM ask_dossiers WHERE ask_id = ?", askID).Scan(&remaining); err != nil {
			return err
		}
		if remaining == 0 {
			if _, err := t.tx.ExecContext(ctx, "DELETE FROM asks WHERE id = ?", askID); err != nil {
				return err
			}
		}
	}
	return nil
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func (t *ledgerTx) RememberHandle(ctx context.Context, h domain.FormerHandle) error {
	if t.failed != nil {
		return t.failed
	}
	_, err := t.tx.ExecContext(ctx, `INSERT INTO former_handles (handle, kind, entity_id, parent_id, ordinal)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, h.Handle, h.Kind, h.ID, h.ParentID, h.Ordinal)
	return t.poison(err)
}

// SetAlias sets or clears (alias == "") the optional alias of an Objective, Key Result, or Dossier.
// A dossier alias change does not bump its revision.
func (t *ledgerTx) SetAlias(ctx context.Context, kind domain.EntityKind, id domain.ID, alias string, e domain.AuditRow) error {
	table := map[domain.EntityKind]string{domain.EntityObjective: "objectives", domain.EntityKeyResult: "key_results", domain.EntityDossier: "dossiers"}[kind]
	return t.change(ctx, e, kind, id, nil, func() (bool, error) {
		return t.execChanged(ctx, "UPDATE "+table+" SET alias = ? WHERE id = ? AND alias IS NOT ?", nullString(alias), id, nullString(alias))
	})
}

func dossierValues(d domain.Dossier) []any {
	var parkKind, parkText, reactivate, deliveryHash, deliveryRev, delivered any
	if d.ParkReason != nil {
		parkKind, parkText, reactivate = d.ParkReason.Kind, d.ParkReason.Text, unixMicro(d.ParkReason.ReactivateWhen)
	}
	if d.Delivery != nil {
		deliveryHash, deliveryRev, delivered = d.Delivery.ArtifactSHA256, d.Delivery.IntentRev, d.Delivery.DeliveredAt.UnixMicro()
	}
	targets := slices.Clone(d.RepoTargets)
	for i := range targets {
		targets[i].PathsHint = nonNilSlice(targets[i].PathsHint)
	}
	attempts := slices.Clone(d.Attempts)
	for i := range attempts {
		attempt := &attempts[i]
		attempt.RunIDs = nonNilSlice(attempt.RunIDs)
		attempt.ArtifactHashes = nonNilSlice(attempt.ArtifactHashes)
		attempt.Verification.EvidenceRefs = nonNilSlice(attempt.Verification.EvidenceRefs)
	}

	return []any{d.ID, d.KRID, d.Owner, d.Rev, d.Intent.Rev, d.Intent.Goal, d.Intent.Title, jsonArray(d.Intent.Acceptance), d.Intent.SHA256,
		"standard", d.ComplexityTier, nullString(d.TaskType), jsonArray(d.Tags), jsonArray(targets), d.State, d.WaitingOn, jsonArray(attempts), d.ReworkCount,
		d.PolicyPackVer, d.Budget.TokensCap, d.Budget.CostCap, d.Budget.WallCap,
		d.MinModelTier, jsonColumn{value: d.RequiredCapabilities, nullable: true},
		parkKind, parkText, reactivate,
		d.Approach, d.Priority, deliveryHash, deliveryRev, delivered, unixMicro(d.ConfirmedAt), d.ConfirmBasis,
		d.CreatedBy.ID, d.CreatedBy.Kind, d.CreatedAt.UnixMicro(), d.Ordinal, d.Handle.Handle, nullString(d.Alias), d.FoldedInto, nullString(d.DueOn),
		jsonColumn{value: d.Order, nullable: true}, jsonColumn{value: d.First, nullable: true}, d.LastEventAt.UnixMicro()}
}

type memberTable struct{ table, owner, member, filter string }

var (
	dependencies      = memberTable{table: "dossier_dependencies", owner: "dossier_id", member: "depends_on_id"}
	mergeDependencies = memberTable{table: "dossier_dependencies", owner: "dossier_id", member: "depends_on_id", filter: " AND kind = 'merge'"}
	askMembers        = memberTable{table: "ask_dossiers", owner: "ask_id", member: "dossier_id"}
	alertMembers      = memberTable{table: "alert_dossiers", owner: "alert_id", member: "dossier_id"}
)

func (t *ledgerTx) insertWithMembers(ctx context.Context, table, columns string, values []any,
	relation memberTable, id domain.ID, members []domain.ID,
) (bool, error) {
	inserted, err := t.insert(ctx, table, columns, values...)
	if err != nil {
		return false, err
	}
	_, err = t.syncMembers(ctx, relation, id, members, inserted)
	return inserted, err
}

// An insert replay must match the stored membership. Only a new row or an
// update may change it. Duplicate members are a conflict, as with the row key.
func (t *ledgerTx) syncMembers(ctx context.Context, relation memberTable, id domain.ID, ids []domain.ID, canChange bool) (bool, error) {
	members := domain.OrderedIDs(ids)
	if len(members) != len(ids) {
		return false, ErrConflict
	}
	var current []domain.ID
	err := t.tx.QueryRowContext(ctx, t.tx.selectIDs(relation, "?"), id).Scan(jsonColumn{value: &current})
	if err != nil || slices.Equal(current, members) {
		return false, err
	}
	if !canChange {
		return false, ErrConflict
	}
	if _, err := t.tx.ExecContext(ctx, "DELETE FROM "+relation.table+" WHERE "+relation.owner+" = ?", id); err != nil {
		return false, err
	}
	insert := "INSERT INTO " + relation.table + " (" + relation.owner + ", " + relation.member + ") VALUES (?, ?)"
	for _, member := range members {
		if _, err := t.tx.ExecContext(ctx, insert, id, member); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (t *ledgerTx) InsertDossier(ctx context.Context, d domain.Dossier, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityDossier, d.ID, &d.Rev, func() (bool, error) {
		if d.Rev != 1 || d.Intent.Rev != 1 {
			return false, ErrConflict
		}
		inserted, err := t.insertWithMembers(ctx, "dossiers", dossierColumns, dossierValues(d), dependencies, d.ID, d.DependsOn)
		if err != nil {
			return false, err
		}
		return inserted, t.syncMergeKind(ctx, d, inserted)
	})
}

func (t *ledgerTx) UpdateDossier(ctx context.Context, base domain.Revision, d domain.Dossier, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityDossier, d.ID, &d.Rev, func() (bool, error) {
		if d.Rev <= base || d.Rev-1 != base {
			return false, ErrConflict
		}
		values := dossierValues(d)
		// A same-revision timeline touch may have advanced activity since the
		// business state was read.
		changed, err := t.requireChange(ctx, "UPDATE dossiers SET ("+dossierFields+") = ("+
			placeholders(len(values)-2)+"), last_event_at = "+t.tx.scalarMax()+"(last_event_at, ?) WHERE id = ? AND rev = ?",
			append(values[1:], d.ID, base)...)
		if err != nil {
			return false, err
		}
		if _, err = t.syncMembers(ctx, dependencies, d.ID, d.DependsOn, true); err != nil {
			return false, err
		}
		return changed, t.syncMergeKind(ctx, d, true)
	})
}

// syncMergeKind marks the dependencies of d that hold only its merge, under the replay rule of syncMembers.
func (t *ledgerTx) syncMergeKind(ctx context.Context, d domain.Dossier, canChange bool) error {
	var current []domain.ID
	err := t.tx.QueryRowContext(ctx, t.tx.selectIDs(mergeDependencies, "?"), d.ID).Scan(jsonColumn{value: &current})
	if err != nil || slices.Equal(current, d.MergeAfter) {
		return err
	}
	if !canChange {
		return ErrConflict
	}
	for _, id := range d.DependsOn {
		var kind any
		if slices.Contains(d.MergeAfter, id) {
			kind = "merge"
		}
		if _, err := t.tx.ExecContext(ctx, "UPDATE dossier_dependencies SET kind = ? WHERE dossier_id = ? AND depends_on_id = ?", kind, d.ID, id); err != nil {
			return err
		}
	}
	return nil
}

// SetRunLimit writes the limit of scope, or removes it when limit is nil.
func (t *ledgerTx) SetRunLimit(ctx context.Context, scope domain.ID, limit *domain.RunLimit, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityLimit, scope, nil, func() (bool, error) {
		if limit == nil {
			return t.execChanged(ctx, "DELETE FROM run_limits WHERE scope = ?", scope)
		}
		return t.upsert(ctx, "run_limits", runLimitColumns, []any{scope, limit.Max, jsonColumn{value: limit.Setting}})
	})
}

func (t *ledgerTx) TouchDossier(ctx context.Context, id domain.ID, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityDossier, id, nil, func() (bool, error) {
		at := e.At.UnixMicro()
		changed, err := t.execChanged(ctx, "UPDATE dossiers SET last_event_at = ? WHERE id = ? AND last_event_at < ?", at, id, at)
		if err != nil || changed {
			return changed, err
		}
		_, err = t.Dossier(ctx, id)
		return false, err
	})
}

func runValues(d domain.Run) []any {
	var sessionUsage any
	if d.SessionUsage != nil {
		raw, _ := json.Marshal(d.SessionUsage)
		sessionUsage = string(raw)
	}
	return []any{d.ID, d.DossierID, d.Role, d.Runtime, d.Model, d.ModelTier, d.Effort, d.NodeID, d.LeaseEpoch,
		unixMicro(d.LeaseExpiresAt), unixMicro(d.LastEventAt), nullString(d.SessionID), nullString(string(d.PoolID)),
		nullString(d.ShardKey), nullString(d.WorktreePath), nullString(string(d.ReviewerIndependence)),
		d.RouterStateVer, d.PolicyPackVer, d.IntentRev, d.Tokens, d.ReservedCost, d.Cost, d.CostBasis,
		d.StartedAt.UnixMicro(), unixMicro(d.EndedAt), d.Outcome, d.FailoverFrom, d.Provenance,
		d.ShadowProposalID, d.ShadowOfRunID, nullString(d.TriggerKind), d.LeaseNonceHash,
		nullString(string(d.ResumeNodeID)), nullString(string(d.ResumeRunID)), nullString(d.ResumeBriefDelta),
		nullString(d.InstructionSurfaceDigest), d.Input, d.CacheRead, d.Output, d.Turns,
		nullString(string(d.Cause)), d.TokensBeforeFirstWrite, nullString(d.TokensUnavailable), sessionUsage, d.KnownVersion}
}

func (t *ledgerTx) InsertRun(ctx context.Context, d domain.Run, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityRun, d.ID, "runs", runColumns, runValues(d)...)
}

func (t *ledgerTx) UpdateRun(ctx context.Context, epoch int64, d domain.Run, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityRun, d.ID, nil, func() (bool, error) {
		if d.LeaseEpoch < epoch {
			return false, ErrConflict
		}
		return t.replace(ctx, "runs", runColumns, "lease_epoch = ?", epoch, runValues(d))
	})
}

func (t *ledgerTx) InsertArtifact(ctx context.Context, d domain.Artifact, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityArtifact, domain.ID(d.SHA256), "artifacts", artifactColumns,
		d.SHA256, d.Type, d.SchemaVer, d.CASRef, d.Size, d.RetentionClass, d.SecretScan)
}

func (t *ledgerTx) InsertArtifactLink(ctx context.Context, d domain.ArtifactLink, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityLink, d.ID, "artifact_links", artifactLinkColumns,
		d.ID, d.ArtifactSHA256, d.DossierID, d.IntentRev, d.RunID, d.ObservationID, d.LinkedAt.UnixMicro())
}

func (t *ledgerTx) InsertProbeResult(ctx context.Context, d domain.ProbeResult, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityProbe, d.ID, "probe_results", probeColumns,
		d.ID, d.DossierID, d.IntentRev, d.DeliverySHA256, d.CheckID, d.RunID, d.EvidenceSHA256, d.Result, d.RecordedAt.UnixMicro())
}

func (t *ledgerTx) InsertVerdict(ctx context.Context, d domain.Verdict, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityVerdict, d.ID, "verdicts", verdictColumns,
		d.ID, d.ArtifactSHA256, d.DossierID, d.IntentRev, d.Decision, d.Severity, d.Reason, nullString(d.ProductionScenario),
		d.Provenance, d.Principal.ID, d.Principal.Kind, d.OnBehalfOf, nullString(d.SourceMsgID), nullString(d.Quote),
		nullString(d.GrantRef), d.SpotChecked, unixMicro(d.DeniedAt), d.Unsolicited, d.IdempotencyKey, d.CreatedAt.UnixMicro())
}

func askValues(d domain.Ask) []any {
	return []any{d.ID, d.Kind, d.Addressee, nullString(d.RootCauseKey), d.Question, jsonArray(d.Options), d.Deadline.UnixMicro(),
		d.TimeoutDefault, d.Tier, d.State, d.AnswerVerdict, d.AnswerOption, d.OpenedAt.UnixMicro(), unixMicro(d.ClosedAt), nullString(d.UniquelyHuman)}
}

func (t *ledgerTx) InsertAsk(ctx context.Context, d domain.Ask, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityAsk, d.ID, nil, func() (bool, error) {
		return t.insertWithMembers(ctx, "asks", askColumns, askValues(d), askMembers, d.ID, d.DossierIDs)
	})
}

func (t *ledgerTx) UpdateAsk(ctx context.Context, state domain.AskState, d domain.Ask, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityAsk, d.ID, nil, func() (bool, error) {
		changed, err := t.replace(ctx, "asks", askColumns, "state = ?", state, askValues(d))
		if err != nil {
			return false, err
		}
		membersChanged, err := t.syncMembers(ctx, askMembers, d.ID, d.DossierIDs, true)
		return changed || membersChanged, err
	})
}

func (t *ledgerTx) InsertSteer(ctx context.Context, d domain.Steer, e domain.AuditRow) error {
	payload := d.Payload
	if payload.Intent != nil && payload.Intent.Acceptance == nil {
		intent := *payload.Intent
		intent.Acceptance = []domain.Check{}
		payload.Intent = &intent
	}
	if payload.Park != nil && payload.Park.ReactivateWhen != nil {
		park := *payload.Park
		reactivate := domain.UTC(*park.ReactivateWhen)
		park.ReactivateWhen = &reactivate
		payload.Park = &park
	}
	return t.insertRecord(ctx, e, domain.EntitySteer, d.ID, "steers", steerColumns,
		d.ID, d.DossierID, d.Author.ID, d.Author.Kind, d.OnBehalfOf, nullString(d.SourceMsgID), d.Kind, d.Scope,
		d.BaseRev, d.AppliedRev, jsonArray(d.Overrides), jsonColumn{value: payload}, d.Unsolicited, d.AskID, d.Disposition, d.CreatedAt.UnixMicro(),
		d.Live, d.TargetRunID, unixMicro(d.DeliveredAt), nullString(d.Reply), unixMicro(d.RepliedAt))
}

// MarkLiveMessagesDelivered sets delivered_at for a live steer note once the node
// acknowledges live injection or the dispatch brief-render step folds it into the
// dossier's next run (SPEC §2.7). Unaudited, like TouchRepository.
func (t *ledgerTx) MarkLiveMessagesDelivered(ctx context.Context, ids []domain.ID, at time.Time) error {
	if t.failed != nil {
		return t.failed
	}
	for _, id := range ids {
		if _, err := t.tx.ExecContext(ctx, "UPDATE steers SET delivered_at = ? WHERE id = ? AND delivered_at IS NULL",
			at.UnixMicro(), id); err != nil {
			return t.poison(fmt.Errorf("mark live message delivered %q: %w", id, err))
		}
	}
	return nil
}

func (t *ledgerTx) InsertConflict(ctx context.Context, d domain.SteerConflict, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityConflict, d.ID, "steer_conflicts", conflictColumns,
		d.ID, d.DossierID, d.Owner, d.PreviousSteerID, d.ChallengingSteerID, d.EffectiveSteerID,
		d.ResolutionSteerID, d.ResolutionVerdictID, d.OpenedAt.UnixMicro(), unixMicro(d.ResolvedAt))
}

func (t *ledgerTx) ResolveConflict(ctx context.Context, d domain.SteerConflict, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityConflict, d.ID, nil, func() (bool, error) {
		if d.ResolvedAt == nil {
			return false, ErrConflict
		}
		return t.requireChange(ctx, `UPDATE steer_conflicts
			SET effective_steer_id = ?, resolution_steer_id = ?, resolution_verdict_id = ?, resolved_at = ?
			WHERE id = ? AND resolved_at IS NULL`,
			d.EffectiveSteerID, d.ResolutionSteerID, d.ResolutionVerdictID, d.ResolvedAt.UnixMicro(), d.ID)
	})
}

func repositoryValues(d domain.Repository) []any {
	bindings := slices.Clone(d.Bindings)
	for i := range bindings {
		bindings[i].BoundAt = domain.UTC(bindings[i].BoundAt)
		if bindings[i].SuspendedAt != nil {
			at := domain.UTC(*bindings[i].SuspendedAt)
			bindings[i].SuspendedAt = &at
		}
	}
	return []any{d.ID, d.Root, d.Rev, jsonArray(d.RefTips), jsonArray(bindings), d.RegisteredAt.UnixMicro(), unixMicro(d.LastScanAt), unixMicro(d.RetroSince), jsonArray(d.Targets)}
}

func (t *ledgerTx) InsertRepository(ctx context.Context, d domain.Repository, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityRepository, d.ID, "repositories", repositoryColumns, repositoryValues(d)...)
}

func (t *ledgerTx) UpdateRepository(ctx context.Context, base domain.Revision, d domain.Repository, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityRepository, d.ID, nil, func() (bool, error) {
		if d.Rev <= base || d.Rev-1 != base {
			return false, ErrConflict
		}
		return t.replace(ctx, "repositories", repositoryColumns, "rev = ?", base, repositoryValues(d))
	})
}

func (t *ledgerTx) TouchRepository(ctx context.Context, id domain.ID, scannedAt time.Time) error {
	if t.failed != nil {
		return t.failed
	}
	at := scannedAt.UnixMicro()
	_, err := t.tx.ExecContext(ctx, "UPDATE repositories SET last_scan_at = ? WHERE id = ? AND last_scan_at < ?", at, id, at)
	return t.poison(err)
}

func (t *ledgerTx) InsertObservation(ctx context.Context, d domain.Observation, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityObservation, d.ID, "observations", observationColumns,
		d.ID, d.RepoID, nullString(d.Ref), d.GitOID, d.ArtifactSHA256, d.AutoLinkedDossierID, d.ObservedAt.UnixMicro(), d.Baseline)
}

func claimRequestValues(d domain.UnclaimedWork) (actorID, actorKind, key, digest any, err error) {
	if d.ClaimRequest == nil {
		return nil, nil, nil, nil, nil
	}
	if d.State != domain.UnclaimedClaimed || d.ClaimRequest.Actor.ID == "" ||
		d.ClaimRequest.Actor.Kind == "" || d.ClaimRequest.RequestSHA256 == "" {
		return nil, nil, nil, nil, ErrConflict
	}
	return d.ClaimRequest.Actor.ID, d.ClaimRequest.Actor.Kind,
		nullString(d.ClaimRequest.IdempotencyKey), d.ClaimRequest.RequestSHA256, nil
}

func (t *ledgerTx) InsertUnclaimed(ctx context.Context, d domain.UnclaimedWork, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityUnclaimed, d.ID, nil, func() (bool, error) {
		actorID, actorKind, key, digest, err := claimRequestValues(d)
		if err != nil {
			return false, err
		}
		return t.insert(ctx, "unclaimed_work", unclaimedColumns,
			d.ID, d.ObservationID, d.State, d.ExpiresAt.UnixMicro(), d.ClaimedDossierID, unixMicro(d.ResolvedAt),
			actorID, actorKind, key, digest)
	})
}

func (t *ledgerTx) ResolveUnclaimed(ctx context.Context, d domain.UnclaimedWork, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityUnclaimed, d.ID, nil, func() (bool, error) {
		if d.State == domain.UnclaimedOpen || d.ResolvedAt == nil {
			return false, ErrConflict
		}
		actorID, actorKind, key, digest, err := claimRequestValues(d)
		if err != nil {
			return false, err
		}
		return t.requireChange(ctx, `UPDATE unclaimed_work
			SET state = ?, claimed_dossier_id = ?, resolved_at = ?,
				claim_actor_id = ?, claim_actor_kind = ?, claim_idempotency_key = ?, claim_request_sha256 = ?
			WHERE id = ? AND state = 'open'`,
			d.State, d.ClaimedDossierID, d.ResolvedAt.UnixMicro(),
			actorID, actorKind, key, digest, d.ID)
	})
}
