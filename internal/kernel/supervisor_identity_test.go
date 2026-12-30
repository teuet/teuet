package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

type identityFixture struct {
	Service
	db    store.Database
	clock *manualClock
	kr    domain.KeyResult
	d     domain.Dossier
}

func newIdentityFixture(t *testing.T) identityFixture {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock, ids := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}, &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), work.New(ids))
	obj := unwrap(svc.CreateObjective(ctx, aliceOwner, "Plan", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, aliceOwner, obj.ID, "Result"))(t)
	d := unwrap(svc.CreateDossier(ctx, aliceOwner, domain.DossierDraft{KRID: kr.ID, Owner: aliceOwner.ID, Intent: domain.IntentDraft{Goal: "Old item"}}))(t)
	return identityFixture{svc, db, clock, kr, d}
}

// TestSupervisorOfAnEarlierLedger: a supervisor that joined under a name of its own, one of them
// restricted, keeps its token, its items, its pins and its grant, and is one with the one of today.
func TestSupervisorOfAnEarlierLedger(t *testing.T) {
	ctx := t.Context()
	f := newIdentityFixture(t)
	svc, db, clock, kr, d := f.Service, f.db, f.clock, f.kr, f.d
	alice, supervisor, bob := aliceOwner, aliceSupervisor, domain.ID("bob")
	oldName := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	hash := func(s string) domain.Hash { return domain.SHA256Hex([]byte(s)) }

	check(t, db.Update(ctx, func(tx store.Tx) error {
		c := command{s: svc.(*service), ctx: ctx, tx: tx, actor: alice, at: clock.at}
		for _, id := range []domain.ID{"old", "second"} {
			tok := domain.PrincipalToken{ID: id, Principal: domain.Principal{ID: "alice-" + id, Kind: domain.PrincipalL3},
				Owner: alice.ID, TokenHash: hash(string(id)), CreatedBy: alice, CreatedAt: clock.at}
			if id == "old" {
				tok.Principal = oldName
			}
			check(t, tx.InsertToken(ctx, tok, c.event(domain.EventTokenIssued, domain.EntityToken, id, nil)))
		}
		return nil
	}))
	approach := func(actor domain.Principal, text string) (steer.Result, error) {
		rev := unwrap(svc.Dossier(ctx, d.ID))(t).Rev
		return svc.ApplySteer(ctx, actor, steer.Request{DossierID: d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating,
			Scope: domain.SteerApproach, Payload: domain.SteerPayload{Approach: &text}})
	}
	// A steer and a limit as the earlier version wrote them.
	check(t, db.Update(ctx, func(tx store.Tx) error {
		cur := unwrap(tx.Dossier(ctx, d.ID))(t)
		c := command{s: svc.(*service), ctx: ctx, tx: tx, actor: oldName, at: clock.at}
		limit := domain.RunLimit{Scope: kr.ID, Max: 1, Setting: domain.Setting{By: oldName, At: clock.at, Pin: true}}
		check(t, tx.SetRunLimit(ctx, kr.ID, &limit, c.event(domain.EventLimitSet, domain.EntityLimit, kr.ID, nil)))
		text, applied := "old approach", cur.Rev+1
		s := domain.Steer{ID: "old-steer", DossierID: d.ID, Author: oldName, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			BaseRev: &cur.Rev, AppliedRev: &applied, Payload: domain.SteerPayload{Approach: &text}, Disposition: domain.SteerApplied, CreatedAt: clock.at}
		return tx.InsertSteer(ctx, s, c.event(domain.EventSteerApplied, domain.EntitySteer, s.ID, &d.ID))
	}))

	for _, raw := range []string{"old", "second"} {
		clock.at = clock.at.Add(time.Minute)
		equal(t, "principal of token "+raw, unwrap(svc.AuthenticateToken(ctx, hash(raw)))(t).Principal, supervisor)
	}
	beats := unwrap(read(ctx, db, func(r store.Reader) ([]domain.L3Heartbeat, error) { return r.L3Heartbeats(ctx) }))(t)
	equal(t, "one row for the member", len(beats), 1)
	equal(t, "last seen", beats[0], domain.L3Heartbeat{MemberID: alice.ID, LastSeenAt: clock.at})

	unwrap(approach(supervisor, "new approach"))(t)
	notified := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSteerOverrideNotified}}))(t)
	equal(t, "own earlier steer is no correction of somebody else", len(notified), 0)
	unwrap(approach(alice, "approach of the person"))(t)
	notified = unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSteerOverrideNotified}}))(t)
	equal(t, "the person and the supervisor stay two", len(notified), 1)
	check(t, svc.SetRunLimit(ctx, supervisor, kr.ID, new(2), domain.Setting{Pin: true}))

	peer := domain.Principal{ID: bob, Kind: domain.PrincipalL3}
	if _, err := approach(peer, "not mine"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("supervisor of bob changed an item of alice: %v", err)
	}

	grant := domain.AuthorizationGrant{HumanID: alice.ID, GranteeID: oldName.ID, Scope: "acceptance", CreatedAt: clock.at}
	covers := func(actor domain.Principal, item domain.Dossier) bool {
		return unwrap(write(ctx, svc.(*service), actor, func(c command) (bool, error) { return c.grants().accepts(grant, actor, item, c.at) }))(t)
	}
	equal(t, "earlier grant", covers(supervisor, d), true)
	equal(t, "grant for the supervisor of somebody else", covers(peer, d), false)
	theirs, older := d, d
	theirs.Owner, older.Owner = bob, oldName.ID
	equal(t, "older item with the supervisor as owner", covers(supervisor, older), true)
	grant.GranteeID = bob
	equal(t, "a grant of alice says nothing about an item of bob", covers(peer, theirs), false)

	check(t, svc.RevokeToken(ctx, alice, "old"))
	_, err := svc.AuthenticateToken(ctx, hash("old"))
	wantTeamError(t, err, ErrForbidden)
	_, err = svc.IssueToken(ctx, alice, IssueTokenRequest{Owner: alice.ID, Principal: oldName, TokenHash: hash("third")})
	wantTeamError(t, err, ErrInvalid)
}

// TestPersonAndSupervisorStayApart: both have one ID, so what one did must never answer for the other.
func TestPersonAndSupervisorStayApart(t *testing.T) {
	f := newIdentityFixture(t)
	ctx := t.Context()
	say := func(actor domain.Principal) steer.Result {
		note := "Note of " + actor.String()
		return unwrap(f.ApplySteer(ctx, actor, steer.Request{DossierID: f.d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
			Payload: domain.SteerPayload{Note: &note}, ActionToken: "portal:one"}))(t)
	}
	first := say(aliceOwner)
	equal(t, "token of the person", unwrap(f.ActionResult(ctx, aliceSupervisor, "portal:one"))(t).Found, false)
	second := say(aliceSupervisor)
	equal(t, "two notes", first.Steer.ID != second.Steer.ID, true)
	equal(t, "author", second.Steer.Author, aliceSupervisor)
	if text := second.Steer.Author.String(); text == aliceOwner.String() || !strings.Contains(text, "supervisor") {
		t.Fatalf("a supervisor reads as %q", text)
	}
}
