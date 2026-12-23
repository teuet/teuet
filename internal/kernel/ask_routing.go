package kernel

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

const supervisorAskWindow = 4 * time.Hour

func supervisorQuestion(a domain.Ask) bool {
	return a.State == domain.AskOpen && a.Kind == domain.AskProductTradeoff && a.Tier != domain.InboxP0 &&
		(isEscalated(a.RootCauseKey) || slices.ContainsFunc([]string{
			domain.PostMergeRegressionAskPrefix, domain.ReworkCapAskPrefix,
			mergeRetryLimitAskPrefix, domain.ConsolidateIntentAskPrefix,
		}, func(prefix string) bool { return strings.HasPrefix(a.RootCauseKey, prefix) }))
}

// routeAsks projects delivery without changing the owner, deadlines or answer permissions.
func routeAsks(ctx context.Context, r store.Reader, asks []domain.Ask, at time.Time) error {
	if !slices.ContainsFunc(asks, supervisorQuestion) {
		return nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskRoutedToOwner}})
	if err != nil {
		return err
	}
	routed := make(map[domain.ID]string, len(rows))
	for _, row := range rows {
		routed[row.EntityID] = row.Detail.ReasonCode
	}
	tokens, err := r.Tokens(ctx, nil)
	if err != nil {
		return err
	}
	interactive, err := r.L3Heartbeats(ctx)
	if err != nil {
		return err
	}
	hosted, err := r.HostedL3Heartbeats(ctx)
	if err != nil {
		return err
	}
	presence := audit.MemberL3Presence(interactive, hosted, at)
	active := make(map[domain.ID]bool)
	leases, err := r.HostedL3Leases(ctx)
	if err != nil {
		return err
	}
	for _, lease := range leases {
		active[lease.MemberID] = lease.Mode == domain.L3Hosted
	}
	for _, tok := range tokens {
		if tok.Principal.Kind == domain.PrincipalL3 && credentialActive(tok.CreatedAt, tok.ExpiresAt, tok.RevokedAt, at) {
			active[tok.Owner] = true
		}
	}
	all, err := r.Asks(ctx, nil)
	if err != nil {
		return err
	}
	waitingSince := make(map[domain.ID]time.Time)
	for _, a := range all {
		if a.State == domain.AskOpen && (a.Tier == domain.InboxP0 || a.Tier == domain.InboxP1) &&
			(waitingSince[a.Addressee].IsZero() || a.OpenedAt.Before(waitingSince[a.Addressee])) {
			waitingSince[a.Addressee] = a.OpenedAt
		}
	}
	for i := range asks {
		a := &asks[i]
		if a.State != domain.AskOpen {
			continue
		}
		a.OwnerReason = routed[a.ID]
		if a.OwnerReason != "" || !supervisorQuestion(*a) {
			continue
		}
		irreversible, err := irreversibleAsk(ctx, r, *a)
		if err != nil {
			return err
		}
		if irreversible {
			continue
		}
		since := waitingSince[a.Addressee]
		if since.IsZero() {
			since = a.OpenedAt
		}
		switch {
		case !active[a.Addressee] && !presence[a.Addressee].HostedBefore:
			a.OwnerReason = "No supervisor is assigned."
		case at.Sub(a.OpenedAt) >= supervisorAskWindow:
			a.OwnerReason = "The question has been open for four hours."
		case presence[a.Addressee].Absent(at, since):
			a.OwnerReason = "The supervisor is absent."
		default:
			a.SupervisorSince = &a.OpenedAt
		}
	}
	return nil
}

func irreversibleAsk(ctx context.Context, r store.Reader, a domain.Ask) (bool, error) {
	for _, id := range a.DossierIDs {
		d, err := r.Dossier(ctx, id)
		if err != nil {
			return false, err
		}
		effects, err := r.SideEffects(ctx, &id)
		if err != nil || domain.DeriveRisk(d, hasIrreversibleEffect(effects)).Class == domain.RiskIrreversible {
			return err == nil, err
		}
	}
	return false, nil
}

type ownerDigestTx struct {
	store.Tx
	asks []domain.Ask
}

func (r ownerDigestTx) Asks(ctx context.Context, id *domain.ID) ([]domain.Ask, error) {
	return (ownerInboxReader{r.Tx, r.asks}).Asks(ctx, id)
}

type ownerInboxReader struct {
	store.Reader
	asks []domain.Ask
}

func (r ownerInboxReader) Asks(_ context.Context, id *domain.ID) ([]domain.Ask, error) {
	return slices.DeleteFunc(slices.Clone(r.asks), func(a domain.Ask) bool {
		return a.SupervisorSince != nil || id != nil && !slices.Contains(a.DossierIDs, *id)
	}), nil
}

func (c command) transferAsk(a domain.Ask, reason string) (domain.Ask, error) {
	a.OwnerReason, a.SupervisorSince = reason, nil
	ev := c.askEvent(a, domain.EventAskRoutedToOwner, reason)
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return domain.Ask{}, err
	}
	return a, c.notifyRoutedAsk(a)
}

// The normal digest may already have run for this period. Queue one delivery
// for the newly routed question, subject to the recipient's quiet hours.
func (c command) notifyRoutedAsk(a domain.Ask) error {
	if c.s.cfg.Notifier == nil {
		return nil
	}
	member, err := c.notificationMember(a.Addressee)
	if err != nil {
		return err
	}
	quiet, err := memberInQuietHours(member, c.at)
	if err != nil || quiet {
		return err
	}
	ev := c.event(domain.EventInboxPushRequested, domain.EntityAsk, a.ID, domain.FirstIDPtr(a.DossierIDs))
	return inbox.QueuePush(c.ctx, c.tx, ev, domain.InboxP1, fmt.Sprintf("%s\n%s", a.Question, a.OwnerReason), member.ID)
}

func (c command) sweepAskRouting() error {
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	if err := routeAsks(c.ctx, c.tx, asks, c.at); err != nil {
		return err
	}
	if !slices.ContainsFunc(asks, func(a domain.Ask) bool { return a.OwnerReason != "" }) {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskRoutedToOwner, domain.EventInboxPushRequested}})
	if err != nil {
		return err
	}
	routed, queued := map[domain.ID]bool{}, map[domain.ID]bool{}
	for _, row := range rows {
		if row.EntityKind == domain.EntityAsk {
			if row.Kind == domain.EventAskRoutedToOwner {
				routed[row.EntityID] = true
			} else {
				queued[row.EntityID] = true
			}
		}
	}
	for _, a := range asks {
		if a.OwnerReason == "" || queued[a.ID] {
			continue
		}
		if !routed[a.ID] {
			_, err = c.transferAsk(a, a.OwnerReason)
		} else {
			err = c.notifyRoutedAsk(a)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
