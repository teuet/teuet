package store

import (
	"context"

	"github.com/teuet/teuet/internal/domain"
)

// Queue order determines rework. Evidence can also carry hashes, and a
// delivery manifest can be attached to another event with the same hash.
func (r *ledgerReader) metricAudit(ctx context.Context, filter AuditFilter) ([]domain.AuditRow, error) {
	window, bounds := timePredicate("TRUE", nil, "at", filter.Window)
	fields := `event_id, kind, entity_kind, entity_id, dossier_id, actor_kind, at,
 CASE
 WHEN kind IN ('dossier.state_changed','hosted_l3.token_usage','side_effect.committed') THEN detail_json
 WHEN ` + window + ` AND (entity_kind = 'alert' OR kind IN ('dossier.steered','dossier.intent_revised',
      'run.revoked','rule.applied','l2.decision') OR ` + metricFlags + `) THEN detail_json
 WHEN kind IN ('run.queued','run.failover') THEN NULL
 WHEN detail_json LIKE '%"repo_deliveries"%' AND json_extract(detail_json, '$.artifact_hashes') IS NOT NULL THEN detail_json
 ELSE '{"artifact_hashes":' || json_extract(detail_json, '$.artifact_hashes') || '}'
 END`
	query, args := auditSelection(filter, r.tx.postgres, fields, "")
	return readList(ctx, r.tx, func(row scanner) (domain.AuditRow, error) {
		var d domain.AuditRow
		err := row.Scan(&d.EventID, &d.Kind, &d.EntityKind, &d.EntityID, &d.DossierID, &d.Actor.Kind,
			timestampColumn{&d.At}, jsonColumn{value: &d.Detail, nullable: true})
		return d, err
	}, query, append(bounds, args...)...)
}

// The report needs the full item population for history, ownership and landing
// status. It never needs the acceptance, attempt or dependency documents.
func (r *ledgerReader) MetricDossiers(ctx context.Context) ([]domain.Dossier, error) {
	return readList(ctx, r.tx, func(row scanner) (domain.Dossier, error) {
		var d domain.Dossier
		var delivery *domain.Hash
		err := row.Scan(&d.ID, &d.Owner, &d.Handle.Handle, &d.Intent.Title, &d.Intent.Goal,
			&d.State, &d.FoldedInto, &d.ComplexityTier, textColumn(&d.TaskType),
			timestampColumn{&d.CreatedAt}, timestampColumn{&d.ConfirmedAt}, &d.ConfirmBasis, &delivery)
		if delivery != nil {
			d.Delivery = &domain.Delivery{ArtifactSHA256: *delivery}
		}
		return d, err
	}, `SELECT id, owner, handle, intent_title, CASE WHEN intent_title = '' THEN intent_goal ELSE '' END, state, folded_into, complexity_tier,
		task_type, created_at, confirmed_at, confirm_basis, delivery_sha256 FROM dossiers ORDER BY id`)
}

// Confirmed cohorts and historical tier medians use whole items. Today's waste
// also needs earlier rounds of each item to number them and identify repeats.
func (r *ledgerReader) MetricRuns(ctx context.Context, window domain.TimeRange, history []domain.ID, waste domain.TimeRange) ([]domain.Run, error) {
	query := `SELECT id, dossier_id, role, runtime, model, effort, node_id, intent_rev,
		tokens, cost, cost_basis, queued_at, leased_at, ended_at, outcome, provenance,
		shadow_proposal_id, trigger_kind, input_tokens, cache_write_tokens, cache_read_tokens,
		output_tokens, turns, cause, tokens_before_first_write, step_usage FROM runs`
	var args []any
	if !window.From.IsZero() || !window.To.IsZero() {
		query += " WHERE dossier_id IN (" + jsonIDs + ") OR "
		args = append(args, jsonArray(history))
		if !window.From.IsZero() || !window.To.IsZero() && waste.To.After(window.To) {
			query += `dossier_id IN (SELECT dossier_id FROM runs WHERE ended_at >= ? AND ended_at < ? AND leased_at IS NOT NULL) OR `
			args = append(args, auditBound(waste.From), auditBound(waste.To))
		}
		query += "(TRUE"
		if !window.From.IsZero() {
			query += " AND (ended_at IS NULL OR ended_at >= ?)"
			args = append(args, auditBound(window.From))
		}
		if !window.To.IsZero() {
			query += " AND (queued_at < ? OR ended_at < ?)"
			args = append(args, auditBound(window.To), auditBound(window.To))
		}
		query += ")"
	}
	return readList(ctx, r.tx, func(row scanner) (domain.Run, error) {
		var run domain.Run
		err := row.Scan(&run.ID, &run.DossierID, &run.Role, &run.Runtime, &run.Model, &run.Effort, &run.NodeID, &run.IntentRev,
			&run.Tokens, &run.Cost, &run.CostBasis, timestampColumn{&run.QueuedAt}, timestampColumn{&run.LeasedAt},
			timestampColumn{&run.EndedAt}, &run.Outcome, &run.Provenance, &run.ShadowProposalID, textColumn(&run.TriggerKind),
			&run.Input, &run.CacheWrite, &run.CacheRead, &run.Output, &run.Turns, textColumn(&run.Cause),
			&run.TokensBeforeFirstWrite, jsonColumn{value: &run.StepUsage, nullable: true})
		return run.Classified(), err
	}, query+" ORDER BY id", args...)
}
