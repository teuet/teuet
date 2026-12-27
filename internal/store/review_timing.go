package store

import (
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// ReviewDurations returns the latest measured item review rounds in milliseconds.
func (r *ledgerReader) ReviewDurations(ctx context.Context, from, before time.Time) ([]float64, error) {
	return readList(ctx, r.tx, func(row scanner) (float64, error) {
		var micros int64
		err := row.Scan(&micros)
		return float64(micros) / 1000, err
	}, `SELECT ended_at - leased_at FROM runs
		WHERE role = 'reviewer' AND dossier_id IS NOT NULL AND shadow_proposal_id IS NULL
		AND COALESCE(trigger_kind, '') NOT IN (?, ?) AND outcome = 'succeeded'
		AND ended_at > leased_at AND ended_at >= ? AND ended_at < ?
		ORDER BY ended_at DESC, id DESC LIMIT 30`,
		domain.TriggerDelivered, domain.TriggerRandomSample, from.UnixMicro(), before.UnixMicro())
}

// CheckDurations uses receipts whose intent still identifies the command that ran.
func (r *ledgerReader) CheckDurations(ctx context.Context, check domain.Check, from, before time.Time) ([]float64, error) {
	type sample struct {
		duration float64
		checks   []domain.Check
	}
	rows, err := readList(ctx, r.tx, func(row scanner) (sample, error) {
		var s sample
		err := row.Scan(&s.duration, jsonColumn{value: &s.checks})
		return s, err
	}, `SELECT p.duration_ms, d.acceptance_json FROM probe_results p
		JOIN dossiers d ON d.id = p.dossier_id AND d.intent_rev = p.intent_rev
		JOIN runs r ON r.id = p.run_id AND r.shadow_proposal_id IS NULL
		WHERE p.check_id = ? AND p.duration_ms >= 0 AND p.result IN ('pass', 'fail')
		AND p.recorded_at >= ? AND p.recorded_at < ?
		ORDER BY p.recorded_at DESC, p.id DESC LIMIT 100`, check.ID, from.UnixMicro(), before.UnixMicro())
	if err != nil {
		return nil, err
	}
	var durations []float64
	for _, row := range rows {
		if slices.ContainsFunc(row.checks, func(c domain.Check) bool {
			return c.ID == check.ID && c.Kind == check.Kind && c.Spec == check.Spec && c.FailOnBase == check.FailOnBase
		}) {
			durations = append(durations, row.duration)
			if len(durations) == 30 {
				break
			}
		}
	}
	return durations, nil
}
