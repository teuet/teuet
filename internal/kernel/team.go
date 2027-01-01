package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// An invite principal carries the credential identity into Join, whose frozen
// signature only accepts a Principal. Other commands reject this namespace.
const invitePrefix = "invite:"

func memberID(id domain.ID) bool {
	return hasText(string(id)) && id != l0.ID && id != domain.KnownMemberID && !strings.HasPrefix(string(id), invitePrefix)
}

// credentialActive does not compare at with the time of creation: the clock may have stepped back since.
func credentialActive(expires, revoked *time.Time, at time.Time) bool {
	return revoked == nil && (expires == nil || at.Before(*expires))
}

func (s *service) IssueToken(ctx context.Context, actor domain.Principal, req IssueTokenRequest) (domain.PrincipalToken, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.PrincipalToken{}, ErrForbidden
	}
	return write(ctx, s, actor, func(c command) (domain.PrincipalToken, error) {
		if req.Scope.InviteOnly {
			return c.invite(req)
		}
		switch req.Principal.Kind {
		case domain.PrincipalRun:
			return domain.PrincipalToken{}, forbidden("run credentials come only with a lease")
		case domain.PrincipalHuman:
			member := req.Owner
			if member == actor.ID {
				member = req.Principal.ID
			}
			if member != actor.ID {
				return domain.PrincipalToken{}, forbidden(fmt.Sprintf("only %s can make human credentials of %s; a new member gets them by joining with an invitation", member, member))
			}
		case domain.PrincipalL3, domain.PrincipalNode, domain.PrincipalViewer:
			// A viewer reads as its name. The space owner in person may make one in any name.
			if req.Principal.Kind == domain.PrincipalViewer && !c.bySupervisor() {
				owner, err := c.teamOwnerID()
				if err != nil {
					return domain.PrincipalToken{}, err
				}
				if owner == actor.ID {
					break
				}
			}
			if err := c.requireOwnName(req.Owner, fmt.Sprintf("make %s credentials of", req.Principal.Kind)); err != nil {
				return domain.PrincipalToken{}, err
			}
		}
		return c.issueToken(req)
	})
}

func (c command) issueToken(req IssueTokenRequest) (domain.PrincipalToken, error) {
	if !validHash(req.TokenHash) || !memberID(req.Owner) || !authenticated(req.Principal) ||
		(req.ExpiresAt != nil && !utc(*req.ExpiresAt).After(c.at)) {
		return domain.PrincipalToken{}, invalid("invalid token identity, hash or expiry")
	}
	scope := req.Scope
	runScoped := scope.RunID != nil || scope.DossierID != nil || scope.LeaseEpoch != nil
	if (runScoped && req.Principal.Kind != domain.PrincipalRun) ||
		(scope.InviteOnly && req.Principal.Kind != domain.PrincipalHuman) {
		return domain.PrincipalToken{}, invalid("token scope does not match its principal")
	}
	if req.Principal.Kind == domain.PrincipalL3 && req.Principal.ID != req.Owner {
		return domain.PrincipalToken{}, invalid("a supervisor has the ID of its member")
	}
	if req.Principal.Kind == domain.PrincipalNode {
		if err := c.requireActiveNode(req.Principal.ID); err != nil {
			return domain.PrincipalToken{}, err
		}
	}
	id := c.s.ids.NewID()
	if scope.InviteOnly {
		id = domain.ID(invitePrefix + string(id))
	}
	label, _ := domain.RedactText(req.Label)
	token := domain.PrincipalToken{
		ID: id, Principal: req.Principal, Owner: req.Owner, TokenHash: req.TokenHash,
		Scope: scope, Label: label, CreatedBy: c.actor, CreatedAt: c.at, ExpiresAt: req.ExpiresAt,
	}
	if err := validateTokenBinding(c.ctx, c.tx, token, c.at); err != nil {
		return domain.PrincipalToken{}, err
	}
	node, err := c.tx.NodeByTokenHash(c.ctx, req.TokenHash)
	if err == nil && (token.Principal.Kind != domain.PrincipalNode || node.ID != token.Principal.ID) {
		return domain.PrincipalToken{}, store.ErrConflict
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return domain.PrincipalToken{}, err
	}
	return token, c.tx.InsertToken(c.ctx, token, c.event(domain.EventTokenIssued, domain.EntityToken, token.ID, nil))
}

func validateTokenBinding(ctx context.Context, r store.Reader, token domain.PrincipalToken, at time.Time) error {
	switch token.Principal.Kind {
	case domain.PrincipalHuman:
		if token.Scope.InviteOnly || token.Principal.ID == token.Owner {
			return nil
		}
	case domain.PrincipalL3:
		return nil
	case domain.PrincipalViewer:
		// A viewer is a standalone read-only credential, not a team member: it owns
		// itself, like a human's own token, with no separate "member" row (SPEC §9.2).
		if token.Principal.ID == token.Owner {
			return nil
		}
	case domain.PrincipalNode:
		node, err := r.Node(ctx, token.Principal.ID)
		if err != nil {
			return err
		}
		if node.Owner != token.Owner {
			return forbidden(fmt.Sprintf("node %s belongs to %s, who can make its credentials", node.ID, node.Owner))
		}
		return nil
	case domain.PrincipalRun:
		scope := token.Scope
		if scope.RunID == nil || *scope.RunID != token.Principal.ID || scope.DossierID == nil ||
			scope.LeaseEpoch == nil || *scope.LeaseEpoch <= 0 {
			return invalid("run token requires its run, dossier and lease epoch")
		}
		run, err := r.Run(ctx, *scope.RunID)
		if err != nil {
			return err
		}
		if run.DossierID == nil || *run.DossierID != *scope.DossierID ||
			!currentEpoch(run, *scope.LeaseEpoch) || (run.EndedAt == nil && leaseExpired(run, at)) {
			return ErrStaleEpoch
		}
		d, err := r.Dossier(ctx, *scope.DossierID)
		if err != nil {
			return err
		}
		if d.Owner == token.Owner && d.Intent.Rev == run.IntentRev {
			return nil
		}
	}
	return ErrForbidden
}

func (s *service) RevokeToken(ctx context.Context, actor domain.Principal, tokenID domain.ID) error {
	if actor.Kind != domain.PrincipalHuman {
		return ErrForbidden
	}
	return s.update(ctx, actor, func(c command) error { return c.revokeToken(tokenID) })
}

func (c command) revokeToken(id domain.ID) error {
	token, err := c.tx.Token(c.ctx, id)
	if err != nil || token.RevokedAt != nil {
		return err
	}
	if err := c.tx.RevokeToken(c.ctx, id, later(c.at, token.CreatedAt), c.event(domain.EventTokenRevoked, domain.EntityToken, id, nil)); err != nil {
		return err
	}
	return c.tellRevoked(token)
}

// tellRevoked tells whose credential it was who revoked it, or its maker when no person has that name. L0 revokes only for a retired node,
// which RetireNode tells.
func (c command) tellRevoked(token domain.PrincipalToken) error {
	member, what := token.Owner, fmt.Sprintf("%s credential %s", token.Principal.Kind, token.ID)
	if token.Principal.Kind == domain.PrincipalNode {
		what += fmt.Sprintf(" for node %s", token.Principal.ID)
	}
	person, err := hasPerson(c.ctx, c.tx, token.Owner)
	if err != nil {
		return err
	}
	if token.Scope.InviteOnly {
		member, what = token.CreatedBy.ID, fmt.Sprintf("invitation for %s", token.Owner)
	} else if !person {
		member = token.CreatedBy.ID
		what += fmt.Sprintf(" of %s", token.Owner)
	}
	if c.actor == l0 || c.actor.ID == member {
		return nil
	}
	if token.Label != "" {
		what += fmt.Sprintf(" (%s)", token.Label)
	}
	return c.tell(noticeRevoked+":"+string(token.ID), member, fmt.Sprintf("%s revoked your %s.", c.actor, what))
}

var (
	ErrInvitationUsed    = fmt.Errorf("%w: invitation was used", ErrForbidden)
	ErrInvitationExpired = fmt.Errorf("%w: invitation expired", ErrForbidden)
	ErrInvitationRevoked = fmt.Errorf("%w: invitation was revoked", ErrForbidden)
)

const invitationConsumed = "invitation_consumed"

func inactiveInvitation(ctx context.Context, r store.Reader, tok domain.PrincipalToken, at time.Time) error {
	if tok.RevokedAt != nil {
		rows, err := r.Audit(ctx, store.AuditFilter{EntityID: &tok.ID, Kinds: []domain.EventKind{domain.EventTokenRevoked}})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Detail.ReasonCode == invitationConsumed {
				return ErrInvitationUsed
			}
		}
		return ErrInvitationRevoked
	} else if expiry := tokenExpiry(tok); expiry != nil && !at.Before(*expiry) {
		return ErrInvitationExpired
	}
	return ErrForbidden
}

func (s *service) AuthenticateToken(ctx context.Context, tokenHash domain.Hash) (domain.AuthenticatedPrincipal, error) {
	if !validHash(tokenHash) {
		return domain.AuthenticatedPrincipal{}, ErrForbidden
	}
	at := utc(s.clock.Now())
	auth, err := read(ctx, s.db, func(r store.Reader) (domain.AuthenticatedPrincipal, error) {
		token, err := r.TokenByHash(ctx, tokenHash)
		if errors.Is(err, store.ErrNotFound) {
			node, err := r.NodeByTokenHash(ctx, tokenHash)
			if errors.Is(err, store.ErrNotFound) {
				err = ErrForbidden
			}
			return domain.AuthenticatedPrincipal{
				Principal: domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, Owner: node.Owner,
			}, err
		}
		if err != nil {
			return domain.AuthenticatedPrincipal{}, err
		}
		if !authenticated(token.Principal) || !tokenActive(token, at) {
			if token.Scope.InviteOnly {
				return domain.AuthenticatedPrincipal{}, inactiveInvitation(ctx, r, token, at)
			}
			return domain.AuthenticatedPrincipal{}, ErrForbidden
		}
		if err := validateTokenBinding(ctx, r, token, at); err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, ErrStaleEpoch) {
				err = ErrForbidden
			}
			return domain.AuthenticatedPrincipal{}, err
		}
		principal := token.Principal
		if principal.Kind == domain.PrincipalL3 {
			principal.ID = token.Owner // tokens of earlier versions carry a name of their own
		}
		if token.Scope.InviteOnly {
			if !strings.HasPrefix(string(token.ID), invitePrefix) {
				return domain.AuthenticatedPrincipal{}, ErrForbidden
			}
			principal.ID = token.ID
		}
		return domain.AuthenticatedPrincipal{
			Principal: principal, Owner: token.Owner, TokenID: token.ID, Scope: token.Scope,
		}, nil
	})
	if err != nil {
		return domain.AuthenticatedPrincipal{}, err
	}
	// Every authenticated L3 call advances the caller's L3 heartbeat, including
	// `l3 wait`'s own long-poll entry, outside the audit log (SPEC §7.4, §7.6, §7.8, K1). A write
	// failure here must still fail the call: an unrecorded heartbeat is exactly the condition the
	// l3_absent detector and Team view exist to catch honestly, so it cannot be swallowed silently.
	if auth.Principal.Kind == domain.PrincipalL3 {
		if err := s.db.RecordL3Heartbeat(ctx, auth.Owner, at); err != nil {
			return domain.AuthenticatedPrincipal{}, err
		}
	}
	return auth, nil
}

func (s *service) UpsertMember(ctx context.Context, actor domain.Principal, req UpsertMemberRequest) (domain.TeamMember, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.TeamMember{}, ErrForbidden
	}
	return write(ctx, s, actor, func(c command) (domain.TeamMember, error) {
		if err := c.requireOwnName(req.MemberID, "change the profile of"); err != nil {
			return domain.TeamMember{}, err
		}
		return c.upsertMember(req, domain.EventMemberUpdated)
	})
}

func (c command) upsertMember(req UpsertMemberRequest, kind domain.EventKind) (domain.TeamMember, error) {
	if !memberID(req.MemberID) || (req.DeputyID != nil && (!memberID(*req.DeputyID) || *req.DeputyID == req.MemberID)) {
		return domain.TeamMember{}, invalid("invalid member or deputy ID")
	}
	if req.Timezone == "" {
		req.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(req.Timezone); err != nil || req.Timezone == "Local" {
		return domain.TeamMember{}, invalid("timezone must be an IANA timezone")
	}
	before, err := c.tx.TeamMember(c.ctx, req.MemberID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return domain.TeamMember{}, err
	}
	member := domain.TeamMember{
		ID: req.MemberID, Timezone: req.Timezone, DeputyID: req.DeputyID,
		JoinedAt: c.at, UpdatedAt: c.at,
	}
	if err == nil {
		member.JoinedAt, member.UpdatedAt = before.JoinedAt, later(before.UpdatedAt, c.at)
	}
	member.NotificationPrefs, err = preferenceObject(req.NotificationPrefs, before.NotificationPrefs)
	if err != nil {
		return domain.TeamMember{}, err
	}
	if _, err := parseQuietWindow(member.NotificationPrefs); err != nil {
		return domain.TeamMember{}, err
	}
	member.AuthorizationPrefs, err = preferenceObject(req.AuthorizationPrefs, before.AuthorizationPrefs)
	if err != nil {
		return domain.TeamMember{}, err
	}
	return member, c.tx.UpsertTeamMember(c.ctx, member, c.event(kind, domain.EntityMember, member.ID, nil))
}

func preferenceObject(value, previous json.RawMessage) (json.RawMessage, error) {
	if len(value) == 0 {
		return domain.DefaultJSONObject(previous), nil
	}
	var prefs map[string]json.RawMessage
	if err := json.Unmarshal(value, &prefs); err != nil || prefs == nil {
		return nil, invalid("member preferences must be JSON objects")
	}
	if _, count := domain.RedactText(string(value)); count != 0 {
		return nil, invalid("member preferences contain sensitive text")
	}
	return json.Marshal(prefs)
}

func (s *service) CreateGrant(ctx context.Context, actor domain.Principal, req CreateGrantRequest) (domain.AuthorizationGrant, error) {
	if actor.Kind != domain.PrincipalHuman {
		return domain.AuthorizationGrant{}, ErrForbidden
	}
	if !memberID(req.GranteeID) || !hasText(req.Scope) {
		return domain.AuthorizationGrant{}, invalid("grant requires a member whose supervisor gets it and a scope")
	}
	scope := strings.TrimSpace(req.Scope)
	if _, _, err := domain.ParseAcceptanceGrantScope(scope); err != nil {
		return domain.AuthorizationGrant{}, invalid(err.Error())
	}
	repos, err := validateNonEmptyIDs(req.Repos)
	if err != nil {
		return domain.AuthorizationGrant{}, err
	}
	return write(ctx, s, actor, func(c command) (domain.AuthorizationGrant, error) {
		if err := c.authorizePlan(true); err != nil {
			return domain.AuthorizationGrant{}, err
		}
		if req.ExpiresAt != nil && !utc(*req.ExpiresAt).After(c.at) {
			return domain.AuthorizationGrant{}, invalid("grant expiry must be in the future")
		}
		grant := domain.AuthorizationGrant{
			ID: s.ids.NewID(), HumanID: actor.ID, GranteeID: req.GranteeID, Scope: scope,
			Repos: repos, CreatedAt: c.at, ExpiresAt: req.ExpiresAt,
		}
		return grant, c.tx.InsertGrant(ctx, grant, c.event(domain.EventGrantCreated, domain.EntityGrant, grant.ID, nil))
	})
}

func (s *service) RevokeGrant(ctx context.Context, actor domain.Principal, grantID domain.ID) error {
	if actor.Kind != domain.PrincipalHuman {
		return ErrForbidden
	}
	return s.update(ctx, actor, func(c command) error {
		if err := c.authorizePlan(true); err != nil {
			return err
		}
		grant, err := c.tx.Grant(ctx, grantID)
		if err != nil {
			return err
		}
		if grant.HumanID != actor.ID {
			return ErrForbidden
		}
		if grant.RevokedAt != nil {
			return nil
		}
		return c.tx.RevokeGrant(ctx, grant.ID, later(c.at, grant.CreatedAt), c.event(domain.EventGrantRevoked, domain.EntityGrant, grant.ID, nil))
	})
}

func (s *service) Join(ctx context.Context, actor domain.Principal, req JoinRequest) (JoinResult, error) {
	if actor.Kind != domain.PrincipalHuman {
		return JoinResult{}, ErrForbidden
	}
	if strings.HasPrefix(string(actor.ID), invitePrefix) {
		// The invite has no general human authority. Revalidate it before any
		// onboarding changes and use its issuer as the audit actor.
		return write(ctx, s, l0, func(c command) (JoinResult, error) {
			tok, err := c.tx.Token(ctx, actor.ID)
			if errors.Is(err, store.ErrNotFound) {
				return JoinResult{}, ErrForbidden
			}
			if err != nil {
				return JoinResult{}, err
			}
			if !tok.Scope.InviteOnly {
				return JoinResult{}, ErrForbidden
			}
			if !tokenActive(tok, c.at) {
				return JoinResult{}, inactiveInvitation(ctx, c.tx, tok, c.at)
			}
			if tok.Owner != req.MemberID {
				return JoinResult{}, fmt.Errorf("%w: invitation is for %s, not %s", ErrForbidden, tok.Owner, req.MemberID)
			}
			// The name may have joined after this invitation was made.
			taken, err := takenName(ctx, c.tx, req.MemberID, tok.CreatedBy.ID)
			if err != nil {
				return JoinResult{}, err
			}
			if taken {
				return JoinResult{}, fmt.Errorf("%w: %s is already a member; use an invitation that %s made, or join with %s's own human.token using --token-file", ErrForbidden, req.MemberID, req.MemberID, req.MemberID)
			}
			c.actor = tok.CreatedBy
			event := c.event(domain.EventTokenRevoked, domain.EntityToken, tok.ID, nil)
			event.Detail.ReasonCode = invitationConsumed
			if err := c.tx.RevokeToken(ctx, tok.ID, later(c.at, tok.CreatedAt), event); err != nil {
				return JoinResult{}, err
			}
			return c.join(req)
		})
	}
	if actor.ID != req.MemberID {
		return JoinResult{}, fmt.Errorf("%w: token belongs to %s, not %s; join with %s's own human.token using --token-file", ErrForbidden, actor.ID, req.MemberID, req.MemberID)
	}
	return write(ctx, s, actor, func(c command) (JoinResult, error) { return c.join(req) })
}

func (c command) join(req JoinRequest) (JoinResult, error) {
	// Another machine leaves the member's profile alone.
	if known, err := c.tx.TeamMember(c.ctx, req.MemberID); err == nil {
		req.Timezone, req.DeputyID = known.Timezone, known.DeputyID
	} else if !errors.Is(err, store.ErrNotFound) {
		return JoinResult{}, err
	}
	member, err := c.upsertMember(UpsertMemberRequest{
		MemberID: req.MemberID, Timezone: req.Timezone, DeputyID: req.DeputyID,
	}, domain.EventMemberJoined)
	if err != nil {
		return JoinResult{}, err
	}
	result := JoinResult{Member: member}
	result.HumanToken, err = c.issueToken(IssueTokenRequest{
		Principal: domain.Principal{ID: member.ID, Kind: domain.PrincipalHuman}, Owner: member.ID, TokenHash: req.HumanTokenHash,
	})
	if err != nil {
		return JoinResult{}, err
	}
	if req.L3TokenHash != nil {
		token, err := c.issueToken(IssueTokenRequest{
			Principal: domain.Principal{ID: member.ID, Kind: domain.PrincipalL3}, Owner: member.ID, TokenHash: *req.L3TokenHash,
		})
		if err != nil {
			return JoinResult{}, err
		}
		result.L3Token = &token
	}
	if req.Node != nil {
		nodeReq := *req.Node
		if nodeReq.Owner != "" && nodeReq.Owner != member.ID {
			return JoinResult{}, ErrForbidden
		}
		nodeReq.Owner = member.ID
		// A node registers its hashed credential in the legacy node record.
		if _, err := c.tx.TokenByHash(c.ctx, nodeReq.TokenHash); !errors.Is(err, store.ErrNotFound) {
			if err == nil {
				err = store.ErrConflict
			}
			return JoinResult{}, err
		}
		node, err := c.registerNode(nodeReq)
		if err != nil {
			return JoinResult{}, err
		}
		result.Node = &node
	}
	if err := c.ensureGenome(); err != nil {
		return JoinResult{}, err
	}
	result.ActiveRouter, result.ActivePolicy, err = activeGenomes(c.ctx, c.tx)
	if err == nil && result.Node != nil && len(result.Node.Repos) > 0 {
		result.Warnings, err = unregisteredSharedRepoWarnings(c.ctx, c.tx, result.Node.Repos)
	}
	return result, err
}

func (s *service) Tokens(ctx context.Context, owner *domain.ID) ([]domain.PrincipalToken, error) {
	return read(ctx, s.db, func(r store.Reader) ([]domain.PrincipalToken, error) {
		rows, err := r.Tokens(ctx, owner)
		return domain.NonNilSlice(rows), err
	})
}

// TokensAs is Tokens as actor may see them: their own, or for the space owner in person anyone's
// (SPEC §9.2). A nil owner means every credential actor may see.
func (s *service) TokensAs(ctx context.Context, actor domain.Principal, owner *domain.ID) ([]domain.PrincipalToken, error) {
	return read(ctx, s.db, func(r store.Reader) ([]domain.PrincipalToken, error) {
		if owner == nil {
			// Only the space owner passes for nobody's name.
			if err := requireMayRead(ctx, r, actor, ""); errors.Is(err, ErrForbidden) {
				owner = &actor.ID
			} else if err != nil {
				return nil, err
			}
		} else if err := requireMayRead(ctx, r, actor, *owner); err != nil {
			return nil, err
		}
		rows, err := r.Tokens(ctx, owner)
		return domain.NonNilSlice(rows), err
	})
}

func (s *service) Members(ctx context.Context) ([]domain.TeamMember, error) {
	return read(ctx, s.db, func(r store.Reader) ([]domain.TeamMember, error) {
		rows, err := r.TeamMembers(ctx)
		return domain.NonNilSlice(rows), err
	})
}

func (s *service) Grants(ctx context.Context, granteeID *domain.ID) ([]domain.AuthorizationGrant, error) {
	return read(ctx, s.db, func(r store.Reader) ([]domain.AuthorizationGrant, error) {
		rows, err := r.Grants(ctx, granteeID)
		return domain.NonNilSlice(rows), err
	})
}
