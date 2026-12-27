package store

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// ArtifactAuditRow is the part of an audit event used by CAS retention.
type ArtifactAuditRow struct {
	Cursor     int64
	EventID    domain.ID
	Kind       domain.EventKind
	EntityKind domain.EntityKind
	EntityID   domain.ID
	DossierID  *domain.ID
	DossierRev *domain.Revision
	At         time.Time
	Hashes     []domain.Hash
	Terminal   bool
}

func (r *ledgerReader) ArtifactAuditCursor(ctx context.Context) (int64, error) {
	return readOne(ctx, r.tx, scanCursor, "SELECT COALESCE(MAX(rowid), 0) FROM audit_events")
}

func (r *ledgerReader) ArtifactAudit(ctx context.Context, after *int64) ([]ArtifactAuditRow, error) {
	const hashes = "detail_json LIKE '%\"artifact_hashes\"%'"
	const states = "(dossier_rev IS NOT NULL AND detail_json LIKE '%\"state\"%')"
	const relevant = "(" + hashes + " OR " + states + ")"
	query := "SELECT rowid, event_id, kind, entity_kind, entity_id, dossier_id, dossier_rev, at, " +
		"CASE WHEN " + relevant + " THEN detail_json END FROM audit_events"
	// The initial scan needs only reference and lifecycle events. The tail also
	// reports mutations to the records that own holds.
	if after == nil {
		return readList(ctx, r.tx, scanArtifactAudit, query+" WHERE ("+relevant+" OR entity_kind = 'artifact') ORDER BY rowid")
	}
	return readList(ctx, r.tx, scanArtifactAudit, query+" WHERE rowid > ? ORDER BY rowid", *after)
}

func scanArtifactAudit(row scanner) (ArtifactAuditRow, error) {
	var a ArtifactAuditRow
	var detail struct {
		Hashes  []domain.Hash        `json:"artifact_hashes"`
		Changes []domain.FieldChange `json:"changes"`
	}
	err := row.Scan(&a.Cursor, &a.EventID, &a.Kind, &a.EntityKind, &a.EntityID, &a.DossierID, &a.DossierRev,
		timestampColumn{&a.At}, jsonColumn{value: &detail, nullable: true})
	a.Hashes = detail.Hashes
	if a.DossierRev != nil {
		for _, change := range detail.Changes {
			a.Terminal = a.Terminal || (change.Field == "state" && (string(change.After) == `"cancelled"` || string(change.After) == `"confirmed"`))
		}
	}
	return a, err
}

func (r *ledgerReader) GenomeVersionByLabel(ctx context.Context, label string) (domain.GenomeVersion, error) {
	return readOne(ctx, r.tx, scanGenomeVersion, "SELECT "+genomeVersionColumns+" FROM genome_versions WHERE label = ?", label)
}
