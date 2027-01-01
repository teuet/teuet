package kernel

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// inviteLifetime is the longest an invitation works, whatever its token says (SPEC §9.2).
const inviteLifetime = 24 * time.Hour

// InviteRequest invites one member by name. A supervisor adds the words of its person.
type InviteRequest struct {
	domain.MessageRelay
	MemberID  domain.ID   `json:"member_id"`
	TokenHash domain.Hash `json:"token_hash"`
}

// RevokeInvitesRequest names the member whose unused invitations are withdrawn.
type RevokeInvitesRequest struct {
	MemberID domain.ID `json:"member_id"`
}

// invitationSecret finds an invitation link or the bare token made by api.GenerateToken.
var invitationSecret = regexp.MustCompile(`(?is)#member=.*token=|[0-9a-f]{64}`)

const invitationSecretRefusal = "the quote holds an invitation link or its token; quote only the words that ask for the invitation"

// Invite makes an invitation for one name that works once and expires after 24 hours (SPEC §9.2).
func (s *service) Invite(ctx context.Context, actor domain.Principal, req InviteRequest) (domain.PrincipalToken, error) {
	if invitationSecret.MatchString(req.Quote) {
		return domain.PrincipalToken{}, invalid(invitationSecretRefusal)
	}
	return goalMutation(ctx, s, actor, req.MessageRelay, false, func(c command) (domain.PrincipalToken, error) {
		if c.relay != nil && req.MemberID != c.relay.OnBehalfOf && !saysName(req.Quote, string(req.MemberID)) {
			return domain.PrincipalToken{}, forbidden(fmt.Sprintf("the quoted words do not name %s; the person says the name or runs the command", req.MemberID))
		}
		// The token route also accepts digests of caller-generated bearer tokens.
		for _, raw := range strings.FieldsFunc(req.Quote, func(r rune) bool { return r <= ' ' || r >= 127 || r == ',' }) {
			hash := domain.SHA256Hex([]byte(raw))
			if hash == req.TokenHash {
				return domain.PrincipalToken{}, invalid(invitationSecretRefusal)
			}
			tok, err := c.tx.TokenByHash(c.ctx, hash)
			if tok.Scope.InviteOnly {
				return domain.PrincipalToken{}, invalid(invitationSecretRefusal)
			}
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return domain.PrincipalToken{}, err
			}
		}
		return c.invite(IssueTokenRequest{
			Principal: domain.Principal{ID: req.MemberID, Kind: domain.PrincipalHuman}, Owner: req.MemberID,
			TokenHash: req.TokenHash, Scope: domain.TokenScope{InviteOnly: true},
		})
	})
}

// saysName reports whether text holds name as a word of its own, compared without case.
func saysName(text, name string) bool {
	const boundary = `[\p{Han}]|[^\p{L}\p{M}\p{N}]`
	match, _ := regexp.MatchString(`(?i)(?:^|`+boundary+`)`+regexp.QuoteMeta(name)+`(?:$|`+boundary+`)`, text)
	return name != "" && match
}

// invite holds the rules of every invitation, also of one made through the token route.
func (c command) invite(req IssueTokenRequest) (domain.PrincipalToken, error) {
	if c.bySupervisor() {
		return domain.PrincipalToken{}, forbidden("a supervisor invites with `teuet invite`, its own credential and the words of its person; the person can run the same command")
	}
	taken, err := takenName(c.ctx, c.tx, req.Owner, c.actor.ID)
	if err != nil {
		return domain.PrincipalToken{}, err
	}
	if taken {
		return domain.PrincipalToken{}, fmt.Errorf("%w: %s is already a member; only %s or their supervisor can invite them to add a machine", store.ErrConflict, req.Owner, req.Owner)
	}
	limit := c.at.Add(inviteLifetime)
	if req.ExpiresAt == nil {
		req.ExpiresAt = &limit
	} else if req.ExpiresAt.After(limit) {
		return domain.PrincipalToken{}, invalid("an invitation is valid for at most 24 hours")
	}
	return c.issueToken(req)
}

// takenName reports whether name is known and not actor, so that actor cannot invite it. This also holds
// for a name without a person: whoever made its credentials would keep them after somebody joined.
func takenName(ctx context.Context, r store.Reader, name, actor domain.ID) (bool, error) {
	if name == actor {
		return false, nil
	}
	return knownPerson(ctx, r, name)
}

// requireOwnName lets only the person called name act for it. For a name without a person, new or of
// an extension, only the space owner in person and whoever invited it do, so that nobody else can
// keep the invited person from joining (SPEC §9.2).
func (c command) requireOwnName(name domain.ID, action string) error {
	if name == c.actor.ID {
		return nil
	}
	person, err := hasPerson(c.ctx, c.tx, name)
	if err != nil {
		return err
	}
	if person {
		return forbidden(fmt.Sprintf("%s is already a member; only %s can %s %s", name, name, action, name))
	}
	spaceOwner, err := c.teamOwnerID()
	if err != nil || spaceOwner == "" || c.actor.ID == spaceOwner && !c.bySupervisor() {
		return err // the first person who writes to an empty ledger becomes its owner
	}
	tokens, err := c.tx.Tokens(c.ctx, &name)
	if err != nil || slices.ContainsFunc(tokens, func(tok domain.PrincipalToken) bool {
		return tok.Scope.InviteOnly && tok.CreatedBy.ID == c.actor.ID && tokenActive(tok, c.at)
	}) {
		return err
	}
	return forbidden(fmt.Sprintf("nobody has joined as %s; only %s in person or a member with an open invitation for %s can %s %s", name, spaceOwner, name, action, name))
}

// hasPerson reports whether somebody acts as id: it has a human credential, also a revoked one, or
// made credentials, as the owner of the ledger did.
func hasPerson(ctx context.Context, r store.Reader, id domain.ID) (bool, error) {
	tokens, err := r.Tokens(ctx, nil)
	return slices.ContainsFunc(tokens, func(tok domain.PrincipalToken) bool {
		return tok.CreatedBy.ID == id || tok.Owner == id && tok.Principal.Kind == domain.PrincipalHuman && !tok.Scope.InviteOnly
	}), err
}

// knownPerson reports whether id already names somebody here. The owner of the ledger may have
// neither a profile nor a token, but made the first credential of everybody else.
func knownPerson(ctx context.Context, r store.Reader, id domain.ID) (bool, error) {
	if _, err := r.TeamMember(ctx, id); !errors.Is(err, store.ErrNotFound) {
		return err == nil, err
	}
	tokens, err := r.Tokens(ctx, nil)
	for _, tok := range tokens {
		if tok.CreatedBy.ID == id || (tok.Owner == id && !tok.Scope.InviteOnly) {
			return true, nil
		}
	}
	return false, err
}

// tokenActive also limits invitations of earlier versions, which carry no expiry.
func tokenActive(tok domain.PrincipalToken, at time.Time) bool {
	return credentialActive(tokenExpiry(tok), tok.RevokedAt, at)
}

func tokenExpiry(tok domain.PrincipalToken) *time.Time {
	limit := tok.CreatedAt.Add(inviteLifetime)
	if tok.Scope.InviteOnly && (tok.ExpiresAt == nil || tok.ExpiresAt.After(limit)) {
		return &limit
	}
	return tok.ExpiresAt
}

// Invites returns the invitations that actor or their supervisor made and that would be accepted now.
func (s *service) Invites(ctx context.Context, actor domain.Principal) ([]domain.PrincipalToken, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return nil, ErrForbidden
	}
	return read(ctx, s.db, func(r store.Reader) ([]domain.PrincipalToken, error) {
		return openInvites(ctx, r, actor.ID, nil, utc(s.clock.Now()))
	})
}

func openInvites(ctx context.Context, r store.Reader, maker domain.ID, member *domain.ID, at time.Time) ([]domain.PrincipalToken, error) {
	tokens, err := r.Tokens(ctx, member)
	if err != nil {
		return nil, err
	}
	open := []domain.PrincipalToken{}
	for _, tok := range tokens {
		if !tok.Scope.InviteOnly || tok.CreatedBy.ID != maker || !canPlan(tok.CreatedBy) || !tokenActive(tok, at) {
			continue
		}
		if taken, err := takenName(ctx, r, tok.Owner, maker); err != nil {
			return nil, err
		} else if taken {
			continue
		}
		tok.ExpiresAt = tokenExpiry(tok)
		open = append(open, tok)
	}
	return open, nil
}

// RevokeInvites withdraws every unused invitation for one name that actor or their supervisor made.
func (s *service) RevokeInvites(ctx context.Context, actor domain.Principal, req RevokeInvitesRequest) ([]domain.PrincipalToken, error) {
	if !canPlan(actor) {
		return nil, ErrForbidden
	}
	return mutate(ctx, s, actor, actor.Kind == domain.PrincipalL3, func(c command) ([]domain.PrincipalToken, error) {
		open, err := openInvites(ctx, c.tx, actor.ID, &req.MemberID, c.at)
		if err != nil {
			return nil, err
		}
		if len(open) == 0 {
			return nil, fmt.Errorf("%w: you have no unused invitation for %s", store.ErrNotFound, req.MemberID)
		}
		for _, tok := range open {
			if err := c.revokeToken(tok.ID); err != nil {
				return nil, err
			}
		}
		return open, nil
	})
}
