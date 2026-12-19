package kernel

import (
	"bytes"
	"context"
	"fmt"
	"strconv"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// RecordArtifactScanBlocked records a rejection observed by a trusted CAS caller.
func (s *service) RecordArtifactScanBlocked(ctx context.Context, hash domain.Hash) error {
	if !validHash(hash) {
		return invalid("invalid artifact hash")
	}
	return s.update(ctx, l0, func(c command) error {
		return c.artifactEvent(domain.EventArtifactScanBlocked, hash, nil)
	})
}

func (c command) artifactEvent(kind domain.EventKind, hash domain.Hash, dossier *domain.ID) error {
	ev := c.event(kind, domain.EntityArtifact, domain.ID(hash), dossier)
	ev.Detail.ArtifactHashes = []domain.Hash{hash}
	return c.tx.AppendEvent(c.ctx, ev)
}

func (s *service) ArtifactContent(ctx context.Context, sha256 domain.Hash) (domain.Artifact, []byte, error) {
	if !validHash(sha256) {
		return domain.Artifact{}, nil, invalid("invalid artifact hash")
	}
	if s.cfg.CAS == nil {
		return domain.Artifact{}, nil, fmt.Errorf("%w: CAS is unavailable", cas.ErrNotFound)
	}
	artifact, err := read(ctx, s.viewDB(), func(r store.Reader) (domain.Artifact, error) {
		return r.Artifact(ctx, sha256)
	})
	if err != nil {
		return domain.Artifact{}, nil, err
	}
	if err := validateArtifact(artifact); err != nil {
		return domain.Artifact{}, nil, err
	}
	content, err := s.cfg.CAS.Get(ctx, sha256)
	if err != nil {
		return domain.Artifact{}, nil, err
	}
	header := []byte(string(artifact.Type) + "\x00" + strconv.Itoa(artifact.SchemaVer) + "\x00")
	body, ok := bytes.CutPrefix(content, header)
	if !ok || domain.SHA256Hex(content) != sha256 || int64(len(content)) != artifact.Size {
		return domain.Artifact{}, nil, cas.ErrDigestMismatch
	}
	return artifact, []byte(redact(string(body))), nil
}
