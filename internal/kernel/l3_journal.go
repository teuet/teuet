package kernel

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// resolveL3Owner resolves the member an L3-scoped read or write is for: the explicit owner
// when given, else the acting human directly, or — for an L3/headless-L3 principal — the
// member its current token names (SPEC §7.6, §8.3). `l3 brief` and `l3
// journal` share this so every L3-scoped call agrees on whose record it is.
func resolveL3Owner(ctx context.Context, r store.Reader, actor domain.Principal, owner domain.ID, at time.Time) (domain.ID, error) {
	if owner != "" {
		return owner, nil
	}
	owner = actor.ID
	if actor.Kind != domain.PrincipalL3 {
		return owner, nil
	}
	tokens, err := r.Tokens(ctx, nil)
	if err != nil {
		return "", err
	}
	for _, token := range tokens {
		if token.Principal != actor {
			continue
		}
		if credentialActive(token.CreatedAt, token.ExpiresAt, token.RevokedAt, at) {
			return token.Owner, nil
		}
		// A known principal cannot fall back to its own ID after revocation.
		owner = ""
	}
	if owner == "" {
		return "", ErrForbidden
	}
	return owner, nil
}

// L3JournalSet stores the next version of a member's journal artifact (SPEC §8.3, requirement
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
// has ever been set (SPEC §8.3, requirement 1). The hosting node calls this
// to check readiness before completing a soft rotation (requirement 3).
func (s *service) L3JournalShow(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.L3Journal, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.L3Journal{}, ErrForbidden
	}
	at := utc(s.clock.Now())
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.L3Journal, error) {
		resolved, err := resolveL3Owner(ctx, r, actor, owner, at)
		if err != nil {
			return domain.L3Journal{}, err
		}
		if resolved == domain.KnownMemberID {
			return domain.L3Journal{}, ErrForbidden
		}
		journal, err := r.LatestL3Journal(ctx, resolved)
		if errors.Is(err, store.ErrNotFound) {
			return domain.L3Journal{}, fmt.Errorf("%w: no journal for %s (current version is 0)", err, resolved)
		}
		return journal, err
	})
}
