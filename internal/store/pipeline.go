package store

import (
	"context"

	"github.com/teuet/teuet/internal/domain"
)

// PipelineEvents returns just the events that can affect a finished pipeline, or when it last changed:
// the cancellation, and questions since a confirmation.
func (r *ledgerReader) PipelineEvents(ctx context.Context, ids []domain.ID) ([]domain.AuditRow, error) {
	query := "SELECT " + auditColumns + ` FROM audit_events
	WHERE dossier_id IN (` + jsonIDs + `) AND kind IN (?, ?, ?, ?, ?, ?, ?, ?, ?) AND (
		kind IN (?, ?) OR
		kind = ? AND entity_id IN (SELECT p.id FROM probe_results p JOIN dossiers d ON d.id = p.dossier_id
			WHERE p.intent_rev = d.intent_rev AND p.delivery_sha256 = d.delivery_sha256) OR
		kind = ? AND json_extract(detail_json, '$.reason_code') = 'seen_by_l3' OR
		kind = ? AND substr(json_extract(detail_json, '$.reason_code'), 1, 15) = 'small_delivery_' OR
		kind = ? AND dossier_id IN (SELECT id FROM dossiers WHERE state = 'cancelled') OR
		kind IN (?, ?, ?) AND at > COALESCE((SELECT d.confirmed_at FROM dossiers d WHERE d.id = dossier_id), 0)
	) ORDER BY rowid`
	kinds := []any{domain.EventDefectReported, domain.EventDossierReopened, domain.EventProbeRecorded, domain.EventVerdictRecorded, domain.EventDossierTouched,
		domain.EventDossierStateChanged, domain.EventAskOpened, domain.EventAskAnswered, domain.EventAskWithdrawn}
	args := append([]any{jsonArray(ids)}, kinds...)
	return readList(ctx, r.tx, scanAudit, query, append(args, kinds...)...)
}

// PipelineScope narrows a finished item to its present round, if it has one.
type PipelineScope struct {
	ID          domain.ID       `json:"id"`
	Rev         domain.Revision `json:"rev"`
	Since       int64           `json:"since"`
	WorkersOnly bool            `json:"workers_only,omitempty"`
}

type PipelineRun struct {
	domain.Run
	Attempts int
}

// Keep the last run per stage, the preceding merge for a queued retry, and
// runs that can supply a probe or finding. The count includes omitted retries.
func (r *ledgerReader) PipelineRuns(ctx context.Context, scopes []PipelineScope) ([]PipelineRun, error) {
	const query = `WITH scopes AS (
		SELECT json_extract(value, '$.id') AS item,
			CAST(json_extract(value, '$.rev') AS BIGINT) AS rev,
			CAST(json_extract(value, '$.since') AS BIGINT) AS since,
			json_extract(value, '$.workers_only') IS NOT NULL AS workers_only
		FROM json_each(?, '$')
	), ranked AS (
		SELECT id, role, ended_at, workers_only,
			count(*) OVER (PARTITION BY dossier_id, role) AS attempts,
			row_number() OVER (PARTITION BY dossier_id, role ORDER BY queued_at DESC, id DESC) AS rank,
			max(id) OVER (PARTITION BY dossier_id, role) AS last_id
		FROM scopes JOIN runs ON dossier_id = item
		WHERE shadow_proposal_id IS NULL AND (NOT workers_only OR role = 'worker') AND (rev = 0 OR
			(intent_rev = rev AND (workers_only OR ended_at IS NULL OR queued_at >= since)))
	)
	SELECT r.id, dossier_id, r.role, runtime, model, model_tier, effort, node_id, lease_epoch,
		intent_rev, queued_at, leased_at, r.ended_at, outcome, attempts
	FROM ranked k JOIN runs r ON r.id = k.id
	WHERE rank = 1 OR workers_only AND rank = attempts OR k.ended_at IS NULL OR (rank = 2 AND k.role = 'merge')
		OR k.role = 'verifier' AND (k.last_id = r.id OR EXISTS (
			SELECT 1 FROM probe_results p WHERE p.dossier_id = r.dossier_id AND p.run_id = r.id))
		OR k.role = 'auditor' AND EXISTS (
			SELECT 1 FROM audit_findings f WHERE f.dossier_id = r.dossier_id AND f.auditor_run_id = r.id)
	ORDER BY r.id`
	return readList(ctx, r.tx, func(row scanner) (PipelineRun, error) {
		var p PipelineRun
		err := row.Scan(&p.ID, &p.DossierID, &p.Role, &p.Runtime, &p.Model, &p.ModelTier, &p.Effort,
			&p.NodeID, &p.LeaseEpoch, &p.IntentRev, timestampColumn{&p.QueuedAt}, timestampColumn{&p.LeasedAt},
			timestampColumn{&p.EndedAt}, &p.Outcome, &p.Attempts)
		return p, err
	}, query, jsonArray(scopes))
}
