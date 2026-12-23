package kernel

import (
	"bytes"
	"context"
	"fmt"
	"slices"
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

func (s *service) NodeArtifact(ctx context.Context, actor domain.Principal, sha256 domain.Hash) ([]byte, error) {
	if actor.Kind != domain.PrincipalNode {
		return nil, ErrForbidden
	}
	if s.cfg.CAS == nil {
		return nil, fmt.Errorf("%w: CAS is unavailable", cas.ErrNotFound)
	}
	leased, err := read(ctx, s.db, func(r store.Reader) (bool, error) {
		runs, err := r.ActiveRuns(ctx)
		if err != nil {
			return false, err
		}
		at := s.clock.Now()
		for _, run := range runs {
			if run.NodeID != actor.ID || run.DossierID == nil || run.LeaseExpiresAt == nil || leaseExpired(run, at) {
				continue
			}
			links, err := r.ArtifactLinks(ctx, *run.DossierID)
			if err != nil {
				return false, err
			}
			if slices.ContainsFunc(links, func(link domain.ArtifactLink) bool { return link.ArtifactSHA256 == sha256 }) {
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if !leased {
		return nil, ErrForbidden
	}
	return s.cfg.CAS.Get(ctx, sha256)
}

func (s *service) ArtifactContent(ctx context.Context, sha256 domain.Hash) (domain.Artifact, []byte, error) {
	artifact, body, err := s.artifactBody(ctx, sha256)
	if err != nil {
		return domain.Artifact{}, nil, err
	}
	return artifact, []byte(redact(string(body))), nil
}

// artifactBody reads and checks an artifact. The caller redacts what it shows of it.
func (s *service) artifactBody(ctx context.Context, sha256 domain.Hash) (domain.Artifact, []byte, error) {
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
	return artifact, body, nil
}
