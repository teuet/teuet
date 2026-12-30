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

// GoalDossiers projects the graph, progress and deadline inputs without the
// acceptance, attempt, order or routing documents.
func (r *ledgerReader) GoalDossiers(ctx context.Context, limit int) ([]domain.Dossier, error) {
	// Live dependencies need the full delivery and target fields to decide
	// whether they have been released.
	active, err := r.ActiveDossiers(ctx)
	if err != nil {
		return nil, err
	}
	// Only the terminal rows kept in the DAG need their outgoing edges.
	const columns = `id, kr_id, owner, handle, intent_title, intent_goal, state, waiting_on,
		folded_into, complexity_tier, due_on, created_at, last_event_at, repo_targets_json`
	query := `WITH recent AS (
		SELECT id FROM dossiers WHERE state IN ('confirmed','cancelled') AND folded_into IS NULL
		ORDER BY last_event_at DESC, id LIMIT ?
	) SELECT ` + columns + `,
		CASE WHEN id IN (SELECT id FROM recent) THEN (` + selectIDs(dependencies, "dossiers.id") + `) END,
		CASE WHEN id IN (SELECT id FROM recent) THEN (` + selectIDs(mergeDependencies, "dossiers.id") + `) END
		FROM dossiers WHERE state IN ('confirmed','cancelled')`
	closed, err := readList(ctx, r.tx, func(row scanner) (domain.Dossier, error) {
		var d domain.Dossier
		err := row.Scan(&d.ID, &d.KRID, &d.Owner, &d.Handle.Handle, &d.Intent.Title, &d.Intent.Goal, &d.State, &d.WaitingOn,
			&d.FoldedInto, &d.ComplexityTier, textColumn(&d.DueOn), timestampColumn{&d.CreatedAt}, timestampColumn{&d.LastEventAt},
			jsonColumn{value: &d.RepoTargets}, jsonColumn{value: &d.DependsOn, nullable: true}, jsonColumn{value: &d.MergeAfter, nullable: true})
		return d, err
	}, query, limit)
	return append(active, closed...), err
}

// EvidenceIDs omits payloads when a view needs only an evidence digest.
func (r *ledgerReader) EvidenceIDs(ctx context.Context, filter AuditFilter) ([]domain.ID, error) {
	query, args := auditSelection(filter, r.tx.postgres, "event_id", "")
	return readList(ctx, r.tx, scanID, query, args...)
}

func (r *ledgerReader) LastConfirmed(ctx context.Context, from, to time.Time) (domain.Dossier, error) {
	d, err := readOne(ctx, r.tx, scanDossier, withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+
		" WHERE state = 'confirmed' AND confirmed_at >= ? AND confirmed_at <= ? ORDER BY confirmed_at DESC, id LIMIT 1",
		auditBound(from), to.UnixMicro())
	if err == ErrNotFound {
		return domain.Dossier{}, nil
	}
	return d, err
}

// ClosedProgress counts only visible items. The first sample in ID order
// wins a tie between samples covering the present delivery.
func (r *ledgerReader) ClosedProgress(ctx context.Context) (map[domain.ID]domain.KRProgress, error) {
	const query = `WITH samples AS (
		SELECT s.dossier_id, s.state, row_number() OVER (PARTITION BY s.dossier_id ORDER BY s.selected_at DESC, s.id) AS pos
		FROM blind_samples s JOIN dossiers d ON d.id = s.dossier_id
		WHERE s.reviewed_at IS NULL OR d.delivered_at IS NULL OR s.reviewed_at >= d.delivered_at
	), closed AS (
		SELECT d.kr_id, d.state, COALESCE(s.state, '') AS sample,
			json_extract(d.repo_targets_json, '$[0]') IS NOT NULL AND json_extract(d.repo_targets_json, '$[1]') IS NULL AS possible
		FROM dossiers d LEFT JOIN samples s ON s.dossier_id = d.id AND s.pos = 1
		WHERE d.folded_into IS NULL AND d.state IN ('confirmed', 'cancelled')
	)
	SELECT kr_id, state, sample, possible, COUNT(*) FROM closed GROUP BY kr_id, state, sample, possible`
	out := map[domain.ID]domain.KRProgress{}
	_, err := readList(ctx, r.tx, func(row scanner) (domain.ID, error) {
		var id domain.ID
		var state domain.DossierState
		var sample domain.BlindSampleState
		var possible bool
		var n int
		if err := row.Scan(&id, &state, &sample, &possible, &n); err != nil {
			return id, err
		}
		p := out[id]
		switch {
		case state == domain.DossierCancelled:
			p.CancelledCount += n
		case sample == domain.BlindSampleMissedDrift:
			p.Checks.Wrong += n
		case sample == domain.BlindSampleReviewedClean || sample == domain.BlindSampleWronglyJudged:
			p.Checks.Right += n
		case possible:
			p.Checks.NotYet += n
		default:
			p.Checks.Impossible += n
		}
		if state == domain.DossierConfirmed {
			p.ConfirmedCount += n
		}
		out[id] = p
		return id, nil
	}, query)
	return out, err
}

// ProfileDossiers supplies the tier and creation order of lifetime cost samples.
func (r *ledgerReader) ProfileDossiers(ctx context.Context) (map[domain.ID]domain.Dossier, error) {
	items := map[domain.ID]domain.Dossier{}
	_, err := readList(ctx, r.tx, func(row scanner) (domain.ID, error) {
		d := domain.Dossier{State: domain.DossierConfirmed}
		err := row.Scan(&d.ID, &d.ComplexityTier, timestampColumn{&d.CreatedAt})
		items[d.ID] = d
		return d.ID, err
	}, "SELECT id, complexity_tier, created_at FROM dossiers WHERE state = 'confirmed' AND complexity_tier IS NOT NULL")
	return items, err
}
