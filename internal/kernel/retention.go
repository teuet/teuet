package kernel

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const artifactExpiryBatch = 16

// outboxRetention is how long a resuming consumer can catch up from the outbox (SPEC §11.2).
const outboxRetention = 30 * 24 * time.Hour

type artifactExpiry struct {
	lastSeen time.Time
	request  bool
}

func (s *service) updateArtifactExpiry(ctx context.Context, at time.Time) error {
	state, err := read(ctx, s.db, func(r store.Reader) (*expirySnapshot, error) {
		return readExpirySnapshot(ctx, r, at)
	})
	if err != nil {
		return err
	}
	// Sweep already flushed notifications after committing housekeeping.
	update := func(apply func(command) error) error {
		return s.db.Update(ctx, func(tx store.Tx) error {
			return apply(command{s: s, ctx: ctx, tx: tx, actor: l0, at: utc(s.clock.Now())})
		})
	}
	var hashes []domain.Hash
	if err := update(func(c command) error {
		if err := state.catchUp(ctx, c.tx); err != nil {
			return err
		}
		hashes = state.batch()
		for _, hash := range hashes {
			if !state.seen[hash].request {
				if err := c.artifactEvent(domain.EventArtifactExpiryRequested, hash, nil); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil || len(hashes) == 0 {
		return err
	}

	var deleteErr error
	err = update(func(c command) error {
		// The request is durable. Recheck new commitments with the writer
		// reserved through deletion, including references added after the request.
		if err := state.catchUp(ctx, c.tx); err != nil {
			return err
		}
		deleteCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		for _, hash := range hashes {
			if !state.seen[hash].request || !state.eligible(hash) {
				continue
			}
			if err := s.cfg.CAS.Delete(deleteCtx, hash); err != nil {
				deleteErr = errors.Join(deleteErr, err)
				if deleteCtx.Err() != nil {
					break
				}
				continue
			}
			if err := c.artifactEvent(domain.EventArtifactExpired, hash, nil); err != nil {
				return err
			}
		}
		return nil
	})
	return errors.Join(err, deleteErr)
}

// batch merges the previously eligible hashes with the hashes affected by
// the tail. At most one batch of unchanged entries can survive the merge.
func (e *expirySnapshot) batch() []domain.Hash {
	var hashes []domain.Hash
	for _, hash := range e.ready {
		if !e.dirty[hash] {
			hashes = append(hashes, hash)
		}
		if len(hashes) == artifactExpiryBatch {
			break
		}
	}
	for hash := range e.dirty {
		if e.eligible(hash) {
			hashes = append(hashes, hash)
		}
	}
	slices.Sort(hashes)
	return hashes[:min(len(hashes), artifactExpiryBatch)]
}
