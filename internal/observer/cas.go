package observer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

func (g *gitObserver) writeEnvelope(oid string) (domain.Artifact, error) {
	if !domain.ValidOID(oid) {
		return domain.Artifact{}, errors.New("invalid commit ID for CAS envelope")
	}
	content, digest := cas.Envelope(domain.ArtifactCommit, 1, []byte(oid+"\n"))
	path := filepath.Join(g.casRoot, string(digest))
	if err := PutCAS(path, content); err != nil {
		return domain.Artifact{}, fmt.Errorf("store commit envelope: %w", err)
	}
	return domain.Artifact{
		SHA256:         digest,
		Type:           domain.ArtifactCommit,
		SchemaVer:      1,
		CASRef:         "cas:sha256:" + string(digest),
		Size:           int64(len(content)),
		RetentionClass: "evidence",
		SecretScan:     domain.ScanClean,
	}, nil
}

// PutCAS publishes content at its digest path in an existing CAS directory.
// A matching file makes a retry succeed. A mismatching file is left intact.
func PutCAS(path string, content []byte) error {
	_, err := cas.PublishLocalFile(path, content)
	switch {
	case errors.Is(err, cas.ErrInvalidRef):
		return errors.New("invalid file at CAS digest")
	case errors.Is(err, cas.ErrDigestMismatch):
		return errors.New("CAS content does not match its digest")
	default:
		return err
	}
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
