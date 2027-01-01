package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// issueRunToken stores a run token below IssueToken, which refuses them, as an earlier version could have.
func issueRunToken(t *testing.T, svc Service, req IssueTokenRequest) {
	t.Helper()
	unwrap(write(t.Context(), svc.(*service), owner, func(c command) (domain.PrincipalToken, error) {
		return c.issueToken(req)
	}))(t)
}

func TestRunTokenOnlyActsForItsItemOwner(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	for _, p := range []domain.Principal{alice, bob} {
		unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: p.ID, Timezone: "UTC"}))(t)
	}
	draft := f.draft()
	draft.Owner = alice.ID
	d := unwrap(f.svc.CreateDossier(ctx, alice, draft))(t)
	run := f.start(d, domain.RunWorker)
	req := IssueTokenRequest{Owner: bob.ID, Principal: actorFor(run), TokenHash: domain.SHA256Hex([]byte("foreign run")),
		Scope: domain.TokenScope{RunID: &run.ID, DossierID: &d.ID, LeaseEpoch: &run.LeaseEpoch}}

	// No person mints a run credential, not even for their own item or as the space owner.
	for _, actor := range []domain.Principal{bob, alice, owner} {
		mint := req
		mint.Owner = actor.ID
		_, err := f.svc.IssueToken(ctx, actor, mint)
		wantTeamError(t, err, ErrForbidden)
	}

	// A foreign token is not stored, and one stored earlier does not authenticate.
	_, err := write(ctx, f.svc.(*service), owner, func(c command) (domain.PrincipalToken, error) {
		return c.issueToken(req)
	})
	wantTeamError(t, err, ErrForbidden)
	own := req
	own.Owner, own.TokenHash = alice.ID, domain.SHA256Hex([]byte("own run"))
	issueRunToken(t, f.svc, own)
	unwrap(f.svc.AuthenticateToken(ctx, own.TokenHash))(t)
	token := unwrap(f.db.tx.TokenByHash(ctx, own.TokenHash))(t)
	token.ID, token.Owner, token.TokenHash = "foreign", bob.ID, req.TokenHash
	unwrap(write(ctx, f.svc.(*service), owner, func(c command) (domain.PrincipalToken, error) {
		return token, c.tx.InsertToken(c.ctx, token, c.event(domain.EventTokenIssued, domain.EntityToken, token.ID, nil))
	}))(t)
	_, err = f.svc.AuthenticateToken(ctx, req.TokenHash)
	wantTeamError(t, err, ErrForbidden)
}
