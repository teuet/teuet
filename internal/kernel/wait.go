package kernel

import (
	"context"
	"errors"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// waitOutboxBatch bounds one outbox read while polling for a match (SPEC §7.4, §11.2); far
// larger than any plausible single-tick burst, so a crowded ledger still resolves in one pass.
const waitOutboxBatch = 500

// WaitInboxRequest asks WaitInbox to block on the caller's own outbox cursor until the inbox
// router would address a new item to Owner, or (optionally) DossierID's state changes (SPEC §7.4).
// Timeout is transport metadata only: WaitInbox itself just honors ctx, which the caller (the CLI,
// or the API route from its own ?timeout=) is expected to bound by the same duration.
type WaitInboxRequest struct {
	Owner     domain.ID
	Cursor    int64
	DossierID domain.ID
	Timeout   time.Duration
}

// WaitInbox is a read, not a command (K1, K2, K4): it adds no object and makes no decision. It
// long-polls the existing outbox cursor and reports the first item the inbox router (Aggregate)
// would address to the caller's principal — an open Ask, a P0/P1 finding or alert, or a contested
// steer they own — plus, when DossierID is set, that dossier's next state change (e.g. delivered),
// covering "wait until delivered" scripting. It blocks until a match appears or ctx ends, in which
// case it reports TimedOut. The cursor itself stays client-side; this only reports the next value.
func (s *service) WaitInbox(ctx context.Context, actor domain.Principal, req WaitInboxRequest) (domain.WaitInboxResult, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.WaitInboxResult{}, ErrForbidden
	}
	if req.Cursor < 0 {
		return domain.WaitInboxResult{}, invalid("wait requires a nonnegative outbox cursor")
	}
	owner, err := s.resolveWaitOwner(ctx, actor, req.Owner)
	if err != nil {
		return domain.WaitInboxResult{}, err
	}
	cursor := req.Cursor
	for {
		check, next, err := s.checkWaitInbox(ctx, owner, cursor, req.DossierID)
		cursor = next
		if err != nil {
			return domain.WaitInboxResult{}, err
		}
		if check.matched {
			check.result.Cursor = cursor
			return check.result, nil
		}
		if err := s.waitOutbox(ctx, cursor); err != nil {
			if ctx.Err() != nil {
				return domain.WaitInboxResult{
					ContractVersion: domain.ReadContractVersion, AsOf: utc(s.clock.Now()),
					Owner: owner, Cursor: cursor, TimedOut: true,
				}, nil
			}
			return domain.WaitInboxResult{}, err
		}
	}
}

// resolveWaitOwner mirrors L3Brief: an explicit Owner is used as given, otherwise an L3 token
// resolves to its human owner and any other principal is its own owner (SPEC §7.6).
func (s *service) resolveWaitOwner(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.ID, error) {
	if owner != "" {
		return owner, nil
	}
	owner = actor.ID
	if actor.Kind != domain.PrincipalL3 {
		return owner, nil
	}
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.ID, error) {
		tokens, err := r.Tokens(ctx, nil)
		if err != nil {
			return owner, err
		}
		at := utc(s.clock.Now())
		for _, token := range tokens {
			if token.Principal == actor && credentialActive(token.CreatedAt, token.ExpiresAt, token.RevokedAt, at) {
				return token.Owner, nil
			}
		}
		return owner, nil
	})
}

type waitCheck struct {
	matched bool
	result  domain.WaitInboxResult
}

// checkWaitInbox reads outbox rows after cursor and, only if one touches an Ask, Alert, Finding,
// Conflict, or the optional watched dossier, re-aggregates the inbox to decide whether it is
// addressed to owner. It always returns the cursor to resume from.
func (s *service) checkWaitInbox(ctx context.Context, owner domain.ID, cursor int64, dossierID domain.ID) (waitCheck, int64, error) {
	rows, err := s.Outbox(ctx, cursor, waitOutboxBatch)
	if err != nil {
		return waitCheck{}, cursor, err
	}
	if len(rows) == 0 {
		return waitCheck{}, cursor, nil
	}
	next := cursor
	changed := map[domain.ID]bool{}
	dossierChanged := false
	for _, row := range rows {
		next = row.Cursor
		switch row.Event.EntityKind {
		case domain.EntityAsk, domain.EntityAlert, domain.EntityFinding, domain.EntityConflict:
			changed[row.Event.EntityID] = true
		case domain.EntityDossier:
			if dossierID != "" && row.Event.EntityID == dossierID && row.Event.Kind == domain.EventDossierStateChanged {
				dossierChanged = true
			}
		}
	}
	if len(changed) == 0 && !dossierChanged {
		return waitCheck{}, next, nil
	}
	check, err := read(ctx, s.viewDB(), func(r store.Reader) (waitCheck, error) {
		return s.matchWaitInbox(ctx, r, owner, changed, dossierID, dossierChanged)
	})
	return check, next, err
}

// matchWaitInbox reuses the inbox router's own Aggregate (no second "addressed to me" rule to
// drift from Now's inbox or the digest): a group counts when it is addressed to owner and either
// carries an Ask or Conflict (addressed regardless of tier, SPEC §7.4) or is P0/P1 (an Alert- or
// Finding-only group outside that tier, e.g. a zombie alert, does not wake the wait).
func (s *service) matchWaitInbox(ctx context.Context, r store.Reader, owner domain.ID, changed map[domain.ID]bool, dossierID domain.ID, dossierChanged bool) (waitCheck, error) {
	at := utc(s.clock.Now())
	result := domain.WaitInboxResult{ContractVersion: domain.ReadContractVersion, AsOf: at, Owner: owner}
	matched := false

	if len(changed) > 0 {
		inboxReader := r
		if s.cfg.Audit == nil && !s.fleetMode() {
			inboxReader = localInboxReader{r}
		}
		groups, err := s.inboxRouter().Aggregate(ctx, inboxReader, at)
		if err != nil {
			return waitCheck{}, err
		}
		for _, g := range groups {
			if g.Addressee != owner {
				continue
			}
			if len(g.Asks) == 0 && len(g.Conflicts) == 0 && g.Tier != domain.InboxP0 && g.Tier != domain.InboxP1 {
				continue
			}
			for _, a := range g.Asks {
				if changed[a.ID] {
					result.Asks = append(result.Asks, a)
					matched = true
				}
			}
			for _, c := range g.Conflicts {
				if changed[c.ID] {
					result.Conflicts = append(result.Conflicts, c)
					matched = true
				}
			}
			for _, al := range g.Alerts {
				if changed[al.ID] {
					result.Alerts = append(result.Alerts, al)
					matched = true
				}
			}
			for _, f := range g.Findings {
				if changed[f.ID] {
					result.Findings = append(result.Findings, f)
					matched = true
				}
			}
		}
	}
	if dossierChanged {
		d, err := r.Dossier(ctx, dossierID)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return waitCheck{}, err
		default:
			result.Dossier, matched = &d, true
		}
	}
	return waitCheck{matched: matched, result: result}, nil
}

// waitOutbox blocks until a new outbox row appears after cursor or ctx ends. It reuses the
// store's live wakeup when the ledger supports it (store.OutboxStream, the same primitive behind
// the SSE event stream) and otherwise polls, mirroring internal/api/events.go's fallback for a
// store without one.
func (s *service) waitOutbox(ctx context.Context, cursor int64) error {
	if stream, ok := s.db.(store.OutboxStream); ok {
		return stream.Wait(ctx, cursor)
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
