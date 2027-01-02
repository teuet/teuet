package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

// Item authority is evaluated against the same ledger snapshot for reads and writes.
type itemAuthority struct {
	ctx        context.Context
	reader     store.Reader
	actor      domain.Principal
	supervisor bool
}

func (c command) authority() itemAuthority {
	return itemAuthority{c.ctx, c.tx, c.actor, c.bySupervisor()}
}

func (c command) mayChangeItem(owner, item domain.ID) (bool, error) {
	return c.authority().mayChangeItem(owner, item)
}

// mayChangeItem reports whether a.actor may change what the member owner has (SPEC §7.1).
// item is the existing item concerned; it is "" for a new item, a goal, a machine or a cap,
// which the space owner does not pass.
func (a itemAuthority) mayChangeItem(owner, item domain.ID) (bool, error) {
	if a.actor == l0 {
		return true, nil
	}
	member := a.actor.ID
	switch a.actor.Kind {
	case domain.PrincipalL3:
		if member != owner {
			// A supervisor under another name still acts for the member of its credential.
			byMember, err := store.ByMember(a.ctx, a.reader)
			if err != nil {
				return false, err
			}
			member = byMember(a.actor).ID
		}
	case domain.PrincipalNode:
		node, err := a.reader.Node(a.ctx, a.actor.ID)
		if err != nil {
			return false, err
		}
		member = node.Owner
	case domain.PrincipalRun:
		run, err := a.reader.Run(a.ctx, a.actor.ID)
		if err != nil {
			return false, err
		}
		// L2 and runs of no item act within the limits of their lease.
		if run.Role == domain.RunCoordinator || run.DossierID == nil {
			return true, nil
		}
		d, err := a.reader.Dossier(a.ctx, *run.DossierID)
		if err != nil {
			return false, err
		}
		member = d.Owner
	}
	if member == owner {
		return true, nil
	}
	if item == "" || a.actor.Kind != domain.PrincipalHuman || a.supervisor {
		return false, nil
	}
	// The space owner passes in person, unless the item runs on another member's machine.
	spaceOwner, err := spaceOwner(a.ctx, a.reader)
	if err != nil || a.actor.ID != spaceOwner {
		return false, err
	}
	runs, err := a.reader.Runs(a.ctx, &item)
	if err != nil {
		return false, err
	}
	for _, run := range runs {
		if run.EndedAt != nil || run.LeaseEpoch == 0 {
			continue
		}
		node, err := a.reader.Node(a.ctx, run.NodeID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
		if err == nil && node.Owner != a.actor.ID {
			return false, nil
		}
	}
	return true, nil
}

func (c command) requireMayChangeItem(owner, item domain.ID) error {
	ok, err := c.mayChangeItem(owner, item)
	if err == nil && !ok {
		return ownedBy(owner, fmt.Sprintf("--to %s --goal \"...\"", owner))
	}
	return err
}

// requireMayChangeGoal is for a command on whole key results: it needs the goal's owner, if set,
// and every unfinished item beneath.
func (c command) requireMayChangeGoal(owner domain.ID, krs ...domain.ID) error {
	if owner != "" {
		if err := c.requireMayChangeItem(owner, ""); err != nil {
			return err
		}
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	for _, d := range dossiers {
		if slices.Contains(krs, d.KRID) && !domain.TerminalState(d.State) {
			if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c command) requireMayChangeMachine(node domain.Node) error {
	ok, err := c.mayChangeItem(node.Owner, "")
	if err == nil && !ok {
		return fmt.Errorf("%w: machine %s is owned by %s; ask them with `teuet say --to %s`", ErrForbidden, node.ID, node.Owner, node.Owner)
	}
	return err
}

func ownedBy(owner domain.ID, request string) error {
	return fmt.Errorf("%w: owned by %s; ask them with `teuet ask request %s`", ErrForbidden, owner, request)
}

// hasSupervisor reports whether owner has an active supervisor (an active L3 token or hosted L3 lease).
func (c command) hasSupervisor(owner domain.ID) (bool, error) {
	tokens, err := c.tx.Tokens(c.ctx, &owner)
	if err != nil {
		return false, err
	}
	for _, tok := range tokens {
		if tok.Principal.Kind == domain.PrincipalL3 && tok.Owner == owner &&
			credentialActive(tok.ExpiresAt, tok.RevokedAt, c.at) {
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
// The item, its runs and its evidence stay as they are; unanswered questions of the old owner's side
// move to the new owner; the new owner and their supervisor are told.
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
		if err := c.authorizePlan(true); err != nil {
			return domain.Dossier{}, err
		}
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
		ofOwner, err := c.questionsOfSide(d, asks)
		if err != nil {
			return domain.Dossier{}, err
		}
		for _, a := range asks {
			shared := len(a.DossierIDs) > 1
			unanswered := a.State == domain.AskOpen || a.KeepsWaiting(asks, d.ID)
			if !unanswered || (!shared && (a.Addressee == to || !ofOwner(a))) {
				continue
			}
			updated := a
			if shared {
				updated.DossierIDs = slices.DeleteFunc(slices.Clone(a.DossierIDs), func(id domain.ID) bool { return id == d.ID })
			} else {
				updated.Addressee = to
			}
			ev := c.event(domain.EventDossierTransferred, domain.EntityAsk, a.ID, &d.ID)
			ev.Detail.ReasonCode = reason
			ev.Detail.RelatedIDs = []domain.ID{d.Owner, to}
			if err := c.tx.UpdateAsk(ctx, a.State, updated, ev); err != nil {
				return domain.Dossier{}, err
			}
			if shared {
				source := a.ID
				a.DossierIDs = []domain.ID{d.ID}
				// A timed-out question reopens for the new owner with its original time to answer.
				if a.State == domain.AskTimedOut {
					a.State, a.ClosedAt, a.Deadline = domain.AskOpen, nil, c.at.Add(a.Deadline.Sub(a.OpenedAt))
				}
				a.Addressee, a.OpenedAt = to, c.at
				if _, err := c.insertAskWithDetails(a, nil, source); err != nil {
					return domain.Dossier{}, err
				}
			}
		}
		msg := fmt.Sprintf("Item %s transferred to you by %s: %s", next.Handle.Handle, actor.ID, reason)
		if err := c.notifyMember(to, domain.EntityDossier, next.ID, &next.ID, msg); err != nil {
			return domain.Dossier{}, err
		}
		return c.tx.Dossier(ctx, d.ID)
	})
}

// questionsOfSide reports which of asks, the questions on d, belong to its owner's side: those put
// to the owner, those the owner's deputy holds, and those the owner's side, the kernel or a run
// addressed to somebody else. A work request or relayed spot check put to another member is about
// that member, so it is not among them.
func (c command) questionsOfSide(d domain.Dossier, asks []domain.Ask) (func(domain.Ask) bool, error) {
	owner, err := c.tx.TeamMember(c.ctx, d.Owner)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// By question, not by item: a shared question's opening is filed under its first item only.
	filter := store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskOpened}}
	for _, a := range asks {
		filter.EntityIDs = append(filter.EntityIDs, a.ID)
	}
	rows, err := c.tx.Audit(c.ctx, filter)
	if err != nil {
		return nil, err
	}
	byMember, err := store.ByMember(c.ctx, c.tx)
	if err != nil {
		return nil, err
	}
	opened := make(map[domain.ID]bool)
	for _, row := range rows {
		opened[row.EntityID] = row.Actor == l0 || row.Actor.Kind == domain.PrincipalRun || byMember(row.Actor).ID == d.Owner
	}
	return func(a domain.Ask) bool {
		switch {
		case a.Addressee == d.Owner:
			return true
		case domain.WorkRequestAsk(a) || a.Is(domain.AboutVerdictCheck):
			return false
		}
		return opened[a.ID] || owner.DeputyID != nil && a.Addressee == *owner.DeputyID
	}, nil
}
