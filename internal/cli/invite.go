package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

const installScripts = "https://raw.githubusercontent.com/teuet/teuet/main/scripts/"

// invitation is what the inviter passes on. The link holds the secret and is shown only here.
type invitation struct {
	MemberID       domain.ID  `json:"member_id"`
	Link           string     `json:"link"`
	UnixCommand    string     `json:"unix_command"`
	WindowsCommand string     `json:"windows_command"`
	ExpiresAt      *time.Time `json:"expires_at"`
	SingleUse      bool       `json:"single_use"`
}

func newInvitation(link string, tok domain.PrincipalToken) invitation {
	return invitation{
		MemberID: tok.Owner, Link: link, ExpiresAt: tok.ExpiresAt, SingleUse: true,
		UnixCommand:    "curl -fsSL " + installScripts + "install.sh | sh -s -- --join " + domain.ShellQuote(link),
		WindowsCommand: "& ([scriptblock]::Create((Invoke-RestMethod -UseBasicParsing '" + installScripts + "install.ps1'))) -Join " + quotePowerShell(link),
	}
}

func (i invitation) text() string {
	return fmt.Sprintf(`Invitation for %s to join the team. It works once, until %s.

%s

Linux or macOS:
%s

Windows (PowerShell):
%s

On a shared machine, run teuet join alone and paste the link at the hidden prompt.
`, i.MemberID, inviteTime(i.ExpiresAt), i.Link, i.UnixCommand, i.WindowsCommand)
}

func inviteTime(at *time.Time) string {
	if at == nil {
		return "an unknown time"
	}
	return at.UTC().Format("2006-01-02 15:04 UTC")
}

func inviteName(p *options) (validate func() error, name func() domain.ID) {
	p.positionalUsage, p.maxPositional = "<name>", 1
	name = func() domain.ID { return domain.ID(strings.TrimSpace(strings.Join(p.positionals, ""))) }
	return func() error {
		if name() == "" {
			return errors.New("the name of the member is required")
		}
		return nil
	}, name
}

func inviteOperation(p *options, args []string) (parsedOp, error) {
	validate, name := inviteName(p)
	relay := relayFlags(p)
	return p.build(args, validate, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		if s.serverURL == "" {
			return opResult{}, errors.New("this server has no address for other machines; start it with --listen, or pass --server URL and --token-file")
		}
		raw, hash, err := api.GenerateToken()
		if err != nil {
			return opResult{}, err
		}
		words := relay()
		tok, err := s.l0.Invite(ctx, s.actor, kernel.InviteRequest{MessageRelay: words, MemberID: name(), TokenHash: hash})
		if err != nil {
			return opResult{}, goalRefused(err, s, words)
		}
		made := newInvitation(joinURL(s.serverURL, string(name()), raw), tok)
		return opResult{data: made, text: made.text()}, nil
	})
}

func inviteListOperation(p *options, args []string) (parsedOp, error) {
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		rows, err := s.l0.Invites(ctx, s.actor)
		return opResult{data: domain.NonNilSlice(rows), text: formatRows("unused invitations", rows, formatInvite)}, err
	})
}

func inviteRevokeOperation(p *options, args []string) (parsedOp, error) {
	validate, name := inviteName(p)
	return p.build(args, validate, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		rows, err := s.l0.RevokeInvites(ctx, s.actor, kernel.RevokeInvitesRequest{MemberID: name()})
		return opResult{data: rows, text: formatRows("revoked invitations", rows, formatInvite)}, err
	})
}

func formatInvite(t domain.PrincipalToken) string {
	return fmt.Sprintf("%s made %s, expires %s", t.Owner, inviteTime(&t.CreatedAt), inviteTime(t.ExpiresAt))
}
