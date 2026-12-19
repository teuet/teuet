package store

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const tokenColumns = `id, principal_id, principal_kind, owner, token_hash, scope_json, label,
	created_by, created_by_kind, created_at, expires_at, revoked_at`

func scanToken(row scanner) (domain.PrincipalToken, error) {
	var d domain.PrincipalToken
	err := row.Scan(&d.ID, &d.Principal.ID, &d.Principal.Kind, &d.Owner, &d.TokenHash,
		jsonColumn{value: &d.Scope}, &d.Label, &d.CreatedBy.ID, &d.CreatedBy.Kind,
		timestampColumn{&d.CreatedAt}, timestampColumn{&d.ExpiresAt}, timestampColumn{&d.RevokedAt})
	return d, err
}

func (r *ledgerReader) Token(ctx context.Context, id domain.ID) (domain.PrincipalToken, error) {
	return readOne(ctx, r.tx, scanToken, "SELECT "+tokenColumns+" FROM tokens WHERE id = ?", id)
}

func (r *ledgerReader) TokenByHash(ctx context.Context, hash domain.Hash) (domain.PrincipalToken, error) {
	return readOne(ctx, r.tx, scanToken, "SELECT "+tokenColumns+" FROM tokens WHERE token_hash = ?", hash)
}

func (r *ledgerReader) Tokens(ctx context.Context, owner *domain.ID) ([]domain.PrincipalToken, error) {
	return readFilteredList(ctx, r.tx, scanToken, "SELECT "+tokenColumns+" FROM tokens", "owner = ?", "id", owner)
}

const teamMemberColumns = `id, timezone, deputy_id, headless_l3, notification_prefs_json,
	authorization_prefs_json, joined_at, updated_at`

func scanTeamMember(row scanner) (domain.TeamMember, error) {
	var d domain.TeamMember
	err := row.Scan(&d.ID, &d.Timezone, &d.DeputyID, &d.HeadlessL3, jsonColumn{value: &d.NotificationPrefs},
		jsonColumn{value: &d.AuthorizationPrefs}, timestampColumn{&d.JoinedAt}, timestampColumn{&d.UpdatedAt})
	return d, err
}

func (r *ledgerReader) TeamMember(ctx context.Context, id domain.ID) (domain.TeamMember, error) {
	return readOne(ctx, r.tx, scanTeamMember, "SELECT "+teamMemberColumns+" FROM team_members WHERE id = ?", id)
}

func (r *ledgerReader) TeamMembers(ctx context.Context) ([]domain.TeamMember, error) {
	return readList(ctx, r.tx, scanTeamMember, "SELECT "+teamMemberColumns+" FROM team_members ORDER BY id")
}

const l3HeartbeatColumns = "principal_id, owner, last_seen_at"

func scanL3Heartbeat(row scanner) (domain.L3Heartbeat, error) {
	var d domain.L3Heartbeat
	err := row.Scan(&d.PrincipalID, &d.Owner, timestampColumn{&d.LastSeenAt})
	return d, err
}

func (r *ledgerReader) L3Heartbeat(ctx context.Context, principalID domain.ID) (domain.L3Heartbeat, error) {
	return readOne(ctx, r.tx, scanL3Heartbeat, "SELECT "+l3HeartbeatColumns+" FROM l3_heartbeats WHERE principal_id = ?", principalID)
}

func (r *ledgerReader) L3Heartbeats(ctx context.Context) ([]domain.L3Heartbeat, error) {
	return readList(ctx, r.tx, scanL3Heartbeat, "SELECT "+l3HeartbeatColumns+" FROM l3_heartbeats ORDER BY principal_id")
}

// RecordL3Heartbeat advances one L3 principal's last_seen_at outside the audit log (SPEC §7.6,
// §8.3), the same unaudited shape as RecordHeartbeat for nodes: last_seen_at only ever moves
// forward, and owner is kept current in case a principal ID were ever reassigned (it is not, in
// practice, but the row should never claim a stale owner).
func (s *ledgerDB) RecordL3Heartbeat(ctx context.Context, principalID domain.ID, owner domain.ID, at time.Time) error {
	return s.heartbeat(ctx, func(tx ledgerSQL) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO l3_heartbeats (principal_id, owner, last_seen_at)
			VALUES (?, ?, ?)
			ON CONFLICT(principal_id) DO UPDATE SET owner = excluded.owner,
				last_seen_at = `+tx.scalarMax()+`(l3_heartbeats.last_seen_at, excluded.last_seen_at)`,
			principalID, owner, at.UnixMicro())
		if err != nil {
			return fmt.Errorf("record l3 heartbeat %q: %w", principalID, err)
		}
		return nil
	})
}

const grantColumns = "id, human_id, grantee_id, scope, repos_json, created_at, expires_at, revoked_at"

func scanGrant(row scanner) (domain.AuthorizationGrant, error) {
	var d domain.AuthorizationGrant
	err := row.Scan(&d.ID, &d.HumanID, &d.GranteeID, &d.Scope, jsonColumn{value: &d.Repos},
		timestampColumn{&d.CreatedAt}, timestampColumn{&d.ExpiresAt}, timestampColumn{&d.RevokedAt})
	return d, err
}

func (r *ledgerReader) Grant(ctx context.Context, id domain.ID) (domain.AuthorizationGrant, error) {
	return readOne(ctx, r.tx, scanGrant, "SELECT "+grantColumns+" FROM authorization_grants WHERE id = ?", id)
}

func (r *ledgerReader) Grants(ctx context.Context, granteeID *domain.ID) ([]domain.AuthorizationGrant, error) {
	return readFilteredList(ctx, r.tx, scanGrant, "SELECT "+grantColumns+" FROM authorization_grants", "grantee_id = ?", "id", granteeID)
}

func (r *ledgerReader) Verdict(ctx context.Context, id domain.ID) (domain.Verdict, error) {
	return readOne(ctx, r.tx, scanVerdict, "SELECT "+verdictColumns+" FROM verdicts WHERE id = ?", id)
}

func (r *ledgerReader) AllVerdicts(ctx context.Context) ([]domain.Verdict, error) {
	return readList(ctx, r.tx, scanVerdict, "SELECT "+verdictColumns+" FROM verdicts ORDER BY id")
}

func (r *ledgerReader) AllSteers(ctx context.Context) ([]domain.Steer, error) {
	return readList(ctx, r.tx, scanSteer, "SELECT "+steerColumns+" FROM steers ORDER BY id")
}

func (t *ledgerTx) InsertToken(ctx context.Context, d domain.PrincipalToken, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityToken, d.ID, "tokens", tokenColumns,
		d.ID, d.Principal.ID, d.Principal.Kind, d.Owner, d.TokenHash, jsonColumn{value: d.Scope},
		d.Label, d.CreatedBy.ID, d.CreatedBy.Kind, d.CreatedAt.UnixMicro(), unixMicro(d.ExpiresAt), unixMicro(d.RevokedAt))
}

func (t *ledgerTx) RevokeToken(ctx context.Context, id domain.ID, revokedAt time.Time, e domain.AuditRow) error {
	return t.revoke(ctx, "tokens", domain.EntityToken, id, revokedAt, e)
}

func (t *ledgerTx) UpsertTeamMember(ctx context.Context, d domain.TeamMember, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityMember, d.ID, nil, func() (bool, error) {
		return t.upsert(ctx, "team_members", teamMemberColumns, []any{
			d.ID, cmp.Or(d.Timezone, "UTC"), d.DeputyID, d.HeadlessL3, jsonColumn{value: domain.DefaultJSONObject(d.NotificationPrefs)},
			jsonColumn{value: domain.DefaultJSONObject(d.AuthorizationPrefs)}, d.JoinedAt.UnixMicro(), d.UpdatedAt.UnixMicro(),
		})
	})
}

func (t *ledgerTx) InsertGrant(ctx context.Context, d domain.AuthorizationGrant, e domain.AuditRow) error {
	return t.insertRecord(ctx, e, domain.EntityGrant, d.ID, "authorization_grants", grantColumns,
		d.ID, d.HumanID, d.GranteeID, d.Scope, jsonArray(d.Repos),
		d.CreatedAt.UnixMicro(), unixMicro(d.ExpiresAt), unixMicro(d.RevokedAt))
}

func (t *ledgerTx) RevokeGrant(ctx context.Context, id domain.ID, revokedAt time.Time, e domain.AuditRow) error {
	return t.revoke(ctx, "authorization_grants", domain.EntityGrant, id, revokedAt, e)
}

func (t *ledgerTx) revoke(ctx context.Context, table string, kind domain.EntityKind, id domain.ID, at time.Time, e domain.AuditRow) error {
	return t.change(ctx, e, kind, id, nil, func() (bool, error) {
		return t.requireChange(ctx, "UPDATE "+table+" SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL", at.UnixMicro(), id)
	})
}

func (t *ledgerTx) DenyVerdict(ctx context.Context, id domain.ID, deniedAt time.Time, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityVerdict, id, nil, func() (bool, error) {
		return t.requireChange(ctx, `UPDATE verdicts SET denied_at = ?
			WHERE id = ? AND denied_at IS NULL AND created_at <= ? AND provenance IN (?, ?)`,
			deniedAt.UnixMicro(), id, deniedAt.UnixMicro(), domain.VerdictHumanRelayed, domain.VerdictL3Delegated)
	})
}

func (t *ledgerTx) MarkVerdictSpotChecked(ctx context.Context, id domain.ID, e domain.AuditRow) error {
	return t.change(ctx, e, domain.EntityVerdict, id, nil, func() (bool, error) {
		return t.requireChange(ctx, "UPDATE verdicts SET spot_checked = ? WHERE id = ? AND spot_checked = ? AND provenance = ?",
			true, id, false, domain.VerdictHumanRelayed)
	})
}
