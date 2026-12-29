package kernel

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var (
	bobHuman  = domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	bobL3     = domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	inviteAsk = domain.MessageRelay{OnBehalfOf: owner.ID, SourceMsgID: "msg-1", Quote: "Invite carol"}
)

type inviteFixture struct {
	t     *testing.T
	svc   *service
	clock *manualClock
}

// newInviteFixture has a ledger owner without a profile or token, and bob, who joined by invitation.
func newInviteFixture(t *testing.T) *inviteFixture {
	t.Helper()
	db := unwrap(store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.db")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	ids, clock := &sequentialIDs{}, &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	f := &inviteFixture{t, New(db, clock, ids, Config{}, testSteer{ids: ids}, nil).(*service), clock}
	f.invite(owner, bobHuman.ID, "bob-invite")
	unwrap(f.join("bob-invite", bobHuman.ID, "bob-1"))(t)
	return f
}

func (f *inviteFixture) verify(ok bool) {
	f.svc.cfg.VerifyMessage = func(_ context.Context, human domain.ID, msg, quote string, _ time.Time) (bool, error) {
		return ok && human == owner.ID && msg == inviteAsk.SourceMsgID && quote == inviteAsk.Quote, nil
	}
}

func (f *inviteFixture) try(actor domain.Principal, name domain.ID, raw string, relay domain.MessageRelay) (domain.PrincipalToken, error) {
	return f.svc.Invite(f.t.Context(), actor, InviteRequest{MessageRelay: relay, MemberID: name, TokenHash: domain.SHA256Hex([]byte(raw))})
}

func (f *inviteFixture) invite(actor domain.Principal, name domain.ID, raw string) domain.PrincipalToken {
	f.t.Helper()
	return unwrap(f.try(actor, name, raw, domain.MessageRelay{}))(f.t)
}

// join uses the invitation raw for name; machine tells the new credentials apart.
func (f *inviteFixture) join(raw string, name domain.ID, machine string) (JoinResult, error) {
	auth, err := f.svc.AuthenticateToken(f.t.Context(), domain.SHA256Hex([]byte(raw)))
	if err != nil {
		return JoinResult{}, err
	}
	return f.joinAs(auth.Principal, name, machine)
}

func (f *inviteFixture) joinAs(actor domain.Principal, name domain.ID, machine string) (JoinResult, error) {
	l3 := domain.SHA256Hex([]byte(machine + "-l3"))
	return f.svc.Join(f.t.Context(), actor, JoinRequest{
		MemberID: name, HumanTokenHash: domain.SHA256Hex([]byte(machine + "-human")), L3TokenHash: &l3,
		Node: &RegisterNodeRequest{ID: domain.ID(machine), TokenHash: domain.SHA256Hex([]byte(machine + "-node"))},
	})
}

func (f *inviteFixture) open(actor domain.Principal) int {
	f.t.Helper()
	return len(unwrap(f.svc.Invites(f.t.Context(), actor))(f.t))
}

func (f *inviteFixture) events() []domain.AuditRow {
	f.t.Helper()
	return unwrap(f.svc.Audit(f.t.Context(), store.AuditFilter{}))(f.t)
}

func TestInvitationWorksOnceForItsNameWithin24Hours(t *testing.T) {
	f := newInviteFixture(t)
	tok := f.invite(owner, "carol", "carol")
	equal(t, "expiry set by L0", *tok.ExpiresAt, f.clock.at.Add(24*time.Hour))
	_, err := f.join("carol", "dave", "dave-1")
	wantTeamError(t, err, ErrForbidden)

	auth := unwrap(f.svc.AuthenticateToken(t.Context(), tok.TokenHash))(t)
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	_, err = f.join("carol", "carol", "carol-1")
	wantTeamError(t, err, ErrForbidden)
	_, err = f.joinAs(auth.Principal, "carol", "carol-1") // expired after authentication
	wantTeamError(t, err, ErrForbidden)
	equal(t, "expired invitation is not listed", f.open(owner), 0)

	f.invite(owner, "carol", "again")
	joined := unwrap(f.join("again", "carol", "carol-1"))(t)
	for name, id := range map[string]domain.ID{"human": joined.HumanToken.Owner, "l3": joined.L3Token.Principal.ID, "node": joined.Node.Owner} {
		equal(t, name+" credential belongs to the new member", id, domain.ID("carol"))
	}
	_, err = f.join("again", "carol", "carol-2")
	wantTeamError(t, err, ErrForbidden)
}

func TestTokenRouteKeepsTheInvitationLimit(t *testing.T) {
	f := newInviteFixture(t)
	issue := func(raw string, expires *time.Time) (domain.PrincipalToken, error) {
		return f.svc.IssueToken(t.Context(), owner, IssueTokenRequest{Principal: owner, Owner: "carol",
			TokenHash: domain.SHA256Hex([]byte(raw)), Scope: domain.TokenScope{InviteOnly: true}, ExpiresAt: expires})
	}
	equal(t, "default expiry", *unwrap(issue("default", nil))(t).ExpiresAt, f.clock.at.Add(24*time.Hour))
	hour := f.clock.at.Add(time.Hour)
	equal(t, "earlier expiry", *unwrap(issue("short", &hour))(t).ExpiresAt, hour)
	late := f.clock.at.Add(25 * time.Hour)
	_, err := issue("long", &late)
	wantTeamError(t, err, ErrInvalid)

	// An invitation of an earlier version has no expiry in its row.
	old := domain.PrincipalToken{ID: invitePrefix + "old", Principal: owner, Owner: "carol", TokenHash: domain.SHA256Hex([]byte("old")),
		Scope: domain.TokenScope{InviteOnly: true}, CreatedBy: owner, CreatedAt: f.clock.at}
	check(t, f.svc.update(t.Context(), owner, func(c command) error {
		return c.tx.InsertToken(c.ctx, old, c.event(domain.EventTokenIssued, domain.EntityToken, old.ID, nil))
	}))
	unwrap(f.svc.AuthenticateToken(t.Context(), old.TokenHash))(t)
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	_, err = f.svc.AuthenticateToken(t.Context(), old.TokenHash)
	wantTeamError(t, err, ErrForbidden)
}

func TestInvitationUsedTwiceAtTheSameMoment(t *testing.T) {
	f := newInviteFixture(t)
	tok := f.invite(owner, "carol", "carol")
	auth := unwrap(f.svc.AuthenticateToken(t.Context(), tok.TokenHash))(t)
	results := make(chan error, 2)
	for _, machine := range []string{"carol-1", "carol-2"} {
		go func() {
			_, err := f.joinAs(auth.Principal, "carol", machine)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("simultaneous uses: %v and %v, want exactly one to succeed", first, second)
	}
	if first == nil {
		first = second
	}
	wantTeamError(t, first, ErrForbidden)
}

func TestSupervisorInvitesOnlyWithItsPersonsWords(t *testing.T) {
	f := newInviteFixture(t)
	before := len(f.events())
	refuse := func(name string, actor domain.Principal, relay domain.MessageRelay, want string) {
		t.Helper()
		_, err := f.try(actor, "carol", name, relay)
		wantTeamError(t, err, ErrForbidden)
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %q does not say %q", name, err, want)
		}
	}
	refuse("no verifier", ownerL3, inviteAsk, "no message check is set up")
	f.verify(false)
	refuse("refused words", ownerL3, inviteAsk, "did not confirm")
	f.verify(true)
	refuse("no words", ownerL3, domain.MessageRelay{}, "--on-behalf-of")
	refuse("another member's supervisor", bobL3, inviteAsk, "the person it works for")
	refuse("a run", domain.Principal{ID: "run", Kind: domain.PrincipalRun}, inviteAsk, "")
	_, err := f.svc.IssueToken(t.Context(), ownerL3, IssueTokenRequest{Principal: owner, Owner: "carol",
		TokenHash: domain.SHA256Hex([]byte("token route")), Scope: domain.TokenScope{InviteOnly: true}})
	wantTeamError(t, err, ErrForbidden)
	equal(t, "refusals write nothing", len(f.events()), before)

	tok := unwrap(f.try(ownerL3, "carol", "carol-invite", inviteAsk))(t)
	last := f.events()[before]
	equal(t, "invitation event", last.EntityID, tok.ID)
	if last.Detail.Relay == nil || *last.Detail.Relay != inviteAsk {
		t.Fatalf("recorded words = %+v, want %+v", last.Detail.Relay, inviteAsk)
	}
	unwrap(f.join("carol-invite", "carol", "carol-1"))(t)
}

func TestSupervisorInvitesOnlyTheNameItsPersonSaid(t *testing.T) {
	f := newInviteFixture(t)
	f.svc.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil }
	for i, tc := range []struct {
		quote string
		name  domain.ID
		ok    bool
	}{
		{"Invite carol", "carol", true},
		{"invite CAROL, please.", "Carol", true},
		{"Invite carol.Thanks!", "carol", true},
		{"Invite ΝΊΚΟΣ", "νίκος", true},
		{"邀请carol", "carol", true},
		{"请邀请carol加入", "carol", true},
		{"邀请小明。", "小明", true},
		{"Not carolina but carol.", "carol", true},
		{"Invite carol", "dave", false},
		{"Invite carolina", "carol", false},
		{"Invite carol2", "carol", false},
		{"Invite carol-ann", "carol", true},
		{"Invite ann.carol", "carol", true},
		{"Invite ann_carol", "carol", true},
		{"Add my laptop", owner.ID, true},
	} {
		before := len(f.events())
		_, err := f.try(ownerL3, tc.name, fmt.Sprint("said-", i), domain.MessageRelay{OnBehalfOf: owner.ID, SourceMsgID: "msg-1", Quote: tc.quote})
		if tc.ok {
			if err != nil {
				t.Errorf("%q for %s: %v", tc.quote, tc.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "do not name "+string(tc.name)) {
			t.Errorf("%q for %s: %v, want a refusal that names %s", tc.quote, tc.name, err, tc.name)
		}
		equal(t, "refusal writes nothing", len(f.events()), before)
	}
}

func TestSupervisorCannotRecordBareCallerGeneratedInvitationToken(t *testing.T) {
	f := newInviteFixture(t)
	ctx := t.Context()
	const raw = "example-custom-invitation-token"
	unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
		Principal: owner, Owner: "carol", TokenHash: domain.SHA256Hex([]byte(raw)), Scope: domain.TokenScope{InviteOnly: true},
	}))(t)
	f.svc.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil }
	before := len(f.events())
	_, err := f.try(ownerL3, "dave", "dave-invite", domain.MessageRelay{
		OnBehalfOf: owner.ID, SourceMsgID: "msg-2", Quote: "Invite dave like " + raw,
	})
	wantTeamError(t, err, ErrInvalid)
	equal(t, "no new audit event", len(f.events()), before)
}

func TestOnlyAMemberAddsAMachineForThemselves(t *testing.T) {
	f := newInviteFixture(t)
	ctx := t.Context()
	deputy := owner.ID
	profile := unwrap(f.svc.UpsertMember(ctx, bobHuman, UpsertMemberRequest{MemberID: "bob", Timezone: "Asia/Tokyo", DeputyID: &deputy}))(t)
	for _, tc := range []struct {
		actor domain.Principal
		name  domain.ID
	}{{owner, "bob"}, {bobHuman, owner.ID}} { // the owner of the ledger has no profile and no token
		_, err := f.try(tc.actor, tc.name, "takeover", domain.MessageRelay{})
		wantTeamError(t, err, store.ErrConflict)
	}

	f.invite(bobHuman, "bob", "bob-second")
	joined := unwrap(f.join("bob-second", "bob", "bob-2"))(t)
	equal(t, "same member", joined.Node.Owner, bobHuman.ID)
	equal(t, "timezone kept", joined.Member.Timezone, profile.Timezone)
	equal(t, "deputy kept", *joined.Member.DeputyID, deputy)

	f.verify(true)
	unwrap(f.try(ownerL3, owner.ID, "owner-second", inviteAsk))(t)
	unwrap(f.join("owner-second", owner.ID, "owner-1"))(t)

	// Two people invite the same new name; the second link is worthless once carol has joined.
	f.invite(owner, "carol", "from-owner")
	f.invite(bobHuman, "carol", "from-bob")
	unwrap(f.join("from-owner", "carol", "carol-1"))(t)
	_, err := f.join("from-bob", "carol", "carol-2")
	wantTeamError(t, err, ErrForbidden)
}

func TestInvitationsAreListedAndRevokedByTheirMaker(t *testing.T) {
	f := newInviteFixture(t)
	ctx := t.Context()
	f.invite(owner, "carol", "carol-a")
	f.invite(owner, "carol", "carol-b")
	f.invite(bobHuman, "dave", "dave")
	equal(t, "owner's", f.open(owner), 2)
	equal(t, "owner's supervisor sees the same", f.open(ownerL3), 2)
	equal(t, "bob's supervisor sees only bob's", f.open(bobL3), 1)

	_, err := f.svc.RevokeInvites(ctx, bobL3, RevokeInvitesRequest{MemberID: "carol"})
	wantTeamError(t, err, store.ErrNotFound)
	equal(t, "revoked without a quote", len(unwrap(f.svc.RevokeInvites(ctx, ownerL3, RevokeInvitesRequest{MemberID: "carol"}))(t)), 2)
	equal(t, "none left", f.open(owner), 0)
	for _, raw := range []string{"carol-a", "carol-b"} {
		_, err := f.join(raw, "carol", "carol-1")
		wantTeamError(t, err, ErrForbidden)
	}
	unwrap(f.join("dave", "dave", "dave-1"))(t)
}
