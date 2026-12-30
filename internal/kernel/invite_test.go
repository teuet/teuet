package kernel

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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

func TestSupervisorInvitesOnlyWhenTheWordsAskForIt(t *testing.T) {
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
		{"Please invite @carol\nto the team.", "carol", true},
		{"Could you add carol to our project?", "carol", true},
		{"Invite carol-ann", "carol-ann", true},
		{"Invite ΝΊΚΟΣ", "νίκος", true},
		{"邀请carol", "carol", true},
		{"请邀请carol加入", "carol", true},
		{"邀请小明。", "小明", true},
		{"Add my laptop", owner.ID, true},
		{"Invite me, please", owner.ID, true},
		{"do not invite carol", "carol", false},
		{"Don't invite carol", "carol", false},
		{"Never invite carol to the team", "carol", false},
		{"Invite carol?", "carol", false},
		{"Invite carol. Actually, don't.", "carol", false},
		{"Invite carol if bob agrees", "carol", false},
		{"Invite everyone but carol", "carol", false},
		{"I did invite carol", "carol", false},
		{"carol", "carol", false},
		{"不要邀请carol", "carol", false},
		{"邀请carol了吗", "carol", false},
		{"Invite dave", "carol", false},
		{"Invite carolina", "carol", false},
		{"Invite carol2", "carol", false},
		{"Invite carol-ann", "carol", false},
		{"Invite ann.carol", "carol", false},
		{"Invite me", "carol", false},
		{"Add my laptop", "carol", false},
		{"Do not add my laptop", owner.ID, false},
	} {
		before := len(f.events())
		_, err := f.try(ownerL3, tc.name, fmt.Sprint("said-", i), domain.MessageRelay{OnBehalfOf: owner.ID, SourceMsgID: "msg-1", Quote: tc.quote})
		if tc.ok {
			if err != nil {
				t.Errorf("%q for %s: %v", tc.quote, tc.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "not a plain request to invite "+string(tc.name)) || !strings.Contains(err.Error(), "runs the same command") {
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
	wantTeamError(t, err, ErrForbidden)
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

	f.svc.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil }
	unwrap(f.try(ownerL3, owner.ID, "owner-second", domain.MessageRelay{OnBehalfOf: owner.ID, SourceMsgID: "msg-1", Quote: "Add another machine"}))(t)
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

func (f *inviteFixture) notices() (all []domain.Alert) {
	f.t.Helper()
	open := unwrap(read(f.t.Context(), f.svc.db, func(r store.Reader) ([]domain.Alert, error) {
		return r.Alerts(f.t.Context(), ptr(domain.AlertOpen))
	}))(f.t)
	for _, a := range open {
		if a.Kind == domain.AlertNotice {
			all = append(all, a)
		}
	}
	return all
}

// One rule for a name: once it is a member, only that member acts for it (SPEC §7.6, §9.2).
func TestOnlyTheMemberActsForTheirName(t *testing.T) {
	f := newInviteFixture(t)
	ctx := t.Context()
	n := 0
	hash := func() domain.Hash { n++; return domain.SHA256Hex([]byte(fmt.Sprint("credential-", n))) }
	mint := func(kind domain.PrincipalKind, id domain.ID) func(domain.Principal, domain.ID) error {
		return func(actor domain.Principal, name domain.ID) error {
			_, err := f.svc.IssueToken(ctx, actor, IssueTokenRequest{Principal: domain.Principal{ID: id, Kind: kind}, Owner: name, TokenHash: hash()})
			return err
		}
	}
	register := func(actor domain.Principal, name domain.ID) error {
		_, err := f.svc.RegisterNode(ctx, actor, RegisterNodeRequest{ID: domain.ID(fmt.Sprint("node-", n)), Owner: name, TokenHash: hash()})
		return err
	}
	profile := func(actor domain.Principal, name domain.ID) error {
		_, err := f.svc.UpsertMember(ctx, actor, UpsertMemberRequest{MemberID: name, Timezone: "Asia/Tokyo"})
		return err
	}
	check(t, func() error {
		_, err := f.svc.RegisterNode(ctx, owner, RegisterNodeRequest{ID: "carol-1", Owner: "carol", TokenHash: hash()})
		return err
	}())
	for _, tc := range []struct {
		what  string
		do    func(domain.Principal, domain.ID) error
		actor domain.Principal
		name  domain.ID
		says  string // who can do it; empty when it works
	}{
		{"node credential of a member", mint(domain.PrincipalNode, "bob-1"), owner, "bob", "only bob can"},
		{"node of a member under an own name", mint(domain.PrincipalNode, "bob-1"), owner, owner.ID, "belongs to bob"},
		{"own node credential", mint(domain.PrincipalNode, "bob-1"), bobHuman, "bob", ""},
		{"node credential of a free name", mint(domain.PrincipalNode, "carol-1"), owner, "carol", ""},
		{"human credential of a member", mint(domain.PrincipalHuman, "bob"), owner, "bob", "only bob can"},
		{"human credential of a member under an own name", mint(domain.PrincipalHuman, "bob"), owner, owner.ID, "only bob can"},
		{"supervisor credential of a member", mint(domain.PrincipalL3, "bob"), owner, "bob", "only bob can"},
		{"node registration for a member", register, owner, "bob", "only bob can"},
		{"node registration for the ledger owner", register, bobHuman, owner.ID, "only " + string(owner.ID) + " can"},
		{"own node registration", register, bobHuman, "bob", ""},
		{"node registration for a free name", register, owner, "dave", ""},
		{"profile of a member", profile, owner, "bob", "only bob can"},
		{"own profile", profile, bobHuman, "bob", ""},
		{"profile of an extension", profile, owner, "tracker", ""},
		{"credential of an extension", mint(domain.PrincipalL3, "tracker"), owner, "tracker", ""},
		{"profile of an extension again", profile, owner, "tracker", ""},
		{"credential of an extension again", mint(domain.PrincipalL3, "tracker"), bobHuman, "tracker", ""},
	} {
		before := len(f.events())
		err := tc.do(tc.actor, tc.name)
		if tc.says == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.what, err)
			}
			continue
		}
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want a refusal that says %q", tc.what, err, tc.says)
		}
		if len(f.events()) != before {
			t.Errorf("%s: the refusal wrote to the ledger", tc.what)
		}
	}
	// Nobody joins under a name whose credentials somebody else holds.
	_, err := f.try(owner, "tracker", "tracker", domain.MessageRelay{})
	wantTeamError(t, err, store.ErrConflict)
}

func TestSecondMachineKeepsTheProfile(t *testing.T) {
	for _, raw := range []string{"bob-second", "bob-1-human"} { // an invitation of their own, their human.token
		f := newInviteFixture(t)
		deputy := owner.ID
		unwrap(f.svc.UpsertMember(t.Context(), bobHuman, UpsertMemberRequest{MemberID: "bob", Timezone: "Asia/Tokyo", DeputyID: &deputy}))(t)
		f.invite(bobHuman, "bob", "bob-second")
		member := unwrap(f.join(raw, "bob", "bob-2"))(t).Member
		if member.Timezone != "Asia/Tokyo" || member.DeputyID == nil || *member.DeputyID != deputy {
			t.Errorf("joined with %s: time zone %s, deputy %v", raw, member.Timezone, member.DeputyID)
		}
	}
}

func TestOwnerHearsWhoRevokedTheirCredential(t *testing.T) {
	f := newInviteFixture(t)
	ctx := t.Context()
	bobs := unwrap(f.svc.Tokens(ctx, ptr(bobHuman.ID)))(t)
	human := bobs[slices.IndexFunc(bobs, func(tok domain.PrincipalToken) bool {
		return tok.Principal.Kind == domain.PrincipalHuman && !tok.Scope.InviteOnly
	})]
	node := unwrap(f.svc.IssueToken(ctx, bobHuman, IssueTokenRequest{Principal: domain.Principal{ID: "bob-1", Kind: domain.PrincipalNode},
		Owner: "bob", Label: "laptop", TokenHash: domain.SHA256Hex([]byte("bob-1-second"))}))(t)
	viewer := unwrap(f.svc.IssueToken(ctx, bobHuman, IssueTokenRequest{Principal: domain.Principal{ID: "demo", Kind: domain.PrincipalViewer},
		Owner: "demo", TokenHash: domain.SHA256Hex([]byte("demo"))}))(t)
	tracker := unwrap(f.svc.IssueToken(ctx, bobHuman, IssueTokenRequest{Principal: domain.Principal{ID: "tracker", Kind: domain.PrincipalL3},
		Owner: "tracker", TokenHash: domain.SHA256Hex([]byte("tracker"))}))(t)
	who := string(owner.ID)
	for _, tc := range []struct {
		tok  domain.PrincipalToken
		by   domain.Principal
		says string // empty when nobody is told
	}{
		{human, owner, who + " revoked your human credential " + string(human.ID) + "."},
		{node, owner, who + " revoked your node credential " + string(node.ID) + " for node bob-1 (laptop)."},
		{viewer, owner, who + " revoked your viewer credential " + string(viewer.ID) + " of demo."},
		{tracker, owner, who + " revoked your l3 credential " + string(tracker.ID) + " of tracker."},
		{f.invite(bobHuman, "carol", "carol"), owner, who + " revoked your invitation for carol."},
		{f.invite(bobHuman, "dave", "dave"), bobHuman, ""},
	} {
		before := len(f.notices())
		check(t, f.svc.RevokeToken(ctx, tc.by, tc.tok.ID))
		check(t, f.svc.RevokeToken(ctx, tc.by, tc.tok.ID)) // a second time says nothing new
		told := f.notices()[before:]
		if tc.says == "" {
			equal(t, "own revocation", len(told), 0)
			continue
		}
		if len(told) != 1 || told[0].Addressee != bobHuman.ID || told[0].Message != tc.says {
			t.Errorf("notices = %+v, want one to bob: %q", told, tc.says)
		}
	}

	before := len(f.notices())
	check(t, f.svc.RetireNode(ctx, owner, RetireNodeRequest{NodeID: "bob-1", Reason: "stolen"}))
	told := f.notices()[before:]
	if len(told) != 1 || told[0].Addressee != bobHuman.ID || !strings.Contains(told[0].Message, who+" retired your node bob-1") {
		t.Errorf("notices of the retirement = %+v", told)
	}
	f.clock.at = f.clock.at.Add(endlessNoticeFor)
	check(t, f.svc.update(ctx, l0, func(c command) error { return c.sweepNotices() }))
	equal(t, "notices after 48 hours", len(f.notices()), 0)
}

func TestCredentialsWorkAfterTheClockStepsBack(t *testing.T) {
	f := newInviteFixture(t)
	f.invite(owner, "carol", "carol")
	f.invite(owner, "dave", "dave")
	f.clock.at = f.clock.at.Add(-5 * time.Minute)
	equal(t, "listed", f.open(owner), 2)
	unwrap(f.join("carol", "carol", "carol-1"))(t)
	unwrap(f.svc.RevokeInvites(t.Context(), owner, RevokeInvitesRequest{MemberID: "dave"}))(t)
	unwrap(f.svc.AuthenticateToken(t.Context(), domain.SHA256Hex([]byte("bob-1-human"))))(t)
}

func TestInvitationsForAJoinedNameAreNotListed(t *testing.T) {
	f := newInviteFixture(t)
	f.invite(owner, "dave", "first")
	f.invite(owner, "dave", "second")
	f.invite(bobHuman, "dave", "from-bob")
	unwrap(f.join("first", "dave", "dave-1"))(t)
	f.invite(domain.Principal{ID: "dave", Kind: domain.PrincipalHuman}, "dave", "own")
	for _, tc := range []struct {
		maker domain.ID
		want  int
	}{{owner.ID, 0}, {"bob", 0}, {"dave", 1}} {
		equal(t, "invitations of "+string(tc.maker), f.open(domain.Principal{ID: tc.maker, Kind: domain.PrincipalHuman}), tc.want)
	}
}
