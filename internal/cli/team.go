package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// maxJournalBytes bounds `teuet l3 journal set`'s stdin content (SPEC §8.3,
// requirement 1): generous for a status/todos/decisions/lessons writeup, small enough that a
// runaway redirect never silently reads an unbounded stream.
const maxJournalBytes = 256 * 1024

func parseTeamOperator(name string, p *options, args []string, input io.Reader) (parsedOp, error) {
	switch name {
	case "team":
		all := p.Bool("all", false, "include retired nodes")
		member := optional(p, "member", "filter by member ID", nonempty[domain.ID])
		dossier := optional(p, "dossier", "filter by dossier ID", nonempty[domain.ID])
		validate, window := windowFlags(p)
		return p.build(args, validate, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			m, err := resolveOptID(ctx, s, domain.EntityMember, *member)
			if err != nil {
				return opResult{}, err
			}
			d, err := resolveOptID(ctx, s, domain.EntityDossier, *dossier)
			if err != nil {
				return opResult{}, err
			}
			view, err := s.l0.TeamView(ctx, kernel.TeamFilter{MemberID: m, DossierID: d, Window: *window, All: *all})
			if err != nil {
				return opResult{}, err
			}
			return opResult{data: view, text: formatTeam(view)}, nil
		})
	case "token list":
		member := optional(p, "member", "filter by token owner", nonempty[domain.ID])
		return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			owner, err := resolveOptID(ctx, s, domain.EntityMember, *member)
			if err != nil {
				return opResult{}, err
			}
			rows, err := s.l0.Tokens(ctx, owner)
			return opResult{data: domain.NonNilSlice(rows), text: formatRows("tokens", rows, func(t domain.PrincipalToken) string {
				status := "active"
				switch {
				case t.RevokedAt != nil:
					status = "revoked"
				case t.ExpiresAt != nil && !s.now().Before(*t.ExpiresAt):
					status = "expired"
				case t.Scope.InviteOnly:
					status = "invite"
				}
				return fmt.Sprintf("%s %s %s (owner %s, %s) %s", shortID(t.ID), t.Principal.Kind, t.Principal.ID, t.Owner, status, t.Label)
			})}, err
		})
	case "token revoke":
		return revokeOperation(p, args, "token", domain.EntityToken, operatorLedger.RevokeToken)
	case "member list":
		return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			rows, err := s.l0.Members(ctx)
			return opResult{data: domain.NonNilSlice(rows), text: formatRows("members", rows, formatMember)}, err
		})
	case "member set":
		return memberSetOperation(p, args)
	case "grant add":
		return grantAddOperation(p, args)
	case "grant revoke":
		return revokeOperation(p, args, "grant", domain.EntityGrant, operatorLedger.RevokeGrant)
	case "verdict deny":
		idFlag := p.idArg("verdict", "verdict")
		reason := p.String("reason", "", "reason for denying the relayed or delegated verdict")
		var id domain.ID
		return p.build(args, func() (err error) {
			id, err = resolveIDArg("verdict", "verdict", *idFlag, p.positionals)
			return err
		}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			resolved, err := resolveID(ctx, s, domain.EntityVerdict, id)
			if err != nil {
				return opResult{}, err
			}
			v, err := s.l0.DenyVerdict(ctx, s.actor, kernel.DenyVerdictRequest{VerdictID: resolved, Reason: *reason})
			return summary(v, "verdict %s denied", shortID(v.ID)), err
		})
	case "l3 brief":
		owner := p.String("owner", "", "member ID (defaults to the authenticated human owner)")
		return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			id, err := resolveID(ctx, s, domain.EntityMember, domain.ID(strings.TrimSpace(*owner)))
			if err != nil {
				return opResult{}, err
			}
			brief, err := s.l0.L3Brief(ctx, s.actor, id)
			return opResult{data: brief, text: formatBrief(brief)}, err
		})
	case "l3 journal set":
		owner := p.String("owner", "", "member ID (defaults to the authenticated human owner)")
		ready := p.Bool("ready", false, "mark this journal ready to rotate onto")
		expected := optional(p, "expected-version", "required journal version from brief or show (0 for the first write)", strconv.Atoi)
		var content []byte
		parsed, err := p.build(args, func() error {
			if *expected == nil {
				return errors.New("--expected-version is required")
			}
			if **expected < 0 {
				return errors.New("--expected-version must be non-negative")
			}
			data, err := io.ReadAll(io.LimitReader(input, maxJournalBytes+1))
			if err != nil {
				return fmt.Errorf("l3 journal set: read content from stdin: %w", err)
			}
			if len(data) > maxJournalBytes {
				return fmt.Errorf("l3 journal set: content exceeds %d bytes", maxJournalBytes)
			}
			content = data
			return nil
		}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			id, err := resolveID(ctx, s, domain.EntityMember, domain.ID(strings.TrimSpace(*owner)))
			if err != nil {
				return opResult{}, err
			}
			h, err := s.l0.L3JournalSet(ctx, s.actor, kernel.L3JournalRequest{
				Owner: id, Content: string(content), Ready: *ready, ExpectedVersion: *expected,
			})
			return summary(h, "l3 journal v%d set for %s (ready=%v)", h.Version, h.MemberID, h.Ready), err
		})
		parsed.journalContent = content
		return parsed, err
	case "l3 journal show":
		owner := p.String("owner", "", "member ID (defaults to the authenticated human owner)")
		return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			id, err := resolveID(ctx, s, domain.EntityMember, domain.ID(strings.TrimSpace(*owner)))
			if err != nil {
				return opResult{}, err
			}
			h, err := s.l0.L3JournalShow(ctx, s.actor, id)
			return opResult{data: h, text: formatL3Journal(h)}, err
		})
	case "snapshot export":
		validate, window := windowFlags(p)
		return p.build(args, validate, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			result, err := s.l0.ExternalSnapshot(ctx, kernel.SnapshotRequest{Window: *window})
			return opResult{data: result}, err
		})
	default:
		return parsedOp{}, errors.New("unknown operator command; see teuet --help")
	}
}

func revokeOperation(p *options, args []string, label string, kind domain.EntityKind,
	revoke func(operatorLedger, context.Context, domain.Principal, domain.ID) error,
) (parsedOp, error) {
	idFlag := p.idArg(label, label)
	var id domain.ID
	return p.build(args, func() (err error) {
		id, err = resolveIDArg(label, label, *idFlag, p.positionals)
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		resolved, err := resolveID(ctx, s, kind, id)
		if err != nil {
			return opResult{}, err
		}
		if err := revoke(s.l0, ctx, s.actor, resolved); err != nil {
			return opResult{}, err
		}
		return summary(success{true}, "%s %s revoked", label, shortID(resolved)), nil
	})
}

func memberSetOperation(p *options, args []string) (parsedOp, error) {
	id := p.text("member", "team member ID")
	timezone := p.text("timezone", "IANA time zone")
	deputy := optional(p, "deputy", "deputy member ID", nonempty[domain.ID])
	headless := p.Bool("headless-l3", false, "enable restricted offline L3 continuity")
	authPrefs := optional(p, "authorization-prefs", `authorization preferences as a JSON object, e.g. {"protected_merge":"auto_when_green"}`, jsonObject)
	return p.build(args, func() error {
		if _, err := time.LoadLocation(*timezone); err != nil {
			return errors.New("--timezone must be an IANA time zone")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		member, err := resolveID(ctx, s, domain.EntityMember, domain.ID(*id))
		if err != nil {
			return opResult{}, err
		}
		deputyID, err := resolveOptID(ctx, s, domain.EntityMember, *deputy)
		if err != nil {
			return opResult{}, err
		}
		var prefs json.RawMessage
		if *authPrefs != nil {
			prefs = **authPrefs
		}
		result, err := s.l0.UpsertMember(ctx, s.actor, kernel.UpsertMemberRequest{
			MemberID: member, Timezone: *timezone, DeputyID: deputyID, HeadlessL3: *headless,
			AuthorizationPrefs: prefs,
		})
		return opResult{data: result, text: formatMember(result) + "\n"}, err
	})
}

func grantAddOperation(p *options, args []string) (parsedOp, error) {
	grantee := p.text("grantee", "L3 principal ID")
	scope := p.text("scope", "authorization scope")
	repos := repeated(p, "repo", "repository ID in scope (repeatable)", nonempty[domain.ID])
	expires := optional(p, "expires-at", "grant expiry in RFC3339", date)
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		repoIDs, err := resolveIDs(ctx, s, domain.EntityRepository, *repos)
		if err != nil {
			return opResult{}, err
		}
		grant, err := s.l0.CreateGrant(ctx, s.actor, kernel.CreateGrantRequest{
			GranteeID: domain.ID(*grantee), Scope: *scope, Repos: repoIDs, ExpiresAt: *expires,
		})
		return summary(grant, "grant %s created for %s (%s)", shortID(grant.ID), grant.GranteeID, grant.Scope), err
	})
}

type tokenMintConfig struct {
	req    kernel.IssueTokenRequest
	output outputMode
}

func parseTokenMint(args []string) (tokenMintConfig, error) {
	p := newOperatorOptions("token mint")
	member := p.String("member", "", "human owner of the token (required for an invite)")
	id := p.String("principal", "", "principal ID (defaults to member or current principal)")
	kind := p.String("kind", "human", "token principal kind: human, l3, node, run, or viewer")
	invite := p.Bool("invite", false, "mint a single-use join invite")
	headless := p.Bool("headless-l3", false, "restrict an L3 token to offline continuity")
	dossier := optional(p, "dossier", "run token dossier ID", nonempty[domain.ID])
	run := optional(p, "run", "run token run ID", nonempty[domain.ID])
	epoch := optional(p, "lease-epoch", "run token fencing epoch", positiveInt64)
	label := p.String("label", "", "label for identifying the token")
	expires := optional(p, "expires-at", "expiry in RFC3339", date)
	if err := p.parse(args); err != nil {
		return tokenMintConfig{}, err
	}
	req := kernel.IssueTokenRequest{
		Principal: domain.Principal{Kind: domain.PrincipalKind(*kind), ID: domain.ID(strings.TrimSpace(*id))},
		Owner:     domain.ID(strings.TrimSpace(*member)), Label: *label, ExpiresAt: *expires,
		Scope: domain.TokenScope{InviteOnly: *invite, HeadlessL3: *headless, DossierID: *dossier, RunID: *run, LeaseEpoch: *epoch},
	}
	switch req.Principal.Kind {
	case domain.PrincipalHuman, domain.PrincipalL3, domain.PrincipalNode, domain.PrincipalRun, domain.PrincipalViewer:
	default:
		return tokenMintConfig{}, errors.New("--kind must be human, l3, node, run, or viewer")
	}
	switch {
	case *invite && (req.Principal.Kind != domain.PrincipalHuman || req.Owner == ""):
		return tokenMintConfig{}, errors.New("--invite requires a human token and --member")
	case *headless && req.Principal.Kind != domain.PrincipalL3:
		return tokenMintConfig{}, errors.New("--headless-l3 requires --kind l3")
	case req.Principal.Kind == domain.PrincipalRun && (*dossier == nil || *run == nil || *epoch == nil):
		return tokenMintConfig{}, errors.New("--kind run requires --dossier, --run, and --lease-epoch")
	case req.Principal.Kind != domain.PrincipalRun && (*dossier != nil || *run != nil || *epoch != nil):
		return tokenMintConfig{}, errors.New("run scope options require --kind run")
	case (req.Principal.Kind == domain.PrincipalL3 || req.Principal.Kind == domain.PrincipalNode) && req.Principal.ID == "":
		return tokenMintConfig{}, errors.New("--kind l3 and --kind node require --principal")
	}
	return tokenMintConfig{req, p.outputMode()}, nil
}

func mintToken(ctx context.Context, target clientTarget, cfg tokenMintConfig, stdout io.Writer, jsonOut bool, dial commandDialer) error {
	client, err := dial(target.ClientConfig)
	if err != nil {
		return err
	}
	req := cfg.req
	var me api.AuthMeResponse
	if req.Owner == "" || (req.Scope.InviteOnly && target.BaseURL == "") {
		var err error
		me, err = client.Me(ctx)
		if err != nil {
			return err
		}
		if req.Owner == "" {
			req.Owner = me.Auth.Owner
			if req.Owner == "" && me.Auth.Principal.Kind == domain.PrincipalHuman {
				req.Owner = me.Auth.Principal.ID
			}
		}
	}
	if req.Principal.ID == "" {
		req.Principal.ID = req.Owner
		if req.Scope.RunID != nil {
			req.Principal.ID = *req.Scope.RunID
		}
	}
	raw, hash, err := api.GenerateToken()
	if err != nil {
		return err
	}
	req.TokenHash = hash
	token, err := client.IssueToken(ctx, req)
	if err != nil {
		return err
	}
	baseURL := cmp.Or(target.BaseURL, me.PublicURL)
	text := raw + "\n"
	join := ""
	if req.Scope.InviteOnly && baseURL != "" {
		join = joinURL(baseURL, string(req.Owner), raw)
		text += "join: " + join + "\n"
	}
	data := struct {
		domain.PrincipalToken
		Token   string `json:"token"`
		JoinURL string `json:"join_url,omitempty"`
	}{token, raw, join}
	return writeOperationOutput(stdout, opResult{data: data, text: text}, jsonOut)
}

func formatRows[T any](title string, rows []T, format func(T) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d)\n", title, len(rows))
	for _, row := range rows {
		fmt.Fprintln(&b, "  "+format(row))
	}
	return b.String()
}

// formatPage prints one TeamView history page (SPEC §14.1), naming the first screen's cursor
// when more rows wait past it.
func formatPage[T any](title string, page domain.TeamPage[T], format func(T) string) string {
	if page.NextCursor != "" {
		title = fmt.Sprintf("%s (showing %d of %d, more at cursor=%s)", title, len(page.Items), page.Total, page.NextCursor)
	}
	return formatRows(title, page.Items, format)
}

func formatMember(m domain.TeamMember) string {
	text := fmt.Sprintf("%s (%s)", m.ID, m.Timezone)
	if m.DeputyID != nil {
		text += " deputy=" + string(*m.DeputyID)
	}
	if m.HeadlessL3 {
		text += " headless L3"
	}
	return text
}

func formatTeam(v domain.TeamView) string {
	text := fmt.Sprintf("Team as of %s\n", v.AsOf.UTC().Format(time.RFC3339))
	text += formatRows("Members", v.Members, func(m domain.TeamMemberStatus) string {
		return fmt.Sprintf("%s · %d online nodes, %d active L3s, %d dossiers", formatMember(m.Member), m.OnlineNodes, m.ActiveL3Count, m.OwnedDossiers)
	})
	text += formatRows("Nodes", v.Nodes, formatTeamNode)
	formatSteer := func(s domain.TeamSteerRow) string {
		return fmt.Sprintf("%s %s on %s (%s): %s", shortID(s.ID), s.Author.ID, shortID(s.DossierID), s.Disposition, s.Summary)
	}
	text += formatPage("Steers", v.Steers, formatSteer)
	text += formatPage("Relayed and delegated verdicts", v.RelayedVerdicts, formatTeamVerdict)
	text += formatPage("Conflicts", v.Conflicts, func(c domain.TeamConflictRow) string {
		return fmt.Sprintf("%s on %s (%s)", shortID(c.Conflict.ID), shortID(c.Conflict.DossierID), pick(c.Open, "open", "resolved"))
	})
	return text + formatPage("Dissents", v.Dissents, formatSteer)
}

func formatTeamVerdict(v domain.TeamVerdictRow) string {
	text := fmt.Sprintf("%s %s on %s (%s by %s)", shortID(v.ID), v.Decision, shortID(v.DossierID), v.Provenance, v.Principal.ID)
	if v.OnBehalfOf != nil {
		text += " for " + string(*v.OnBehalfOf)
	}
	if v.DeniedAt != nil {
		text += " denied"
	} else if v.DenyEligible && v.DenyDeadline != nil {
		text += " deny by " + v.DenyDeadline.UTC().Format(time.RFC3339)
	}
	return text
}

func formatL3Journal(h domain.L3Journal) string {
	return fmt.Sprintf("l3 journal v%d for %s (ready=%v, by %s at %s)\n\n%s\n",
		h.Version, h.MemberID, h.Ready, h.CreatedBy.ID, h.CreatedAt.UTC().Format(time.RFC3339), h.Content)
}

func formatBrief(b domain.L3Brief) string {
	text := fmt.Sprintf("L3 brief for %s as of %s\n", b.Owner, b.AsOf.UTC().Format(time.RFC3339))
	if b.Known != nil && len(b.Known.Entries) > 0 {
		text += domain.RenderKnown(*b.Known)
	}
	if len(b.RecentKnownChanges) > 0 {
		text += formatRows("Recent space context changes", b.RecentKnownChanges, func(c domain.KnownChange) string {
			line := fmt.Sprintf("v%d by %s: %s", c.Version, c.Author.ID, c.What)
			if c.Reason != "" {
				line += " (reason: " + c.Reason + ")"
			}
			return line
		})
	}
	if b.KnownChangesTruncated {
		text += "(more space context changes omitted; see `teuet known history`)\n"
	}
	if b.IntentGuidance != "" {
		text += "Intent guidance:\n" + b.IntentGuidance + "\n"
	}
	if h := b.Journal; h != nil {
		text += fmt.Sprintf("Journal v%d (ready=%v, by %s at %s%s):\n%s\n",
			h.Version, h.Ready, h.Author, h.At.UTC().Format(time.RFC3339), pick(h.Truncated, ", truncated", ""), h.Body)
	} else {
		text += "Journal v0 (no journal yet)\n"
	}
	text += formatRows("Objectives", b.Objectives, func(o domain.BriefObjective) string {
		return fmt.Sprintf("%s %s", shortID(o.ID), o.Title)
	})
	text += formatRows("Escalations", b.Escalations, func(d domain.DossierWait) string {
		row := fmt.Sprintf("%s %s (%s)", shortID(d.DossierID), d.State, d.WaitingOn)
		if d.CancelledDependency() {
			row += fmt.Sprintf(" dependency %s is cancelled", shortID(d.Detail.Ref))
		}
		return row
	})
	text += formatRows("Open Asks", b.OpenAsks, func(a domain.Ask) string {
		return fmt.Sprintf("%s %s", shortID(a.ID), a.Question)
	})
	text += formatRows("Open conflicts", b.OpenConflicts, func(c domain.SteerConflict) string {
		return fmt.Sprintf("%s on %s", shortID(c.ID), shortID(c.DossierID))
	})
	text += formatRows("Open findings", b.OpenFindings, func(f domain.BriefFinding) string {
		return fmt.Sprintf("%s %s %s", shortID(f.ID), f.Category, f.Action)
	})
	return text + formatRows("Recent relayed verdicts", b.RecentRelayed, formatTeamVerdict)
}
