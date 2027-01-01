package kernel

import (
	"context"
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestBriefAndJournalArePrivateToTheMember(t *testing.T) {
	f := newFixture(t)
	f.create() // the space owner is the first person on record

	human := func(id domain.ID) domain.Principal { return domain.Principal{ID: id, Kind: domain.PrincipalHuman} }
	sup := func(id domain.ID) domain.Principal { return domain.Principal{ID: id, Kind: domain.PrincipalL3} }
	session := WithL3Session(t.Context(), 1, "proof")

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		actor   domain.Principal
		allowed bool
	}{
		{"the member", t.Context(), human("alice"), true},
		{"their supervisor", t.Context(), sup("alice"), true},
		{"the space owner in person", t.Context(), owner, true},
		{"another member", t.Context(), human("bob"), false},
		{"another member's supervisor", t.Context(), sup("bob"), false},
		{"the space owner's supervisor", t.Context(), sup(owner.ID), false},
		{"a supervisor session on the space owner's credential", session, owner, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, briefErr := f.svc.L3Brief(tc.ctx, tc.actor, "alice")
			_, journalErr := f.svc.L3JournalShow(tc.ctx, tc.actor, "alice")
			if !tc.allowed {
				equal(t, "brief refused", errors.Is(briefErr, ErrForbidden), true)
				equal(t, "journal refused", errors.Is(journalErr, ErrForbidden), true)
				return
			}
			check(t, briefErr)
			equal(t, "no journal yet", errors.Is(journalErr, store.ErrNotFound), true)
		})
	}
}
