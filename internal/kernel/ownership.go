package kernel

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

// mayChangeItem reports whether c.actor may change an item owned by owner (SPEC §7.1).
// Allowed: the owner; the supervisor whose active token belongs to that owner;
// L2 (a coordinator run, within its existing shard/lease limits) and L0.
func (c command) mayChangeItem(owner domain.ID) (bool, error) {
	if c.actor == l0 || c.actor.Kind == domain.PrincipalRun {
		return true, nil
	}
	if c.actor.Kind == domain.PrincipalHuman {
		return c.actor.ID == owner, nil
	}
	if c.actor.Kind == domain.PrincipalL3 {
		tokens, err := c.tx.Tokens(c.ctx, &owner)
		if err != nil {
			return false, err
		}
		for _, tok := range tokens {
			if tok.Principal == c.actor && tok.Owner == owner &&
				credentialActive(tok.CreatedAt, tok.ExpiresAt, tok.RevokedAt, c.at) {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

func (c command) requireMayChangeItem(owner domain.ID) error {
	ok, err := c.mayChangeItem(owner)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: owned by %s; ask them with `teuet ask request --to %s --goal \"...\"`", ErrForbidden, owner, owner)
	}
	return nil
}

// hasSupervisor reports whether owner has an active supervisor (an active L3 token or hosted L3 lease).
func (c command) hasSupervisor(owner domain.ID) (bool, error) {
	tokens, err := c.tx.Tokens(c.ctx, &owner)
	if err != nil {
		return false, err
	}
	for _, tok := range tokens {
		if tok.Principal.Kind == domain.PrincipalL3 && tok.Owner == owner &&
			credentialActive(tok.CreatedAt, tok.ExpiresAt, tok.RevokedAt, c.at) {
			return true, nil
		}
	}
	lease, err := c.tx.HostedL3Lease(c.ctx, owner)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	return err == nil && lease.Mode == domain.L3Hosted, nil
}

func (c command) notifyMember(memberID domain.ID, entityKind domain.EntityKind, entityID domain.ID, dossierID *domain.ID, message string) error {
	if c.s.cfg.Notifier == nil {
		return nil
	}
	member, err := c.notificationMember(memberID)
	if err != nil {
		return err
	}
	quiet, err := memberInQuietHours(member, c.at)
	if err != nil || quiet {
		return err
	}
	ev := c.event(domain.EventInboxPushRequested, entityKind, entityID, dossierID)
	return inbox.QueuePush(c.ctx, c.tx, ev, domain.InboxP1, message, member.ID)
}

// TransferDossier gives an item to another team member (SPEC §7.1).
// Only a person may do it: the owner, or any human member when the owner is no longer in the team.
// The item, its runs and its evidence stay as they are; open questions move to the new owner;
// the new owner and their supervisor are told.
func (s *service) TransferDossier(ctx context.Context, actor domain.Principal, id, to domain.ID, reason string) (domain.Dossier, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.Dossier{}, ErrForbidden
	}
	if !memberID(to) {
		return domain.Dossier{}, invalid("transfer requires a target member")
	}
	reason, _ = domain.RedactText(strings.TrimSpace(reason))
	if reason == "" {
		return domain.Dossier{}, invalid("transfer requires a reason")
	}
	return write(ctx, s, actor, func(c command) (domain.Dossier, error) {
		d, err := c.tx.Dossier(ctx, id)
		if err != nil {
			return domain.Dossier{}, err
		}
		if actor.ID != d.Owner {
			_, ownerErr := c.tx.TeamMember(ctx, d.Owner)
			if ownerErr == nil {
				return domain.Dossier{}, ErrForbidden
			}
			if !errors.Is(ownerErr, store.ErrNotFound) {
				return domain.Dossier{}, ownerErr
			}
			if _, err := c.tx.TeamMember(ctx, actor.ID); errors.Is(err, store.ErrNotFound) {
				return domain.Dossier{}, ErrForbidden
			} else if err != nil {
				return domain.Dossier{}, err
			}
		}
		if _, err := c.tx.TeamMember(ctx, to); errors.Is(err, store.ErrNotFound) {
			return domain.Dossier{}, invalid("target member is not in the team")
		} else if err != nil {
			return domain.Dossier{}, err
		}
		if d.Owner == to {
			return d, nil
		}
		next := d
		next.Owner = to
		detail := domain.EventDetail{
			ReasonCode: reason,
			RelatedIDs: []domain.ID{d.Owner, to},
		}
		next, err = c.save(d, next, domain.EventDossierTransferred, detail)
		if err != nil {
			return domain.Dossier{}, err
		}
		asks, err := c.tx.Asks(ctx, &d.ID)
		if err != nil {
			return domain.Dossier{}, err
		}
		for _, a := range asks {
			if a.State != domain.AskOpen || a.Addressee != d.Owner {
				continue
			}
			moved := a
			moved.Addressee = to
			ev := c.event(domain.EventDossierTransferred, domain.EntityAsk, a.ID, &d.ID)
			ev.Detail.ReasonCode = reason
			ev.Detail.RelatedIDs = []domain.ID{d.Owner, to}
			if err := c.tx.UpdateAsk(ctx, domain.AskOpen, moved, ev); err != nil {
				return domain.Dossier{}, err
			}
		}
		msg := fmt.Sprintf("Item %s transferred to you by %s: %s", next.Handle.Handle, actor.ID, reason)
		if err := c.notifyMember(to, domain.EntityDossier, next.ID, &next.ID, msg); err != nil {
			return domain.Dossier{}, err
		}
		return next, nil
	})
}
