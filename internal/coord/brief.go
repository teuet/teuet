package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// KeepBrief stores the brief of a self-contained run as an artifact and leaves only its hash on
// the queued event. The event holds the text itself when no store takes it unchanged.
func KeepBrief(ctx context.Context, tx store.Tx, objects cas.Store, ids domain.IDGenerator, queued *domain.AuditRow, brief string) error {
	var kept domain.Artifact
	if _, scan := cas.ScanContent(domain.ArtifactLog, []byte(brief)); objects != nil && scan == domain.ScanClean {
		// The run must be queued also when the store fails, so the error only picks the other place.
		kept, _ = objects.Put(ctx, domain.ArtifactLog, 1, "", []byte(brief))
	}
	if kept.SHA256 == "" {
		raw, err := json.Marshal(brief)
		queued.Detail.Changes = append(queued.Detail.Changes, domain.FieldChange{Field: "brief", After: raw})
		return err
	}
	queued.Detail.ArtifactHashes = []domain.Hash{kept.SHA256}
	if _, err := tx.Artifact(ctx, kept.SHA256); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return tx.InsertArtifact(ctx, kept, domain.AuditRow{
		EventID: ids.NewID(), Kind: domain.EventArtifactRecorded, EntityKind: domain.EntityArtifact, EntityID: domain.ID(kept.SHA256),
		DossierID: queued.DossierID, Actor: queued.Actor, At: queued.At,
		Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{kept.SHA256}},
	})
}

// KeptBrief reads a brief that KeepBrief stored.
func KeptBrief(ctx context.Context, objects cas.Store, hash domain.Hash) (string, error) {
	if objects == nil {
		return "", cas.ErrNotFound
	}
	content, err := objects.Get(ctx, hash)
	if err != nil {
		return "", err
	}
	header, _ := cas.Envelope(domain.ArtifactLog, 1, nil)
	body, ok := bytes.CutPrefix(content, header)
	if !ok || domain.SHA256Hex(content) != hash {
		return "", cas.ErrDigestMismatch
	}
	return string(body), nil
}
