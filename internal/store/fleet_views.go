package store

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Team needs the landing timeline, the items named in activity or on nodes,
// and the endpoints of the ledger and each member's activity.
func (r *ledgerReader) TeamDossiers(ctx context.Context, ids []domain.ID, window domain.TimeRange) ([]domain.Dossier, error) {
	landings, args := timePredicate("confirmed_at IS NOT NULL", nil, "confirmed_at", window)
	return readList(ctx, r.tx, func(row scanner) (domain.Dossier, error) {
		var d domain.Dossier
		err := row.Scan(&d.ID, &d.Owner, &d.Handle.Handle, &d.State, &d.Intent.Title, &d.Intent.Goal,
			timestampColumn{&d.CreatedAt}, timestampColumn{&d.ConfirmedAt}, timestampColumn{&d.LastEventAt})
		return d, err
	}, `SELECT id, owner, handle, state, intent_title, intent_goal,
		created_at, confirmed_at, last_event_at FROM dossiers WHERE id IN (
			SELECT id FROM dossiers WHERE `+landings+`
			UNION `+jsonIDs+`
			UNION SELECT id FROM (SELECT id FROM dossiers ORDER BY created_at LIMIT 1) AS earliest
			UNION SELECT (SELECT id FROM dossiers WHERE owner = m.id ORDER BY last_event_at DESC LIMIT 1)
				FROM team_members m
		) ORDER BY id`, append(args, jsonArray(ids))...)
}

// Agent verdicts are relevant only when the verdict was relayed or a human
// recorded it. The former supplies page evidence, the latter a decision.
const teamVerdicts = `SELECT id FROM verdicts WHERE provenance IN ('human-relayed', 'l3-delegated')
	UNION SELECT entity_id FROM audit_events WHERE kind = 'verdict.recorded' AND actor_kind = 'human'`

func (r *ledgerReader) TeamVerdicts(ctx context.Context) ([]domain.Verdict, error) {
	return readList(ctx, r.tx, scanVerdict, "SELECT "+verdictColumns+" FROM verdicts WHERE id IN ("+teamVerdicts+") ORDER BY id")
}

func (r *ledgerReader) TeamAudit(ctx context.Context, filter AuditFilter) ([]domain.AuditRow, error) {
	query, args := auditSelection(filter, r.tx.postgres, auditColumns,
		" AND (kind NOT IN ('verdict.recorded', 'verdict.denied') OR entity_id IN ("+teamVerdicts+"))")
	return readList(ctx, r.tx, scanAudit, query, args...)
}

func (r *ledgerReader) KRLandings(ctx context.Context) (map[domain.ID]time.Time, error) {
	landed := map[domain.ID]time.Time{}
	_, err := readList(ctx, r.tx, func(row scanner) (domain.ID, error) {
		var id domain.ID
		var at time.Time
		err := row.Scan(&id, timestampColumn{&at})
		landed[id] = at
		return id, err
	}, `SELECT kr_id, MAX(last_event_at) FROM dossiers
		WHERE state = 'confirmed' AND folded_into IS NULL GROUP BY kr_id`)
	return landed, err
}

// PoolProfile carries the two middle dispatch durations in ledger microseconds.
// Keeping the endpoints lets the kernel use the same rounding as the scorecard.
type PoolProfile struct {
	PoolID          domain.ID
	Model, Effort   string
	Runs, Successes int
	Low, High       *int64
}

func (r *ledgerReader) PoolProfiles(ctx context.Context, pools []domain.PoolSnapshot) ([]PoolProfile, error) {
	ids := make([]domain.ID, len(pools))
	for i, p := range pools {
		ids[i] = p.ID
	}
	return readList(ctx, r.tx, func(row scanner) (PoolProfile, error) {
		var p PoolProfile
		err := row.Scan(&p.PoolID, &p.Model, &p.Effort, &p.Runs, &p.Successes, &p.Low, &p.High)
		return p, err
	}, `WITH routes AS (
		SELECT r.pool_id, r.runtime, r.model, r.effort
		FROM pools p JOIN runs r ON r.id = (
			SELECT id FROM runs WHERE pool_id = p.id AND runtime = p.runtime
				AND node_id <> '' AND model <> '' ORDER BY queued_at DESC, id DESC LIMIT 1
		) WHERE p.id IN (`+jsonIDs+`)
	), samples AS (
		SELECT p.pool_id, p.model, p.effort, r.outcome,
			CASE WHEN d.confirmed_at > r.queued_at THEN d.confirmed_at - r.queued_at END AS elapsed
		FROM routes p JOIN runs r ON r.runtime = p.runtime AND r.model = p.model AND r.effort = p.effort
		JOIN dossiers d ON d.id = r.dossier_id
		WHERE r.ended_at IS NOT NULL AND r.outcome IS NOT NULL
	), ranked AS (
		SELECT *, ROW_NUMBER() OVER (PARTITION BY pool_id ORDER BY elapsed NULLS LAST) AS pos,
			COUNT(elapsed) OVER (PARTITION BY pool_id ORDER BY elapsed NULLS LAST
				ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS n
		FROM samples
	)
	SELECT pool_id, model, effort, COUNT(*), SUM(CASE WHEN outcome = 'succeeded' THEN 1 ELSE 0 END),
		MIN(CASE WHEN 2 * pos BETWEEN n AND n + 2 THEN elapsed END),
		MAX(CASE WHEN 2 * pos BETWEEN n AND n + 2 THEN elapsed END)
	FROM ranked GROUP BY pool_id, model, effort`, jsonArray(ids))
}
