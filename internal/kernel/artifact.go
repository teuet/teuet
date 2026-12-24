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
			if upstream, err := upstreamFile(ctx, r, *run.DossierID, sha256); upstream || err != nil {
				return upstream, err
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

// upstreamFile reports whether the artifact is a bundle, or a file, that a direct upstream item
// delivered. Its logs stay with the upstream item.
func upstreamFile(ctx context.Context, r store.Reader, item domain.ID, sha256 domain.Hash) (bool, error) {
	d, err := r.Dossier(ctx, item)
	if err != nil {
		return false, err
	}
	for _, id := range d.DependsOn {
		links, err := r.ArtifactLinks(ctx, id)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(links, func(link domain.ArtifactLink) bool { return link.ArtifactSHA256 == sha256 }) {
			art, err := r.Artifact(ctx, sha256)
			return art.Type == domain.ArtifactBundle || art.Type == domain.ArtifactOther, err
		}
	}
	return false, nil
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
	artifact, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.Artifact, error) {
		return r.Artifact(ctx, sha256)
	})
	if err != nil {
		return domain.Artifact{}, nil, err
	}
	if err := validateArtifact(artifact); err != nil {
		return domain.Artifact{}, nil, err
	}
	body, err := storedBody(ctx, s.cfg.CAS, artifact)
	if err != nil {
		return domain.Artifact{}, nil, err
	}
	return artifact, body, nil
}

// storedBody reads the content of a validated artifact without its envelope, and checks it.
func storedBody(ctx context.Context, objects cas.Store, artifact domain.Artifact) ([]byte, error) {
	content, err := objects.Get(ctx, artifact.SHA256)
	if err != nil {
		return nil, err
	}
	header := []byte(string(artifact.Type) + "\x00" + strconv.Itoa(artifact.SchemaVer) + "\x00")
	body, ok := bytes.CutPrefix(content, header)
	if !ok || domain.SHA256Hex(content) != artifact.SHA256 || int64(len(content)) != artifact.Size {
		return nil, cas.ErrDigestMismatch
	}
	return body, nil
}
