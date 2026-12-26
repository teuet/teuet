package kernel

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

const digestPeriodExpired = "period_expired"

func (c command) queueAlertPush(alert domain.Alert) error {
	if alert.Kind == domain.AlertNodeLost {
		return c.queueP1Push(domain.EntityAlert, alert.ID, nil, alert.Addressee, alert.Message)
	}
	return c.queueP0Push(domain.EntityAlert, alert.ID, domain.FirstIDPtr(alert.DossierIDs),
		alert.Addressee, alert.Tier, alert.Message)
}

func (c command) queueP1Push(kind domain.EntityKind, id domain.ID, dossierID *domain.ID, addressee domain.ID, message string) error {
	if c.s.cfg.Notifier == nil {
		return nil
	}
	member, err := c.notificationMember(addressee)
	if err != nil {
		return err
	}
	quiet, err := memberInQuietHours(member, c.at)
	if err != nil || quiet {
		return err
	}
	ev := c.event(domain.EventInboxPushRequested, kind, id, dossierID)
	return inbox.QueuePush(c.ctx, c.tx, ev, domain.InboxP1, message, member.ID)
}

func (c command) notificationMember(addressee domain.ID) (domain.TeamMember, error) {
	member, err := c.tx.TeamMember(c.ctx, addressee)
	if errors.Is(err, store.ErrNotFound) {
		if addressee == c.s.cfg.LocalOwner {
			member.ID = addressee
		}
		return member, nil
	}
	return member, err
}

func (c command) queueP0Push(kind domain.EntityKind, id domain.ID, dossierID *domain.ID, addressee domain.ID, tier domain.InboxTier, message string) error {
	if tier != domain.InboxP0 || c.s.cfg.Notifier == nil {
		return nil
	}
	ev := c.event(domain.EventInboxPushRequested, kind, id, dossierID)
	member, err := c.notificationMember(addressee)
	if err != nil {
		return err
	}
	if err := inbox.QueuePush(c.ctx, c.tx, ev, tier, message, member.ID); err != nil {
		return err
	}
	return c.copyP0ToDeputy(kind, id, dossierID, member, message)
}

// copyP0ToDeputy additionally pushes a P0 item to addressee's deputy (TeamMember.DeputyID), unless
// the deputy's own quiet hours, evaluated in the deputy's own local time, are active right now.
// P0 pushes to addressee always ignore quiet hours; only this deputy copy is gated, because the
// point of a deputy is to stand in for a member who may not see the alert soon (SPEC §7.6-§7.7).
// A member with no deputy, or an unregistered deputy (defaults to UTC, never quiet), is unaffected
// or copied respectively. entityID is suffixed so this second push is never deduplicated against,
// or mistaken for, the addressee's own push of the same underlying entity.
func (c command) copyP0ToDeputy(entityKind domain.EntityKind, entityID domain.ID, dossierID *domain.ID, member domain.TeamMember, message string) error {
	if member.DeputyID == nil {
		return nil
	}
	deputy, err := c.tx.TeamMember(c.ctx, *member.DeputyID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	quiet, err := memberInQuietHours(deputy, c.at)
	if err != nil {
		return err
	}
	if quiet {
		return nil
	}
	ev := c.event(domain.EventInboxPushRequested, entityKind, entityID+":deputy:"+*member.DeputyID, dossierID)
	return inbox.QueuePush(c.ctx, c.tx, ev, domain.InboxP0, fmt.Sprintf("%s (deputy copy for %s)", message, member.ID), *member.DeputyID)
}

func (s *service) flushNotifications(ctx context.Context) {
	if s.cfg.Notifier == nil || !s.notifications.TryLock() {
		return
	}
	defer s.notifications.Unlock()
	at := utc(s.clock.Now())
	type pending struct {
		rows    []domain.AuditRow
		expired map[domain.ID]bool
	}
	state, err := read(ctx, s.db, func(r store.Reader) (pending, error) {
		rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{
			domain.EventInboxPushRequested, domain.EventInboxPushed, domain.EventInboxPushFailed,
		}})
		if err != nil {
			return pending{}, err
		}
		digests, err := r.Digests(ctx, "")
		if err != nil {
			return pending{}, err
		}
		expired := make(map[domain.ID]bool)
		for _, d := range digests {
			if d.Delivered {
				continue
			}
			over, err := digestPeriodOver(ctx, r, d, at)
			if err != nil {
				return pending{}, err
			}
			if over {
				expired[d.ID] = true
			}
		}
		return pending{rows: rows, expired: expired}, nil
	})
	if err != nil {
		return
	}
	accepted := make(map[domain.ID]bool)
	failed := make(map[domain.ID]string)
	for _, row := range state.rows {
		for _, id := range row.Detail.RelatedIDs {
			switch row.Kind {
			case domain.EventInboxPushed:
				accepted[id] = true
			case domain.EventInboxPushFailed:
				failed[id] = row.Detail.ReasonCode
			}
		}
	}
	for _, row := range state.rows {
		if row.Kind != domain.EventInboxPushRequested || accepted[row.EventID] {
			continue
		}
		digest := row.EntityKind == domain.EntityDigest
		if digest && failed[row.EventID] == digestPeriodExpired {
			continue
		}
		if digest && state.expired[row.EntityID] {
			_ = s.acknowledgePush(ctx, row, false, digestPeriodExpired)
			continue
		}
		delivery, cancel := context.WithTimeout(ctx, 5*time.Second)
		ok, reason := inbox.SendPush(delivery, s.cfg.Notifier, row)
		cancel()
		if ok || ((digest || row.Detail.ReasonCode == string(domain.InboxP0)) && failed[row.EventID] != reason) {
			// The originating command has committed. A failed acknowledgement leaves
			// the same delivery ID pending for retry.
			_ = s.acknowledgePush(ctx, row, ok, reason)
		}
	}
}

func digestPeriodOver(ctx context.Context, r store.Reader, d domain.Digest, at time.Time) (bool, error) {
	var current string
	switch d.Kind {
	case domain.DigestRelayedDaily:
		current = at.Format("2006-01-02")
	case inbox.DigestDaily, inbox.DigestP1Batch:
		member, err := r.TeamMember(ctx, d.Addressee)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
		if d.Kind == inbox.DigestDaily {
			current, err = memberDailyPeriodKey(member, at)
		} else {
			current, err = memberP1BatchPeriodKey(member, at)
		}
		if err != nil {
			return false, err
		}
	default:
		return false, nil
	}
	return d.PeriodKey < current, nil
}

func (s *service) acknowledgePush(ctx context.Context, request domain.AuditRow, accepted bool, reason string) error {
	return s.db.Update(ctx, func(tx store.Tx) error {
		c := command{s: s, ctx: ctx, tx: tx, actor: l0, at: utc(s.clock.Now())}
		kind := domain.EventInboxPushFailed
		if accepted {
			kind = domain.EventInboxPushed
		}
		ev := c.event(kind, request.EntityKind, request.EntityID, request.DossierID)
		ev.Detail.RelatedIDs = []domain.ID{request.EventID}
		ev.Detail.ReasonCode = reason
		if request.EntityKind == domain.EntityDigest {
			return tx.UpdateDigestDelivery(ctx, request.EntityID, accepted, reason, ev)
		}
		return tx.AppendEvent(ctx, ev)
	})
}
