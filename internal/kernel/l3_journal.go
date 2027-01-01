package kernel

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// L3JournalSet stores the next version of a member's journal artifact (SPEC §7.8, requirement
// 1): status vs goals, ordered todos, decisions/owner directions, and lessons, carried as the
// author's own structured text. Versions are append-only (K1, K3): the write
// compares the expected version with the current one and commits the successor, its audit
// row, and its outbox row in the same transaction.
func (s *service) L3JournalSet(ctx context.Context, actor domain.Principal, req L3JournalRequest) (domain.L3Journal, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.L3Journal{}, ErrForbidden
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion < 0 {
		return domain.L3Journal{}, invalid("expected_version is required and must be non-negative")
	}
	if !hasText(req.Content) {
		return domain.L3Journal{}, invalid("l3 journal set requires content")
	}
	return plannerWrite(ctx, s, actor, func(c command) (domain.L3Journal, error) {
		if req.Owner == domain.KnownMemberID || (req.Owner != "" && req.Owner != c.planner.MemberID) {
			return domain.L3Journal{}, ErrForbidden
		}
		return c.setL3Journal(c.planner.MemberID, req)
	})
}

func (c command) setL3Journal(owner domain.ID, req L3JournalRequest) (domain.L3Journal, error) {
	prior, err := c.tx.LatestL3Journal(c.ctx, owner)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return domain.L3Journal{}, err
	}
	if expected := *req.ExpectedVersion; expected != prior.Version {
		return domain.L3Journal{}, fmt.Errorf("%w: expected journal version %d, current version is %d (re-read with `teuet l3 journal show`)",
			store.ErrConflict, expected, prior.Version)
	}
	if req.Ready {
		if err := c.requireDestinations(owner, req.Content); err != nil {
			return domain.L3Journal{}, err
		}
	}
	h := domain.L3Journal{
		MemberID: owner, Version: prior.Version + 1, Content: req.Content, Ready: req.Ready,
		CreatedAt: c.at, CreatedBy: c.actor,
	}
	ev := c.event(domain.EventL3JournalSet, domain.EntityL3Journal, owner, nil)
	if err := c.tx.InsertL3Journal(c.ctx, h, ev); err != nil {
		return domain.L3Journal{}, err
	}
	return h, nil
}

// L3JournalShow returns a member's latest stored journal artifact, or ErrNotFound when none
// has ever been set (SPEC §7.8, requirement 1). The hosting node calls this
// to check readiness before completing a soft rotation (requirement 3).
func (s *service) L3JournalShow(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.L3Journal, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.L3Journal{}, ErrForbidden
	}
	owner = cmp.Or(owner, actor.ID)
	if owner == domain.KnownMemberID {
		return domain.L3Journal{}, ErrForbidden
	}
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.L3Journal, error) {
		if err := requireMayRead(ctx, r, actor, owner); err != nil {
			return domain.L3Journal{}, err
		}
		journal, err := r.LatestL3Journal(ctx, owner)
		if errors.Is(err, store.ErrNotFound) {
			return domain.L3Journal{}, fmt.Errorf("%w: no journal for %s (current version is 0)", err, owner)
		}
		return journal, err
	})
}
