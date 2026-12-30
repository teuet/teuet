package kernel

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const supervisorAskWindow = 4 * time.Hour

func supervisorQuestion(a domain.Ask) bool {
	return a.State == domain.AskOpen && a.Kind == domain.AskProductTradeoff && a.Tier != domain.InboxP0 &&
		a.Rule().SupervisorFirst
}

// supervisors says which members have an active supervisor at one time.
type supervisors struct {
	at       time.Time
	assigned map[domain.ID]bool
	presence map[domain.ID]audit.L3Presence
}

func readSupervisors(ctx context.Context, r store.Reader, at time.Time) (supervisors, error) {
	s := supervisors{at: at, assigned: make(map[domain.ID]bool)}
	tokens, err := r.Tokens(ctx, nil)
	if err != nil {
		return s, err
	}
	interactive, err := r.L3Heartbeats(ctx)
	if err != nil {
		return s, err
	}
	hosted, err := r.HostedL3Heartbeats(ctx)
	if err != nil {
		return s, err
	}
	s.presence = audit.MemberL3Presence(interactive, hosted, at)
	leases, err := r.HostedL3Leases(ctx)
	if err != nil {
		return s, err
	}
	for member, presence := range s.presence {
		s.assigned[member] = presence.HostedBefore
	}
	for _, tok := range tokens {
		if tok.Principal.Kind == domain.PrincipalL3 && credentialActive(tok.ExpiresAt, tok.RevokedAt, at) {
			s.assigned[tok.Owner] = true
		}
	}
	for _, lease := range leases {
		s.assigned[lease.MemberID] = lease.Mode != domain.L3Paused && (s.assigned[lease.MemberID] || lease.Mode == domain.L3Hosted)
	}
	return s, nil
}

// active reports whether the supervisor of member settles what has waited since then. One that never
// called counts as absent once something has waited for it as long as an absence takes.
func (s supervisors) active(member domain.ID, since time.Time) bool {
	return s.assigned[member] && !s.presence[member].Absent(s.at, since)
}

// routeAsks projects delivery without changing the owner, deadlines or answer permissions.
func routeAsks(ctx context.Context, r store.Reader, asks []domain.Ask, at time.Time) error {
	if !slices.ContainsFunc(asks, supervisorQuestion) {
		return nil
	}
	s, err := readSupervisors(ctx, r, at)
	if err != nil {
		return err
	}
	return s.route(ctx, r, asks)
}

func (s supervisors) route(ctx context.Context, r store.Reader, asks []domain.Ask) error {
	if !slices.ContainsFunc(asks, supervisorQuestion) {
		return nil
	}
	filter := store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskRoutedToOwner}}
	for _, a := range asks {
		if a.State == domain.AskOpen {
			filter.EntityIDs = append(filter.EntityIDs, a.ID)
		}
	}
	rows, err := r.Audit(ctx, filter)
	if err != nil {
		return err
	}
	routed := make(map[domain.ID]string)
	for _, row := range rows {
		routed[row.EntityID] = row.Detail.ReasonCode
	}
	waitingSince := make(map[domain.ID]time.Time)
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
		since, ok := waitingSince[a.Addressee]
		if !ok {
			since, err = r.OldestPressingAsk(ctx, a.Addressee)
			if err != nil {
				return err
			}
			waitingSince[a.Addressee] = since
		}
		if since.IsZero() {
			since = a.OpenedAt
		}
		switch {
		case !s.assigned[a.Addressee]:
			a.OwnerReason = "No supervisor is assigned."
		case s.at.Sub(a.OpenedAt) >= supervisorAskWindow:
			a.OwnerReason = "The question has been open for four hours."
		case !s.active(a.Addressee, since):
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
		effects, err := r.SideEffects(ctx, store.SideEffectFilter{DossierID: &id})
		if err != nil || domain.DeriveRisk(d, domain.HasIrreversibleEffect(effects)).Class == domain.RiskIrreversible {
			return err == nil, err
		}
	}
	return false, nil
}

// routedAsks reads the ledger with asks in place of its own.
type routedAsks struct {
	store.Reader
	asks []domain.Ask
}

func (r routedAsks) PendingAsks(context.Context) ([]domain.Ask, error) { return r.asks, nil }

// personalTx leaves out of the inbox what the active supervisor of its addressee settles, which is
// no news for the person.
type personalTx struct {
	store.Tx
	asks        []domain.Ask
	supervisors supervisors
}

func (r personalTx) PendingAsks(context.Context) ([]domain.Ask, error) {
	return slices.DeleteFunc(slices.Clone(r.asks), func(a domain.Ask) bool {
		return !a.NeedsPerson() && r.supervisors.active(a.Addressee, a.OpenedAt)
	}), nil
}

func (r personalTx) Alerts(ctx context.Context, state *domain.AlertState) ([]domain.Alert, error) {
	alerts, err := r.Tx.Alerts(ctx, state)
	return slices.DeleteFunc(alerts, func(a domain.Alert) bool {
		return !a.NeedsPerson() && r.supervisors.active(a.Addressee, a.OpenedAt)
	}), err
}

func (r personalTx) PendingFindings(ctx context.Context) ([]domain.AuditFinding, error) {
	findings, err := r.Tx.PendingFindings(ctx)
	return slices.DeleteFunc(findings, func(f domain.AuditFinding) bool {
		return r.supervisors.active(f.Addressee, f.CreatedAt)
	}), err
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
	return c.queueP1Push(domain.EntityAsk, a.ID, domain.FirstIDPtr(a.DossierIDs), a.Addressee,
		fmt.Sprintf("%s\n%s", a.Question, a.OwnerReason))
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
