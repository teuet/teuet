package kernel

import (
	"context"
	"errors"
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
		if token.Principal == actor && credentialActive(token.CreatedAt, token.ExpiresAt, token.RevokedAt, at) {
			return token.Owner, nil
		}
	}
	return owner, nil
}

// L3JournalSet stores the next version of a member's journal artifact (SPEC §8.3, requirement
// 1): status vs goals, ordered todos, decisions/owner directions, and lessons, carried as the
// author's own opaque-ish structured text. Versions are append-only (K1, K3): the write reads
// the member's current latest version and commits the next one, its audit row, and its
// outbox row in the same transaction.
func (s *service) L3JournalSet(ctx context.Context, actor domain.Principal, req L3JournalRequest) (domain.L3Journal, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.L3Journal{}, ErrForbidden
	}
	if !hasText(req.Content) {
		return domain.L3Journal{}, invalid("l3 journal set requires content")
	}
	at := utc(s.clock.Now())
	owner, err := read(ctx, s.viewDB(), func(r store.Reader) (domain.ID, error) {
		// A caller may only ever write its own journal (K1-adjacent: no member writes
		// another's judgment): resolve the caller's own identity first, and reject an
		// explicit --owner that names someone else, l0 excepted.
		self, err := resolveL3Owner(ctx, r, actor, "", at)
		if err != nil {
			return "", err
		}
		if req.Owner != "" && req.Owner != self && actor != l0 {
			return "", ErrForbidden
		}
		return resolveL3Owner(ctx, r, actor, req.Owner, at)
	})
	if err != nil {
		return domain.L3Journal{}, err
	}
	if !hasText(string(owner)) {
		return domain.L3Journal{}, invalid("l3 journal set requires an owner")
	}
	return write(ctx, s, actor, func(c command) (domain.L3Journal, error) {
		return c.setL3Journal(owner, req)
	})
}

func (c command) setL3Journal(owner domain.ID, req L3JournalRequest) (domain.L3Journal, error) {
	version := 1
	prior, err := c.tx.LatestL3Journal(c.ctx, owner)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return domain.L3Journal{}, err
	default:
		version = prior.Version + 1
	}
	h := domain.L3Journal{
		MemberID: owner, Version: version, Content: req.Content, Ready: req.Ready,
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
		return r.LatestL3Journal(ctx, resolved)
	})
}
