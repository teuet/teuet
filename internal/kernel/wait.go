package kernel

import (
	"context"
	"errors"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// waitOutboxBatch bounds the number of outbox rows consumed per check (SPEC §7.4, §11.2).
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
		result, err := read(ctx, s.db, func(r store.Reader) (domain.WaitInboxResult, error) {
			return s.checkWaitInbox(ctx, r, owner, cursor, req.DossierID)
		})
		if err != nil {
			return domain.WaitInboxResult{}, err
		}
		cursor = result.Cursor
		if result.Count > 0 {
			s.explain(ctx, result.Status)
			return result, nil
		}
		if result.HasMore {
			continue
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

// resolveWaitOwner binds WaitInbox to the authenticated caller's own owner side: a human is
// their own owner, and an L3 principal resolves to the owner of its active token (SPEC §7.6).
// An explicit owner that does not match the caller's own owner side is rejected.
func (s *service) resolveWaitOwner(ctx context.Context, actor domain.Principal, requested domain.ID) (domain.ID, error) {
	resolved := actor.ID
	if actor.Kind == domain.PrincipalL3 {
		var err error
		resolved, err = read(ctx, s.db, func(r store.Reader) (domain.ID, error) {
			return resolveL3Owner(ctx, r, actor, "", utc(s.clock.Now()))
		})
		if err != nil {
			return "", err
		}
	}
	if requested != "" && requested != resolved {
		return "", ErrForbidden
	}
	return resolved, nil
}

type waitNoticeRef struct {
	kind      string
	dossierID domain.ID
	steerID   domain.ID
	author    domain.Principal
	text      string
	at        time.Time
}

// checkWaitInbox reads a page and matches it in the same ledger snapshot, so a
// lagging replica cannot hide an item after its outbox cursor has been consumed.
func (s *service) checkWaitInbox(ctx context.Context, r store.Reader, owner domain.ID, cursor int64, dossierID domain.ID) (domain.WaitInboxResult, error) {
	rows, err := r.Outbox(ctx, cursor, waitOutboxBatch+1)
	if err != nil {
		return domain.WaitInboxResult{}, err
	}
	hasMore := len(rows) > waitOutboxBatch
	if hasMore {
		rows = rows[:waitOutboxBatch]
	}
	changed := map[domain.ID]bool{}
	var noticeRefs []waitNoticeRef
	dossierChanged := false
	for _, row := range rows {
		cursor = row.Cursor
		switch row.Event.EntityKind {
		case domain.EntityAsk:
			if row.Event.Kind == domain.EventAskOpened {
				changed[row.Event.EntityID] = true
			}
		case domain.EntityAlert, domain.EntityFinding:
			changed[row.Event.EntityID] = true
		case domain.EntitySteer:
			if row.Event.Kind == domain.EventSteerApplied && row.Event.Detail.ReasonCode == "remark" && row.Event.DossierID != nil {
				noticeRefs = append(noticeRefs, waitNoticeRef{
					kind: "remark", dossierID: *row.Event.DossierID, steerID: row.Event.EntityID,
					author: row.Event.Actor, at: row.Event.At,
				})
			}
		case domain.EntityDossier:
			if row.Event.Kind == domain.EventDossierTransferred {
				noticeRefs = append(noticeRefs, waitNoticeRef{
					kind: "transfer", dossierID: row.Event.EntityID,
					author: row.Event.Actor, text: row.Event.Detail.ReasonCode, at: row.Event.At,
				})
			}
			if dossierID != "" && row.Event.EntityID == dossierID && row.Event.Kind == domain.EventDossierStateChanged {
				dossierChanged = true
			}
		}
	}

	result := domain.WaitInboxResult{Cursor: cursor, HasMore: hasMore}
	if len(changed) != 0 || len(noticeRefs) != 0 || dossierChanged {
		err = s.matchWaitInbox(ctx, r, owner, changed, noticeRefs, dossierID, dossierChanged, &result)
	}
	return result, err
}

// matchWaitInbox reuses the inbox router's own Aggregate (no second "addressed to me" rule to
// drift from Now's inbox or the digest): a group counts when it is addressed to owner and pressing.
// Status then holds the lines of the status that show what matched.
func (s *service) matchWaitInbox(ctx context.Context, r store.Reader, owner domain.ID, changed map[domain.ID]bool, noticeRefs []waitNoticeRef, dossierID domain.ID, dossierChanged bool, result *domain.WaitInboxResult) error {
	at := utc(s.clock.Now())
	result.ContractVersion, result.AsOf, result.Owner = domain.ReadContractVersion, at, owner
	woke := map[domain.ID]bool{}
	wake := func(ref domain.ID, dossiers ...domain.ID) {
		woke[ref] = true
		if len(dossiers) == 1 { // as statusLines ties an entry to its item
			woke[dossiers[0]] = true
		}
	}

	if len(changed) > 0 {
		groups, err := s.inboxGroups(ctx, r, at)
		if err != nil {
			return err
		}
		for _, g := range groups {
			if g.Addressee != owner || !pressing(g) {
				continue
			}
			for _, a := range g.Asks {
				if changed[a.ID] {
					result.Asks = append(result.Asks, a)
					wake(a.ID, a.DossierIDs...)
				}
			}
			for _, al := range g.Alerts {
				if changed[al.ID] {
					result.Alerts = append(result.Alerts, al)
					wake(al.ID, al.DossierIDs...)
				}
			}
			for _, f := range g.Findings {
				if changed[f.ID] {
					result.Findings = append(result.Findings, f)
					wake(f.ID, f.DossierID)
				}
			}
		}
	}
	if len(noticeRefs) > 0 {
		dossiers := map[domain.ID]*domain.Dossier{}
		steersByDossier := map[domain.ID]map[domain.ID]string{}
		for _, ref := range noticeRefs {
			d, seen := dossiers[ref.dossierID]
			if !seen {
				loaded, err := r.Dossier(ctx, ref.dossierID)
				switch {
				case errors.Is(err, store.ErrNotFound):
					dossiers[ref.dossierID] = nil
				case err != nil:
					return err
				default:
					d = &loaded
					dossiers[ref.dossierID] = d
				}
			}
			if d == nil || d.Owner != owner {
				continue
			}
			text := ref.text
			if ref.kind == "remark" {
				notes, loaded := steersByDossier[d.ID]
				if !loaded {
					steers, err := r.Steers(ctx, d.ID)
					if err != nil {
						return err
					}
					notes = make(map[domain.ID]string, len(steers))
					for _, st := range steers {
						if st.Payload.Note != nil {
							notes[st.ID] = *st.Payload.Note
						}
					}
					steersByDossier[d.ID] = notes
				}
				text = notes[ref.steerID]
			}
			result.Notices = append(result.Notices, domain.WaitNotice{
				Kind: ref.kind, DossierID: d.ID, Handle: d.Handle.Handle,
				Author: ref.author, Text: text, At: ref.at,
			})
			wake(d.ID)
		}
	}
	if dossierChanged {
		d, err := r.Dossier(ctx, dossierID)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return err
		default:
			result.Dossier = &d
			wake(d.ID)
			result.Count++
		}
	}
	result.Count += len(result.Asks) + len(result.Alerts) + len(result.Findings) + len(result.Notices)
	if result.Count == 0 {
		return nil
	}
	w, err := s.readWork(ctx, r, at)
	if err != nil {
		return err
	}
	delete(woke, "") // an entry without an item names no line
	for _, line := range statusLines(w) {
		if woke[line.DossierID] || woke[line.Ref] {
			result.Status = append(result.Status, line)
		}
	}
	return nil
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
