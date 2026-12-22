package work

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
	_ "modernc.org/sqlite"
)

type testIDs struct{ seq atomic.Int64 }

func (ids *testIDs) NewID() domain.ID {
	return domain.ID(fmt.Sprintf("id-%06d", ids.seq.Add(1)))
}

type testClock struct{ at time.Time }

func (c testClock) Now() time.Time { return c.at }

var testHuman = domain.Principal{ID: "operator", Kind: domain.PrincipalHuman}

type fixture struct {
	t         *testing.T
	db        *sql.DB
	processor Processor
	lifecycle testLifecycle
	clock     testClock
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	ids := new(testIDs)
	f := &fixture{
		t: t, db: db, processor: New(ids), lifecycle: testLifecycle{ids: ids},
		clock: testClock{at: time.Date(2030, 1, 2, 3, 4, 5, 123456789, time.FixedZone("fixture", 3600))},
	}
	f.exec("PRAGMA foreign_keys = ON")
	f.exec("PRAGMA journal_mode = WAL")
	script, err := os.ReadFile(filepath.Join("../store/migrations", "0001_baseline.sql"))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(string(script))
	f.exec("INSERT INTO objectives (id, title, priority, created_by, created_by_kind, created_at) VALUES ('objective', 'Example objective', 0, 'operator', 'human', 0)")
	f.exec("INSERT INTO key_results (id, objective_id, title, paused, created_by, created_by_kind, created_at) VALUES ('kr', 'objective', 'Example result', 0, 'operator', 'human', 0)")
	return f
}

// sqliteTx implements the subset of the frozen store API used by work. It
// executes against migration 0001 while the production store is a sibling lane.
type sqliteTx struct {
	unusedTx
	*sql.Tx
}

type unusedTx interface{ store.Tx }

func (f *fixture) update(fn func(sqliteTx) error) error {
	ctx := f.t.Context()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(sqliteTx{Tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

func (f *fixture) write(fn func(sqliteTx) error) {
	f.t.Helper()
	if err := f.update(fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var count int
	if err := f.db.QueryRowContext(f.t.Context(), query, args...).Scan(&count); err != nil {
		f.t.Fatal(err)
	}
	return count
}

func (f *fixture) assertCounts(want map[string]int) {
	f.t.Helper()
	for table, expected := range want {
		if got := f.count("SELECT count(*) FROM " + table); got != expected {
			f.t.Errorf("%s count = %d, want %d", table, got, expected)
		}
	}
	if unpaired := f.count(`SELECT count(*) FROM audit_events a
		LEFT JOIN outbox o USING (event_id) WHERE o.event_id IS NULL`); unpaired != 0 {
		f.t.Errorf("audit rows without an outbox pair = %d", unpaired)
	}
}

type scanner interface{ Scan(...any) error }

type jsonArgument struct{ value any }

func dbJSON(value any) driver.Valuer { return jsonArgument{value} }

func (j jsonArgument) Value() (driver.Value, error) {
	data, err := json.Marshal(j.value)
	return string(data), err
}

func dbTime(at sql.NullInt64) *time.Time {
	if !at.Valid {
		return nil
	}
	value := time.UnixMicro(at.Int64).UTC()
	return &value
}

func unixMicros(at *time.Time) any {
	if at == nil {
		return nil
	}
	return at.UnixMicro()
}

func readOne[T any](row *sql.Row, read func(scanner) (T, error)) (T, error) {
	value, err := read(row)
	if errors.Is(err, sql.ErrNoRows) {
		return value, store.ErrNotFound
	}
	return value, err
}

func readList[T any](ctx context.Context, tx sqliteTx, query string, read func(scanner) (T, error), args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []T
	for rows.Next() {
		value, err := read(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (tx sqliteTx) write(ctx context.Context, event domain.AuditRow, query string, args ...any) error {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return store.ErrConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events
		(event_id, kind, entity_kind, entity_id, dossier_id, dossier_rev, actor_id, actor_kind, at, detail_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.EventID, event.Kind, event.EntityKind, event.EntityID, event.DossierID, event.DossierRev,
		event.Actor.ID, event.Actor.Kind, event.At.UnixMicro(), dbJSON(event.Detail))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO outbox(event_id) VALUES (?)", event.EventID)
	return err
}

const repositories = "SELECT id, root, rev, ref_tips_json, bindings_json, registered_at, last_scan_at, retro_since FROM repositories"

func readRepository(row scanner) (domain.Repository, error) {
	var r domain.Repository
	var tips, bindings string
	var registered int64
	var scanned, retroSince sql.NullInt64
	if err := row.Scan(&r.ID, &r.Root, &r.Rev, &tips, &bindings, &registered, &scanned, &retroSince); err != nil {
		return r, err
	}
	r.RegisteredAt, r.LastScanAt, r.RetroSince = time.UnixMicro(registered).UTC(), dbTime(scanned), dbTime(retroSince)
	return r, errors.Join(json.Unmarshal([]byte(tips), &r.RefTips), json.Unmarshal([]byte(bindings), &r.Bindings))
}

func (tx sqliteTx) Repositories(ctx context.Context) ([]domain.Repository, error) {
	return readList(ctx, tx, repositories+" ORDER BY id", readRepository)
}

func (tx sqliteTx) Repository(ctx context.Context, id domain.ID) (domain.Repository, error) {
	return readOne(tx.QueryRowContext(ctx, repositories+" WHERE id = ?", id), readRepository)
}

func (tx sqliteTx) InsertRepository(ctx context.Context, r domain.Repository, e domain.AuditRow) error {
	return tx.write(ctx, e, "INSERT INTO repositories (id, root, rev, ref_tips_json, bindings_json, registered_at, last_scan_at, retro_since) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		r.ID, r.Root, r.Rev, dbJSON(r.RefTips), dbJSON(r.Bindings), r.RegisteredAt.UnixMicro(), unixMicros(r.LastScanAt), unixMicros(r.RetroSince))
}

func (tx sqliteTx) UpdateRepository(ctx context.Context, previous domain.Revision, r domain.Repository, e domain.AuditRow) error {
	return tx.write(ctx, e, `UPDATE repositories SET rev = ?, ref_tips_json = ?, bindings_json = ?, last_scan_at = ?, retro_since = ?
		WHERE id = ? AND rev = ?`, r.Rev, dbJSON(r.RefTips), dbJSON(r.Bindings), unixMicros(r.LastScanAt), unixMicros(r.RetroSince), r.ID, previous)
}

func (tx sqliteTx) TouchRepository(ctx context.Context, id domain.ID, scannedAt time.Time) error {
	at := scannedAt.UnixMicro()
	_, err := tx.ExecContext(ctx, "UPDATE repositories SET last_scan_at = ? WHERE id = ? AND last_scan_at < ?", at, id, at)
	return err
}

const observations = "SELECT id, repo_id, ref, git_oid, artifact_sha256, auto_linked_dossier_id, observed_at, baseline FROM observations"

func readObservation(row scanner) (domain.Observation, error) {
	var o domain.Observation
	var at int64
	var ref sql.NullString
	err := row.Scan(&o.ID, &o.RepoID, &ref, &o.GitOID, &o.ArtifactSHA256, &o.AutoLinkedDossierID, &at, &o.Baseline)
	o.Ref = ref.String
	o.ObservedAt = time.UnixMicro(at).UTC()
	return o, err
}

func (tx sqliteTx) ObservationByKey(ctx context.Context, repoID domain.ID, oid string) (domain.Observation, error) {
	return readOne(tx.QueryRowContext(ctx, observations+" WHERE repo_id = ? AND git_oid = ?", repoID, oid), readObservation)
}

func (tx sqliteTx) Observation(ctx context.Context, id domain.ID) (domain.Observation, error) {
	return readOne(tx.QueryRowContext(ctx, observations+" WHERE id = ?", id), readObservation)
}

func (tx sqliteTx) Observations(ctx context.Context, repo *domain.ID) ([]domain.Observation, error) {
	if repo != nil {
		return readList(ctx, tx, observations+" WHERE repo_id = ? ORDER BY id", readObservation, *repo)
	}
	return readList(ctx, tx, observations+" ORDER BY id", readObservation)
}

func (tx sqliteTx) InsertObservation(ctx context.Context, o domain.Observation, e domain.AuditRow) error {
	var ref any
	if o.Ref != "" {
		ref = o.Ref
	}
	return tx.write(ctx, e, "INSERT INTO observations (id, repo_id, ref, git_oid, artifact_sha256, auto_linked_dossier_id, observed_at, baseline) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		o.ID, o.RepoID, ref, o.GitOID, o.ArtifactSHA256, o.AutoLinkedDossierID, o.ObservedAt.UnixMicro(), o.Baseline)
}

const items = `SELECT id, observation_id, state, expires_at, claimed_dossier_id, resolved_at,
	claim_actor_id, claim_actor_kind, claim_idempotency_key, claim_request_sha256 FROM unclaimed_work`

func readItem(row scanner) (domain.UnclaimedWork, error) {
	var item domain.UnclaimedWork
	var expires int64
	var resolved sql.NullInt64
	var actorID *domain.ID
	var actorKind *domain.PrincipalKind
	var key sql.NullString
	var digest *domain.Hash
	err := row.Scan(&item.ID, &item.ObservationID, &item.State, &expires, &item.ClaimedDossierID, &resolved,
		&actorID, &actorKind, &key, &digest)
	item.ExpiresAt, item.ResolvedAt = time.UnixMicro(expires).UTC(), dbTime(resolved)
	if actorID != nil || actorKind != nil || key.Valid || digest != nil {
		req := &domain.ClaimRequestID{IdempotencyKey: key.String}
		if actorID != nil {
			req.Actor.ID = *actorID
		}
		if actorKind != nil {
			req.Actor.Kind = *actorKind
		}
		if digest != nil {
			req.RequestSHA256 = *digest
		}
		item.ClaimRequest = req
	}
	return item, err
}

func (tx sqliteTx) Unclaimed(ctx context.Context, state *domain.UnclaimedState) ([]domain.UnclaimedWork, error) {
	if state == nil {
		return readList(ctx, tx, items+" ORDER BY id", readItem)
	}
	return readList(ctx, tx, items+" WHERE state = ? ORDER BY id", readItem, *state)
}

func (tx sqliteTx) UnclaimedItem(ctx context.Context, id domain.ID) (domain.UnclaimedWork, error) {
	return readOne(tx.QueryRowContext(ctx, items+" WHERE id = ?", id), readItem)
}

func (tx sqliteTx) UnclaimedByClaimKey(ctx context.Context, actor domain.ID, key string) (domain.UnclaimedWork, error) {
	return readOne(tx.QueryRowContext(ctx, items+" WHERE claim_actor_id = ? AND claim_idempotency_key = ?", actor, key), readItem)
}

func (tx sqliteTx) InsertUnclaimed(ctx context.Context, u domain.UnclaimedWork, e domain.AuditRow) error {
	return tx.write(ctx, e, "INSERT INTO unclaimed_work (id, observation_id, state, expires_at, claimed_dossier_id, resolved_at) VALUES (?, ?, ?, ?, ?, ?)",
		u.ID, u.ObservationID, u.State, u.ExpiresAt.UnixMicro(), u.ClaimedDossierID, unixMicros(u.ResolvedAt))
}

func (tx sqliteTx) ResolveUnclaimed(ctx context.Context, u domain.UnclaimedWork, e domain.AuditRow) error {
	var actorID, actorKind, key, digest any
	if u.ClaimRequest != nil {
		actorID, actorKind, digest = u.ClaimRequest.Actor.ID, u.ClaimRequest.Actor.Kind, u.ClaimRequest.RequestSHA256
		if u.ClaimRequest.IdempotencyKey != "" {
			key = u.ClaimRequest.IdempotencyKey
		}
	}
	return tx.write(ctx, e, `UPDATE unclaimed_work
		SET state = ?, claimed_dossier_id = ?, resolved_at = ?,
			claim_actor_id = ?, claim_actor_kind = ?, claim_idempotency_key = ?, claim_request_sha256 = ?
		WHERE id = ? AND state = 'open'`,
		u.State, u.ClaimedDossierID, unixMicros(u.ResolvedAt), actorID, actorKind, key, digest, u.ID)
}

func (tx sqliteTx) Artifact(ctx context.Context, hash domain.Hash) (domain.Artifact, error) {
	row := tx.QueryRowContext(ctx, "SELECT * FROM artifacts WHERE sha256 = ?", hash)
	return readOne(row, func(row scanner) (domain.Artifact, error) {
		var a domain.Artifact
		err := row.Scan(&a.SHA256, &a.Type, &a.SchemaVer, &a.CASRef, &a.Size, &a.RetentionClass, &a.SecretScan)
		return a, err
	})
}

func (tx sqliteTx) InsertArtifact(ctx context.Context, a domain.Artifact, e domain.AuditRow) error {
	return tx.write(ctx, e, "INSERT INTO artifacts VALUES (?, ?, ?, ?, ?, ?, ?)",
		a.SHA256, a.Type, a.SchemaVer, a.CASRef, a.Size, a.RetentionClass, a.SecretScan)
}

func (tx sqliteTx) InsertArtifactLink(ctx context.Context, a domain.ArtifactLink, e domain.AuditRow) error {
	return tx.write(ctx, e, "INSERT INTO artifact_links VALUES (?, ?, ?, ?, ?, ?, ?)",
		a.ID, a.ArtifactSHA256, a.DossierID, a.IntentRev, a.RunID, a.ObservationID, a.LinkedAt.UnixMicro())
}

func (tx sqliteTx) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	return readList(ctx, tx, `SELECT event_id, kind, entity_kind, entity_id, dossier_id, actor_id, actor_kind, at, detail_json
		FROM audit_events JOIN outbox USING (event_id) WHERE dossier_id = ? AND kind = ? ORDER BY cursor`,
		func(row scanner) (domain.AuditRow, error) {
			var e domain.AuditRow
			var at int64
			var detail string
			if err := row.Scan(&e.EventID, &e.Kind, &e.EntityKind, &e.EntityID, &e.DossierID,
				&e.Actor.ID, &e.Actor.Kind, &at, &detail); err != nil {
				return e, err
			}
			e.At = time.UnixMicro(at).UTC()
			return e, json.Unmarshal([]byte(detail), &e.Detail)
		}, filter.DossierID, filter.Kinds[0])
}

func (tx sqliteTx) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	row := tx.QueryRowContext(ctx, `SELECT id, kr_id, owner, rev, intent_rev, intent_goal, intent_sha256, weight, state,
		waiting_on, policy_pack_ver, delivery_sha256, delivery_intent_rev, delivered_at, created_by,
		created_by_kind, created_at, last_event_at, repo_targets_json FROM dossiers WHERE id = ?`, id)
	return readOne(row, func(row scanner) (domain.Dossier, error) {
		var d domain.Dossier
		var created, updated int64
		var delivered sql.NullInt64
		var hash *domain.Hash
		var intentRev *domain.Revision
		var targets string
		err := row.Scan(&d.ID, &d.KRID, &d.Owner, &d.Rev, &d.Intent.Rev, &d.Intent.Goal, &d.Intent.SHA256,
			&d.Weight, &d.State, &d.WaitingOn, &d.PolicyPackVer, &hash, &intentRev, &delivered, &d.CreatedBy.ID,
			&d.CreatedBy.Kind, &created, &updated, &targets)
		if err == nil {
			err = json.Unmarshal([]byte(targets), &d.RepoTargets)
		}
		d.CreatedAt, d.LastEventAt = time.UnixMicro(created).UTC(), time.UnixMicro(updated).UTC()
		if delivered.Valid {
			d.Delivery = &domain.Delivery{ArtifactSHA256: *hash, IntentRev: *intentRev, DeliveredAt: *dbTime(delivered)}
		}
		return d, err
	})
}

type testLifecycle struct{ ids domain.IDGenerator }

func (l testLifecycle) CreateObservedDossier(ctx context.Context, writer store.Tx, actor domain.Principal, draft domain.DossierDraft, at time.Time) (domain.Dossier, error) {
	tx := writer.(sqliteTx)
	id := l.ids.NewID()
	wait := domain.WaitNone
	if len(draft.DependsOn) > 0 {
		wait = domain.WaitDeps
	}
	targets, err := json.Marshal(domain.NonNilSlice(draft.RepoTargets))
	if err != nil {
		return domain.Dossier{}, err
	}
	e := l.dossierEvent(actor, id, 1, domain.EventDossierCreated, at)
	err = tx.write(ctx, e, `INSERT INTO dossiers
		(id, kr_id, owner, rev, intent_rev, intent_goal, intent_sha256, acceptance_json, weight, repo_targets_json,
		state, waiting_on, attempts_json, rework_count, policy_pack_ver, approach, created_by, created_by_kind, created_at, last_event_at)
		VALUES (?, ?, ?, 1, 1, ?, ?, '[]', ?, ?, 'open', ?, '[]', 0, 'phase0-v1', '', ?, ?, ?, ?)`,
		id, draft.KRID, draft.Owner, draft.Intent.Goal, strings.Repeat("0", 64), draft.Weight, string(targets), wait,
		actor.ID, actor.Kind, at.UnixMicro(), at.UnixMicro())
	if err != nil {
		return domain.Dossier{}, err
	}
	for _, dep := range draft.DependsOn {
		if _, err := tx.ExecContext(ctx, "INSERT INTO dossier_dependencies VALUES (?, ?)", id, dep); err != nil {
			return domain.Dossier{}, err
		}
	}
	return tx.Dossier(ctx, id)
}

func (l testLifecycle) TryDeliverObserved(ctx context.Context, writer store.Tx, actor domain.Principal, link domain.ArtifactLink, at time.Time) error {
	tx := writer.(sqliteTx)
	dossier, err := tx.Dossier(ctx, link.DossierID)
	if err != nil {
		return err
	}
	if dossier.WaitingOn != domain.WaitNone {
		return nil
	}
	if dossier.State == domain.DossierOpen {
		event := l.dossierEvent(actor, dossier.ID, dossier.Rev+1, domain.EventDossierStateChanged, at)
		if err := tx.write(ctx, event, "UPDATE dossiers SET rev = rev + 1, state = 'running', last_event_at = ? WHERE id = ?",
			at.UnixMicro(), dossier.ID); err != nil {
			return err
		}
		dossier.State, dossier.Rev = domain.DossierRunning, dossier.Rev+1
	}
	if dossier.State != domain.DossierRunning {
		return nil
	}
	event := l.dossierEvent(actor, dossier.ID, dossier.Rev+1, domain.EventDossierStateChanged, at)
	return tx.write(ctx, event, `UPDATE dossiers SET rev = rev + 1, state = 'delivered',
		last_event_at = ?, delivery_sha256 = ?, delivery_intent_rev = ?, delivered_at = ? WHERE id = ?`,
		at.UnixMicro(), link.ArtifactSHA256, link.IntentRev, at.UnixMicro(), dossier.ID)
}

func (l testLifecycle) dossierEvent(actor domain.Principal, dossier domain.ID, rev domain.Revision, kind domain.EventKind, at time.Time) domain.AuditRow {
	return domain.AuditRow{
		EventID: l.ids.NewID(), Kind: kind, EntityKind: domain.EntityDossier, EntityID: dossier,
		DossierID: &dossier, DossierRev: &rev, Actor: actor, At: at,
	}
}
