package kernel

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// The kinds of words said to a supervisor (SPEC §7.8): those of its own person, and those of
// anybody else, which are a request and never an order.
const (
	noticeWord    = "word"
	noticeRequest = "request"
)

// SayToSupervisorRequest says Text to the supervisor of To, or, with Close, closes the
// caller's own word of that handle with Text, which says where it went.
type SayToSupervisorRequest struct {
	To    domain.ID `json:"to,omitempty"`
	Close string    `json:"close,omitempty"`
	Text  string    `json:"text"`
}

// SayToSupervisor records words to a supervisor, or where they went, as an event on the member
// (SPEC §7.8). The audit log is their only record: what is open is what was not closed. Words are
// kept as said, and hideWords redacts them for everybody else.
func (s *service) SayToSupervisor(ctx context.Context, actor domain.Principal, req SayToSupervisorRequest) (domain.WaitNotice, error) {
	if !canPlan(actor) {
		return domain.WaitNotice{}, ErrForbidden
	}
	if !hasText(req.Text) {
		return domain.WaitNotice{}, invalid("say requires text")
	}
	if len(domain.SecretHits("", []byte(req.Text))) > 0 {
		return domain.WaitNotice{}, invalid("secret detected in the text; remove secrets before saying it")
	}
	if req.Close != "" {
		return plannerWrite(ctx, s, actor, func(c command) (domain.WaitNotice, error) {
			if req.To != "" && req.To != c.planner.MemberID {
				return domain.WaitNotice{}, ErrForbidden
			}
			return c.closeWord(c.planner.MemberID, req.Close, redact(strings.TrimSpace(req.Text)))
		})
	}
	if !memberID(req.To) {
		return domain.WaitNotice{}, invalid("say requires a member")
	}
	// A person speaks to their own supervisor without its session proof.
	return mutate(ctx, s, actor, actor.Kind == domain.PrincipalL3, func(c command) (domain.WaitNotice, error) {
		return c.sayWord(req.To, req.Text)
	})
}

func (c command) sayWord(member domain.ID, text string) (domain.WaitNotice, error) {
	if c.planner != nil && c.planner.MemberID == member {
		return domain.WaitNotice{}, invalid("a supervisor keeps its own notes in its journal")
	}
	if c.actor.ID != member {
		if _, err := c.tx.TeamMember(c.ctx, member); errors.Is(err, store.ErrNotFound) {
			return domain.WaitNotice{}, invalid(fmt.Sprintf("%s is not in the team", member))
		} else if err != nil {
			return domain.WaitNotice{}, err
		}
	}
	said, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &member, Kinds: []domain.EventKind{domain.EventSupervisorTold}})
	if err != nil {
		return domain.WaitNotice{}, err
	}
	ev, err := c.wordEvent(domain.EventSupervisorTold, member, fmt.Sprintf("say-%d", len(said)+1), text)
	if err != nil {
		return domain.WaitNotice{}, err
	}
	word := wordNotice(ev)
	hasSupervisor, err := c.hasSupervisor(member)
	if err != nil || hasSupervisor || c.actor.ID == member {
		return word, err
	}
	return word, c.notifyMember(member, domain.EntityMember, member+":"+domain.ID(word.Handle), nil, fmt.Sprintf("%s said to your supervisor (%s): %s", c.actor, word.Handle, redact(text)))
}

func (c command) closeWord(member domain.ID, handle, text string) (domain.WaitNotice, error) {
	open, err := openWords(c.ctx, c.tx, member)
	if err != nil {
		return domain.WaitNotice{}, err
	}
	i := wordIndex(open, handle)
	if i < 0 {
		return domain.WaitNotice{}, fmt.Errorf("%w: no open word %s said to the supervisor of %s", store.ErrNotFound, handle, member)
	}
	_, err = c.wordEvent(domain.EventSupervisorWordClosed, member, handle, text)
	return open[i], err
}

func (c command) wordEvent(kind domain.EventKind, member domain.ID, handle, text string) (domain.AuditRow, error) {
	ev := c.event(kind, domain.EntityMember, member, nil)
	ev.Detail.ReasonCode = handle
	changes, err := fieldChange[any](nil, "text", nil, text)
	if err != nil {
		return ev, err
	}
	ev.Detail.Changes = changes
	return ev, c.tx.AppendEvent(c.ctx, ev)
}

func wordNotice(ev domain.AuditRow) domain.WaitNotice {
	author := ev.Actor
	if ev.Detail.BySupervisor {
		author.Kind = domain.PrincipalL3
	}
	kind := noticeRequest
	if author == (domain.Principal{ID: ev.EntityID, Kind: domain.PrincipalHuman}) {
		kind = noticeWord
	}
	text, _ := changeString(ev, "text")
	return domain.WaitNotice{Kind: kind, Handle: ev.Detail.ReasonCode, Author: author, Text: text, At: ev.At}
}

// hideWords redacts the words to a supervisor in an event that leaves L0 for everybody.
func hideWords(ev *domain.AuditRow) error {
	if ev.Kind != domain.EventSupervisorTold {
		return nil
	}
	text, _ := changeString(*ev, "text")
	changes, err := fieldChange[any](nil, "text", nil, redact(text))
	ev.Detail.Changes = changes
	return err
}

// openWords returns what was said to the member's supervisor and is not closed, oldest first.
func openWords(ctx context.Context, r store.Reader, member domain.ID) ([]domain.WaitNotice, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{EntityID: &member, Kinds: []domain.EventKind{domain.EventSupervisorTold, domain.EventSupervisorWordClosed}})
	if err != nil {
		return nil, err
	}
	var open []domain.WaitNotice
	for _, row := range rows {
		if row.Kind == domain.EventSupervisorTold {
			open = append(open, wordNotice(row))
			continue
		}
		open = slices.DeleteFunc(open, func(w domain.WaitNotice) bool { return w.Handle == row.Detail.ReasonCode })
	}
	return open, nil
}

func wordIndex(words []domain.WaitNotice, handle string) int {
	return slices.IndexFunc(words, func(w domain.WaitNotice) bool { return w.Handle == handle })
}

// JournalNames reports whether a journal names the handle of a word to its supervisor.
func JournalNames(journal, handle string) bool {
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(handle) + `\b`).MatchString(journal)
}

// requireDestinations refuses a ready journal while an open word is not named in it.
func (c command) requireDestinations(member domain.ID, journal string) error {
	open, err := openWords(c.ctx, c.tx, member)
	if err != nil {
		return err
	}
	var missing []string
	for _, w := range open {
		if !JournalNames(journal, w.Handle) {
			missing = append(missing, fmt.Sprintf("%s from %s: %s", w.Handle, w.Author, clipKnownText(w.Text, knownChangeFieldCap)))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return invalid("the journal is not ready: name each handle in it, or close it with `teuet say --close <handle> \"<where it went>\"`:\n" + strings.Join(missing, "\n"))
}
