package store

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TokenWasteRuns reads finished runs in (baseline, end] and earlier rounds of items
// with leased runs in (day, end]. Both reads start from indexed time ranges.
func (r *ledgerReader) TokenWasteRuns(ctx context.Context, baseline, day, end time.Time) ([]domain.Run, error) {
	return readList(ctx, r.tx, scanRun, "SELECT "+runColumns+` FROM runs WHERE ended_at > ? AND ended_at <= ?
		UNION ALL SELECT `+runColumns+` FROM runs WHERE ended_at <= ? AND dossier_id IN (
			SELECT dossier_id FROM runs WHERE ended_at > ? AND ended_at <= ? AND leased_at IS NOT NULL)
		ORDER BY id`, baseline.UnixMicro(), end.UnixMicro(), baseline.UnixMicro(), day.UnixMicro(), end.UnixMicro())
}

func (r *ledgerReader) DossiersByID(ctx context.Context, ids []domain.ID) ([]domain.Dossier, error) {
	return readList(ctx, r.tx, scanDossier, withMembers("dossiers", dossierColumns, dependencies, mergeDependencies)+
		" WHERE id IN ("+jsonIDs+") ORDER BY id", jsonArray(ids))
}

// LatestAlertsByRoot reads the most recent alert for each root with the given prefix.
func (r *ledgerReader) LatestAlertsByRoot(ctx context.Context, prefix string) ([]domain.Alert, error) {
	return readList(ctx, r.tx, scanAlert, `WITH RECURSIVE roots(root) AS (
		SELECT MIN(root_cause_key) FROM alerts WHERE root_cause_key >= ? AND root_cause_key < ?
		UNION ALL
		SELECT (SELECT MIN(root_cause_key) FROM alerts WHERE root_cause_key > roots.root AND root_cause_key < ?)
		FROM roots WHERE root IS NOT NULL
	)
	`+withMembers("alerts", alertColumns, alertMembers)+` WHERE id IN (
		SELECT (SELECT id FROM alerts WHERE root_cause_key = roots.root ORDER BY opened_at DESC, id DESC LIMIT 1)
		FROM roots WHERE root IS NOT NULL) ORDER BY id`, prefix, prefix+"\x7f", prefix+"\x7f")
}

func (r *ledgerReader) AcceptedShareAlert(ctx context.Context, root, cause string) (domain.Alert, error) {
	return readOne(ctx, r.tx, scanAlert, withMembers("alerts", alertColumns, alertMembers)+
		` WHERE state = 'resolved' AND json_extract(answer, '$.option') = 'accepted'
		AND root_cause_key = ? AND json_extract(answer, '$.cause') = ?
		ORDER BY opened_at DESC, id DESC LIMIT 1`, root, cause)
}
