package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// Client is the unified authenticated HTTP client over either a remote URL or a local Unix socket.
// It satisfies nodeagent.KernelClient and nodeagent.CASPresigner in addition to human/L3/team operations.
type Client struct {
	l3Session string
	baseURL   string
	token     string
	http      *http.Client
}

var (
	_ nodeagent.KernelClient    = (*Client)(nil)
	_ nodeagent.CASPresigner    = (*Client)(nil)
	_ nodeagent.ArtifactFetcher = (*Client)(nil)
)

// NewClient constructs an authenticated API client for either a network URL or a local Unix socket.
func NewClient(cfg ClientConfig) (*Client, error) {
	client := http.Client{}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	// Redirects can change a mutation's method or destination.
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if cfg.Token != "" && !validToken(cfg.Token) {
		return nil, errors.New("invalid API token format")
	}
	base := cfg.BaseURL
	if base == "" {
		if cfg.UnixSocket == "" {
			return nil, errors.New("API base URL or Unix socket is required")
		}
		base = "http://teuet"
		transport := &http.Transport{}
		if client.Transport != nil {
			configured, ok := client.Transport.(*http.Transport)
			if !ok {
				return nil, errors.New("Unix socket requires an HTTP transport")
			}
			transport = configured.Clone()
		}
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", cfg.UnixSocket)
		}
		client.Transport = transport
	} else {
		u, err := url.Parse(base)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errors.New("invalid HTTP API base URL")
		}
		base = strings.TrimRight(u.String(), "/")
	}
	if cfg.L3Session != "" {
		if _, _, err := parseL3Session(cfg.L3Session); err != nil {
			return nil, errors.New("invalid L3 session file")
		}
	}
	return &Client{l3Session: cfg.L3Session, baseURL: base, token: cfg.Token, http: &client}, nil
}

// --- Health & Auth ---

func (c *Client) Health(ctx context.Context) (HealthStatus, error) {
	return get[HealthStatus](ctx, c, "/api/v1/health", nil)
}

func (c *Client) Me(ctx context.Context) (AuthMeResponse, error) {
	return get[AuthMeResponse](ctx, c, "/api/v1/auth/me", nil)
}

// MCPTools reports the tools L0 allows this credential to use.
func (c *Client) MCPTools(ctx context.Context) ([]string, error) {
	return get[[]string](ctx, c, mcpToolsPath, nil)
}

// --- Read Views & Streams (SPEC §14, §11.2) ---

func (c *Client) Now(ctx context.Context) (domain.NowView, error) {
	return getVersionedView[domain.NowView](ctx, c, "/api/v1/views/now", nil)
}

func (c *Client) NowAll(ctx context.Context) (domain.NowView, error) {
	return getVersionedView[domain.NowView](ctx, c, "/api/v1/views/now", url.Values{"all": {"true"}})
}

func (c *Client) BoardView(ctx context.Context) (domain.BoardView, error) {
	return getVersionedView[domain.BoardView](ctx, c, "/api/v1/views/board", nil)
}

func (c *Client) AttentionView(ctx context.Context) (domain.AttentionView, error) {
	return getVersionedView[domain.AttentionView](ctx, c, "/api/v1/views/attention", nil)
}

func (c *Client) GoalsView(ctx context.Context) (domain.GoalsView, error) {
	return getVersionedView[domain.GoalsView](ctx, c, "/api/v1/views/goals", nil)
}

func (c *Client) DossierView(ctx context.Context, id domain.ID) (domain.DossierView, error) {
	return getVersionedView[domain.DossierView](ctx, c, idPath("/api/v1/views/dossiers/", id, ""), nil)
}

func (c *Client) DossierStatus(ctx context.Context, id domain.ID) (*domain.StatusLine, error) {
	return get[*domain.StatusLine](ctx, c, idPath("/api/v1/views/dossiers/", id, "/status"), nil)
}

func (c *Client) TeamView(ctx context.Context, filter kernel.TeamFilter) (domain.TeamView, error) {
	q := windowQuery(filter.Window)
	setQueryID(q, "member_id", filter.MemberID)
	setQueryID(q, "dossier_id", filter.DossierID)
	if filter.All {
		q.Set("all", "true")
	}
	return getVersionedView[domain.TeamView](ctx, c, "/api/v1/views/team", q)
}

func (c *Client) Decisions(ctx context.Context, keyResultID *domain.ID) ([]domain.RecordedDecision, error) {
	q := url.Values{}
	setQueryID(q, "kr_id", keyResultID)
	return get[[]domain.RecordedDecision](ctx, c, "/api/v1/views/decisions", q)
}

func (c *Client) EfficiencyView(ctx context.Context, window domain.TimeRange) (domain.EfficiencyView, error) {
	return getVersionedView[domain.EfficiencyView](ctx, c, "/api/v1/views/efficiency", windowQuery(window))
}

// ViewEvidence answers the full event/artifact ids a first-screen view's summarized Evidence
// stands for (live-budget requirement 1); window scopes the efficiency scopes exactly like
// EfficiencyView's own window parameter.
func (c *Client) ViewEvidence(ctx context.Context, scope string, window domain.TimeRange) (domain.Evidence, error) {
	q := windowQuery(window)
	q.Set("scope", scope)
	return get[domain.Evidence](ctx, c, "/api/v1/views/evidence", q)
}

func (c *Client) EvolutionView(ctx context.Context) (domain.EvolutionView, error) {
	return getVersionedView[domain.EvolutionView](ctx, c, "/api/v1/views/evolution", nil)
}

func (c *Client) L3Brief(ctx context.Context, owner domain.ID) (domain.L3Brief, error) {
	return getVersionedView[domain.L3Brief](ctx, c, "/api/v1/l3/brief", url.Values{"owner": {string(owner)}})
}

// L3JournalShow reads GET /api/v1/l3/journal (SPEC §7.8, requirement 1).
func (c *Client) L3JournalShow(ctx context.Context, owner domain.ID) (domain.L3Journal, error) {
	return get[domain.L3Journal](ctx, c, "/api/v1/l3/journal", url.Values{"owner": {string(owner)}})
}

// L3JournalSet posts POST /api/v1/l3/journal (SPEC §7.8, requirement 1).
func (c *Client) L3JournalSet(ctx context.Context, req kernel.L3JournalRequest) (domain.L3Journal, error) {
	return send[domain.L3Journal](ctx, c, "/api/v1/l3/journal", req)
}

// SayToSupervisor posts POST /api/v1/l3/say (SPEC §7.8).
func (c *Client) SayToSupervisor(ctx context.Context, req kernel.SayToSupervisorRequest) (domain.WaitNotice, error) {
	return send[domain.WaitNotice](ctx, c, "/api/v1/l3/say", req)
}

// ReportBranchChecks posts POST /api/v1/branch-checks (SPEC §12.4).
func (c *Client) ReportBranchChecks(ctx context.Context, req kernel.BranchChecksRequest) (kernel.BranchChecksResult, error) {
	return send[kernel.BranchChecksResult](ctx, c, "/api/v1/branch-checks", req)
}

// KnownShow reads GET /api/v1/known.
func (c *Client) KnownShow(ctx context.Context) (domain.KnownPage, error) {
	return get[domain.KnownPage](ctx, c, "/api/v1/known", nil)
}

// Recall reads GET /api/v1/recall.
func (c *Client) Recall(ctx context.Context, words []string, limit int) (string, error) {
	return get[string](ctx, c, "/api/v1/recall", url.Values{"word": words, "limit": {strconv.Itoa(limit)}})
}

// KnownHistory reads GET /api/v1/known/history.
func (c *Client) KnownHistory(ctx context.Context) ([]domain.KnownVersion, error) {
	return get[[]domain.KnownVersion](ctx, c, "/api/v1/known/history", nil)
}

// KnownMutate posts POST /api/v1/known.
func (c *Client) KnownMutate(ctx context.Context, req kernel.KnownMutationRequest) (domain.KnownPage, error) {
	return send[domain.KnownPage](ctx, c, "/api/v1/known", req)
}

// WaitInbox long-polls GET /api/v1/l3/wait (SPEC §7.4): req.Timeout, when set, asks the server to
// bound its own wait by the same duration the caller used for ctx, so the call returns with a
// server-reported timeout rather than ctx's deadline cutting the response off first.
func (c *Client) WaitInbox(ctx context.Context, req kernel.WaitInboxRequest) (domain.WaitInboxResult, error) {
	q := url.Values{"after": {strconv.FormatInt(req.Cursor, 10)}}
	if req.Owner != "" {
		q.Set("owner", string(req.Owner))
	}
	if req.DossierID != "" {
		q.Set("dossier", string(req.DossierID))
	}
	if req.Timeout > 0 {
		q.Set("timeout", strconv.Itoa(int(req.Timeout/time.Second)))
	}
	return getVersionedView[domain.WaitInboxResult](ctx, c, "/api/v1/l3/wait", q)
}

func (c *Client) ArtifactContent(ctx context.Context, sha256 domain.Hash) ([]byte, error) {
	return c.content(ctx, idPath("/api/v1/artifacts/", sha256, ""))
}

// NodeArtifact reads an artifact linked to an item the calling node holds a live lease on.
func (c *Client) NodeArtifact(ctx context.Context, sha256 domain.Hash) ([]byte, error) {
	return c.content(ctx, idPath("/node/artifacts/", sha256, ""))
}

func (c *Client) content(ctx context.Context, path string) ([]byte, error) {
	res, err := c.request(ctx, http.MethodGet, path, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if err := readRPCError(res, nil); err != nil {
		return nil, err
	}
	return io.ReadAll(res.Body)
}

func (c *Client) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	q := windowQuery(filter.Window)
	setQueryID(q, "dossier_id", filter.DossierID)
	for _, kind := range filter.Kinds {
		q.Add("kinds", string(kind))
	}
	for _, id := range filter.EventIDs {
		q.Add("event_ids", string(id))
	}
	if filter.AfterPosition != 0 {
		q.Set("after", strconv.FormatInt(filter.AfterPosition, 10))
	}
	if filter.AfterRev != nil {
		q.Set("after_rev", strconv.FormatInt(int64(*filter.AfterRev), 10))
	}
	if filter.ThroughRev != nil {
		q.Set("through_rev", strconv.FormatInt(int64(*filter.ThroughRev), 10))
	}
	var rows []domain.AuditRow
	for {
		if filter.Limit > 0 {
			q.Set("limit", strconv.Itoa(filter.Limit-len(rows)))
		}
		page, err := get[auditPage](ctx, c, "/api/v1/audit", q)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page.Items...)
		if page.NextCursor == "" || (filter.Limit > 0 && len(rows) >= filter.Limit) {
			return list(rows), nil
		}
		q.Set("after", page.NextCursor)
	}
}

func (c *Client) Outbox(ctx context.Context, afterCursor int64, limit int) ([]domain.OutboxRow, error) {
	q := eventsQuery(afterCursor)
	q.Set("limit", strconv.Itoa(limit))
	return get[[]domain.OutboxRow](ctx, c, "/api/v1/events", q)
}

// --- Human, L3, and Onboarding Writes (SPEC §7, §9.2, §14.1) ---

func (c *Client) CreateObjective(ctx context.Context, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error) {
	return send[domain.Objective](ctx, c, "/api/v1/objectives", objectiveRequest{GoalFields: domain.FirstGoalFields(fields), Title: title, Priority: priority})
}

func (c *Client) SetObjectivePriority(ctx context.Context, objectiveID domain.ID, priority int, relay ...domain.MessageRelay) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/objectives/", objectiveID, "/priority"), nil, priorityRequest{MessageRelay: domain.FirstRelay(relay), Priority: priority}, nil)
}

func (c *Client) CreateKeyResult(ctx context.Context, objectiveID domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error) {
	return send[domain.KeyResult](ctx, c, "/api/v1/key-results", keyResultRequest{GoalFields: domain.FirstGoalFields(fields), ObjectiveID: objectiveID, Title: title})
}

func (c *Client) CreateDossier(ctx context.Context, draft domain.DossierDraft) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, "/api/v1/dossiers", draft)
}

func (c *Client) JoinTrial(ctx context.Context, req kernel.JoinTrialRequest) (domain.ID, error) {
	return send[domain.ID](ctx, c, "/api/v1/join/trial", req)
}

func (c *Client) SetDependencies(ctx context.Context, dossierID domain.ID, baseRev domain.Revision, order domain.Order) (domain.OrderResult, error) {
	return send[domain.OrderResult](ctx, c, idPath("/api/v1/dossiers/", dossierID, "/dependencies"),
		dependenciesRequest{BaseRev: baseRev, Dependencies: order.After, AtMerge: order.AtMerge, settingRequest: settingRequest{order.Reason, order.Pin}})
}

func (c *Client) SetFirst(ctx context.Context, dossierID domain.ID, set domain.Setting) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", dossierID, "/first"), settingRequest{set.Reason, set.Pin})
}

func (c *Client) AwaitDossier(ctx context.Context, dossierID domain.ID) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", dossierID, "/await"), struct{}{})
}

func (c *Client) RecordItemRead(ctx context.Context, dossierID domain.ID) error {
	_, err := send[success](ctx, c, idPath("/api/v1/dossiers/", dossierID, "/read"), struct{}{})
	return err
}

func (c *Client) SetRunLimit(ctx context.Context, scope domain.ID, most *int, set domain.Setting) error {
	return c.json(ctx, http.MethodPost, "/api/v1/limits", nil, limitRequest{Scope: scope, Max: most, settingRequest: settingRequest{set.Reason, set.Pin}}, nil)
}

func (c *Client) SwitchL2(ctx context.Context, scope domain.ID, on bool, set domain.Setting) error {
	return c.json(ctx, http.MethodPost, "/api/v1/l2", nil, l2SwitchRequest{Scope: scope, On: on, Reason: set.Reason}, nil)
}

func (c *Client) RetitleDossier(ctx context.Context, dossierID domain.ID, title string, fields ...domain.GoalFields) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", dossierID, "/title"), editFieldsRequest{GoalFields: domain.FirstGoalFields(fields), Title: title})
}

// ActionResult looks up what the caller recorded under an action token (the "did it land" check).
func (c *Client) ActionResult(ctx context.Context, token string) (kernel.ActionResult, error) {
	return get[kernel.ActionResult](ctx, c, idPath("/api/v1/actions/", domain.ID(token), ""), nil)
}

func (c *Client) ApplySteer(ctx context.Context, req steer.Request) (steer.Result, error) {
	return send[steer.Result](ctx, c, idPath("/api/v1/dossiers/", req.DossierID, "/steer"), req)
}

func (c *Client) RecordVerdict(ctx context.Context, req kernel.VerdictRequest) (domain.Verdict, error) {
	return send[domain.Verdict](ctx, c, "/api/v1/verdicts", req)
}

func (c *Client) DenyVerdict(ctx context.Context, req kernel.DenyVerdictRequest) (domain.Verdict, error) {
	return send[domain.Verdict](ctx, c, idPath("/api/v1/verdicts/", req.VerdictID, "/deny"), req)
}

func (c *Client) OpenAsk(ctx context.Context, req kernel.AskRequest) (domain.Ask, error) {
	return send[domain.Ask](ctx, c, "/api/v1/asks", req)
}

func (c *Client) AnswerAsk(ctx context.Context, req kernel.AskAnswer) (domain.Ask, error) {
	return send[domain.Ask](ctx, c, idPath("/api/v1/asks/", req.AskID, "/answer"), req)
}

func (c *Client) AnswerAlert(ctx context.Context, req kernel.AlertAnswerRequest) (domain.Alert, error) {
	return send[domain.Alert](ctx, c, idPath("/api/v1/alerts/", req.AlertID, "/answer"), req)
}

func (c *Client) WithdrawAsk(ctx context.Context, askID domain.ID) (domain.Ask, error) {
	return send[domain.Ask](ctx, c, idPath("/api/v1/asks/", askID, "/withdraw"), nil)
}

func (c *Client) DecideFinding(ctx context.Context, req kernel.DecideFindingRequest) (domain.AuditFinding, error) {
	return send[domain.AuditFinding](ctx, c, idPath("/api/v1/findings/", req.FindingID, "/decide"), req)
}

func (c *Client) ApproveProposal(ctx context.Context, req kernel.ApproveProposalRequest) (domain.Proposal, domain.GenomeVersion, error) {
	result, err := send[proposalApproval](ctx, c, idPath("/api/v1/proposals/", req.ProposalID, "/approve"), req)
	return result.Proposal, result.Version, err
}

func (c *Client) RejectProposal(ctx context.Context, req kernel.RejectProposalRequest) (domain.Proposal, error) {
	return send[domain.Proposal](ctx, c, idPath("/api/v1/proposals/", req.ProposalID, "/reject"), req)
}

func (c *Client) RollbackGenome(ctx context.Context, req kernel.RollbackGenomeRequest) (domain.GenomeVersion, error) {
	return send[domain.GenomeVersion](ctx, c, "/api/v1/genome/rollback", req)
}

func (c *Client) Rules(ctx context.Context) ([]domain.RuleSummary, error) {
	return get[[]domain.RuleSummary](ctx, c, "/api/v1/rules", nil)
}

func (c *Client) AddRule(ctx context.Context, req kernel.AddRuleRequest) (domain.GlobalRule, domain.GenomeVersion, error) {
	result, err := send[ruleMutation](ctx, c, "/api/v1/rules", req)
	return result.Rule, result.Version, err
}

func (c *Client) DecideRule(ctx context.Context, ruleID domain.ID, keep bool, reason string, relays ...domain.MessageRelay) (domain.GlobalRule, domain.GenomeVersion, error) {
	result, err := send[ruleMutation](ctx, c, idPath("/api/v1/rules/", ruleID, "/decide"), ruleDecideRequest{
		Keep: keep, Reason: reason, MessageRelay: domain.FirstRelay(relays),
	})
	return result.Rule, result.Version, err
}

func (c *Client) RepeatRule(ctx context.Context, req kernel.RepeatRuleRequest) (domain.RuleRepetition, error) {
	return send[domain.RuleRepetition](ctx, c, idPath("/api/v1/rules/", req.RuleID, "/again"), req)
}

func (c *Client) SetAutonomy(ctx context.Context, policy domain.AutonomyPolicy) (domain.GenomeVersion, error) {
	return send[domain.GenomeVersion](ctx, c, "/api/v1/autonomy", policy)
}

func (c *Client) ReportDefect(ctx context.Context, req kernel.DefectReport) error {
	return c.json(ctx, http.MethodPost, "/api/v1/defects", nil, req, nil)
}

func (c *Client) ReopenDossier(ctx context.Context, req kernel.ReopenRequest) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", req.DossierID, "/reopen"), req)
}

func (c *Client) CloseAsRight(ctx context.Context, req kernel.CloseAsRightRequest) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", req.DossierID, "/close-as-right"), req)
}

func (c *Client) SetRollingCap(ctx context.Context, req kernel.SetRollingCapRequest) (domain.BudgetPolicy, error) {
	return send[domain.BudgetPolicy](ctx, c, "/api/v1/budget", req)
}

func (c *Client) AddEvalCase(ctx context.Context, req kernel.AddEvalCaseRequest) (domain.EvalCase, error) {
	return send[domain.EvalCase](ctx, c, "/api/v1/eval-cases", req)
}

func (c *Client) IssueToken(ctx context.Context, req kernel.IssueTokenRequest) (domain.PrincipalToken, error) {
	return send[domain.PrincipalToken](ctx, c, "/api/v1/tokens", req)
}

func (c *Client) RetireNode(ctx context.Context, req kernel.RetireNodeRequest) error {
	return c.json(ctx, http.MethodPost, "/api/v1/nodes/retire", nil, req, nil)
}

func (c *Client) ServeTeam(ctx context.Context, req kernel.ServeTeamRequest) (domain.Node, error) {
	return send[domain.Node](ctx, c, "/api/v1/nodes/serve-team", req)
}

func (c *Client) RevokeToken(ctx context.Context, tokenID domain.ID) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/tokens/", tokenID, "/revoke"), nil, nil, nil)
}

func (c *Client) Tokens(ctx context.Context, owner *domain.ID) ([]domain.PrincipalToken, error) {
	q := make(url.Values)
	setQueryID(q, "owner", owner)
	return get[[]domain.PrincipalToken](ctx, c, "/api/v1/tokens", q)
}

func (c *Client) Invite(ctx context.Context, req kernel.InviteRequest) (domain.PrincipalToken, error) {
	return send[domain.PrincipalToken](ctx, c, "/api/v1/invites", req)
}

func (c *Client) Invites(ctx context.Context) ([]domain.PrincipalToken, error) {
	return get[[]domain.PrincipalToken](ctx, c, "/api/v1/invites", nil)
}

func (c *Client) RevokeInvites(ctx context.Context, req kernel.RevokeInvitesRequest) ([]domain.PrincipalToken, error) {
	return send[[]domain.PrincipalToken](ctx, c, "/api/v1/invites/revoke", req)
}

func (c *Client) UpsertMember(ctx context.Context, req kernel.UpsertMemberRequest) (domain.TeamMember, error) {
	return send[domain.TeamMember](ctx, c, "/api/v1/members/profile", req)
}

func (c *Client) Members(ctx context.Context) ([]domain.TeamMember, error) {
	return get[[]domain.TeamMember](ctx, c, "/api/v1/members", nil)
}

func (c *Client) CreateGrant(ctx context.Context, req kernel.CreateGrantRequest) (domain.AuthorizationGrant, error) {
	return send[domain.AuthorizationGrant](ctx, c, "/api/v1/grants", req)
}

func (c *Client) RevokeGrant(ctx context.Context, grantID domain.ID) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/grants/", grantID, "/revoke"), nil, nil, nil)
}

func (c *Client) Grants(ctx context.Context, granteeID *domain.ID) ([]domain.AuthorizationGrant, error) {
	q := make(url.Values)
	setQueryID(q, "grantee_id", granteeID)
	return get[[]domain.AuthorizationGrant](ctx, c, "/api/v1/grants", q)
}

func (c *Client) Join(ctx context.Context, req kernel.JoinRequest) (kernel.JoinResult, error) {
	return send[kernel.JoinResult](ctx, c, "/api/v1/join", req)
}

// --- NodeAgent & Deadman RPCs (SPEC §8.1–§8.3, §9.2, §11.3) ---

func (c *Client) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	res, err := send[leaseResponse](ctx, c, "/node/pull-lease", req)
	if req.WantMemory && rejectsMemoryRequest(err) {
		req.WantMemory = false
		res, err = send[leaseResponse](ctx, c, "/node/pull-lease", req)
	}
	return kernel.PullLeaseResult(res), err
}

// RepositoryIDs checks the server version and lists its registered repositories (N7).
// A nil list means the watcher's node RPC has no repository listing route.
func (c *Client) RepositoryIDs(ctx context.Context) ([]domain.ID, error) {
	if _, err := getVersionedView[HealthStatus](ctx, c, "/api/v1/health", nil); err != nil {
		return nil, err
	}
	return c.NodeRepositoryIDs(ctx)
}

// NodeRepositoryIDs uses the node RPC after the caller has checked the read contract.
func (c *Client) NodeRepositoryIDs(ctx context.Context) ([]domain.ID, error) {
	return optionalNodeList[domain.ID](ctx, c, "/node/repositories", struct{}{})
}

// SharedRepository is a registered repository and one branch a member can clone.
type SharedRepository struct {
	ID      domain.ID `json:"id"`
	Address string    `json:"address"`
	Branch  string    `json:"branch"`
}

func (c *Client) SharedRepositories(ctx context.Context) ([]SharedRepository, error) {
	return optionalNodeList[SharedRepository](ctx, c, "/node/shared-repositories", struct{}{})
}

func (c *Client) MatchRepository(ctx context.Context, key string) ([]domain.ID, error) {
	return optionalNodeList[domain.ID](ctx, c, "/node/match-repository", key)
}

func optionalNodeList[T any](ctx context.Context, c *Client, path string, body any) ([]T, error) {
	ids, err := send[[]T](ctx, c, path, body)
	var failure *rpcError
	if errors.As(err, &failure) && failure.status == http.StatusNotFound && failure.code == "" {
		return nil, nil
	}
	return ids, err
}

// TerminalDossiers returns the subset of ids whose dossier is confirmed or cancelled.
func (c *Client) TerminalDossiers(ctx context.Context, ids []domain.ID) ([]domain.ID, error) {
	return send[[]domain.ID](ctx, c, "/node/terminal-dossiers", ids)
}

func (c *Client) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	return send[domain.HostedL3Lease](ctx, c, "/node/host-l3", req)
}

func (c *Client) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := send[kernel.HeartbeatResult](ctx, c, "/node/heartbeat", req)
	if req.WantMemory && rejectsMemoryRequest(err) {
		req.WantMemory = false
		return send[kernel.HeartbeatResult](ctx, c, "/node/heartbeat", req)
	}
	return res, err
}

func rejectsMemoryRequest(err error) bool {
	var failure *rpcError
	return (errors.Is(err, kernel.ErrInvalid) || errors.As(err, &failure) && failure.status == http.StatusBadRequest) &&
		strings.Contains(err.Error(), `unknown field "want_memory"`)
}

func (c *Client) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	return send[kernel.LiveMessagesResult](ctx, c, "/node/live-messages", req)
}

func (c *Client) SyncNodeDeclaration(ctx context.Context, req kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	return send[domain.Node](ctx, c, "/node/sync-runtimes", req)
}

func (c *Client) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	return send[domain.PoolSnapshot](ctx, c, "/node/report-probe", req)
}

func (c *Client) ReportLoginChallenge(ctx context.Context, req kernel.ReportLoginChallengeRequest) (domain.Alert, error) {
	return send[domain.Alert](ctx, c, "/node/report-login-challenge", req)
}

func (c *Client) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	return send[domain.Run](ctx, c, "/node/receipt", req)
}

func (c *Client) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	return send[kernel.CheckSideEffectResult](ctx, c, "/node/check-side-effect", req)
}

func (c *Client) ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	return send[domain.SideEffect](ctx, c, "/node/resolve-side-effect", req)
}

func (c *Client) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	return send[domain.SideEffect](ctx, c, "/node/record-side-effect", req)
}

func (c *Client) ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	return send[kernel.ApplyCoordinatorDecisionResult](ctx, c, "/node/coordinator-decision", req)
}

func (c *Client) SubmitAuditFindings(ctx context.Context, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	return send[[]domain.AuditFinding](ctx, c, "/node/audit-findings", req)
}

func (c *Client) SubmitProposal(ctx context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
	path := "/node/proposal"
	if req.RunID == nil {
		path = "/api/v1/proposals"
	}
	return send[domain.Proposal](ctx, c, path, req)
}

func (c *Client) RecordShadowResult(ctx context.Context, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error) {
	return send[domain.ShadowObservation](ctx, c, "/node/shadow-result", req)
}

func (c *Client) PresignCASUpload(ctx context.Context, sha256 domain.Hash, size int64) (cas.PresignedURL, error) {
	return send[cas.PresignedURL](ctx, c, "/api/v1/cas/presign", PresignCASRequest{SHA256: sha256, Size: size})
}

func (c *Client) Digests(ctx context.Context, kind string) ([]domain.Digest, error) {
	return send[[]domain.Digest](ctx, c, "/deadman/digests", digestsRequest{Kind: kind})
}

func (c *Client) RecordDeadmanAlert(ctx context.Context, req kernel.DeadmanAlertRequest) (domain.Alert, error) {
	return send[domain.Alert](ctx, c, "/deadman/alert", req)
}

func (c *Client) NotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	return send[domain.NotifierStatus](ctx, c, "/deadman/notifier-status", struct{}{})
}

func idPath[T ~string](prefix string, id T, suffix string) string {
	segment := url.PathEscape(string(id))
	if segment == "." || segment == ".." {
		segment = strings.ReplaceAll(segment, ".", "%2E")
	}
	return prefix + segment + suffix
}

func get[T any](ctx context.Context, c *Client, path string, q url.Values) (T, error) {
	var result T
	err := c.json(ctx, http.MethodGet, path, q, nil, &result)
	return result, err
}

// ErrViewContractMismatch indicates that the server uses an unsupported view version.
var ErrViewContractMismatch = errors.New("unsupported view contract version")

// ViewContractMismatch carries the server version when the contract marker was readable.
type ViewContractMismatch struct {
	ServerVersion int
}

func (e *ViewContractMismatch) Unwrap() error { return ErrViewContractMismatch }

func (e *ViewContractMismatch) Error() string {
	action := "Upgrade the server"
	if e.ServerVersion > domain.ReadContractVersion {
		action = domain.UpgradeClientAction
	}
	return fmt.Sprintf("%s (server v%d, client v%d). %s to match",
		ErrViewContractMismatch, e.ServerVersion, domain.ReadContractVersion, action)
}

func getVersionedView[T any](ctx context.Context, c *Client, path string, q url.Values) (T, error) {
	var result T
	body, err := get[json.RawMessage](ctx, c, path, q)
	if err != nil {
		return result, err
	}
	var marker struct {
		ContractVersion int `json:"contract_version"`
	}
	if err := json.Unmarshal(body, &marker); err != nil {
		return result, fmt.Errorf("%w: %s: %v", ErrViewContractMismatch, path, err)
	}
	if marker.ContractVersion != domain.ReadContractVersion {
		return result, &ViewContractMismatch{ServerVersion: marker.ContractVersion}
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return result, fmt.Errorf("decode API response: %w", err)
	}
	return result, nil
}

func send[T any](ctx context.Context, c *Client, path string, payload any) (T, error) {
	var result T
	err := c.json(ctx, http.MethodPost, path, nil, payload, &result)
	return result, err
}

func (c *Client) request(ctx context.Context, method, path string, q url.Values, payload any, headers http.Header) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("encode API request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	address := c.baseURL + path
	if len(q) != 0 {
		address += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, err
	}
	for name, values := range headers {
		req.Header[name] = values
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.l3Session != "" && method == http.MethodPost {
		req.Header.Set(L3SessionHeader, c.l3Session)
	}
	return c.http.Do(req)
}

func (c *Client) json(ctx context.Context, method, path string, q url.Values, payload, result any) error {
	res, err := c.request(ctx, method, path, q, payload, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := readRPCError(res, result); err != nil {
		return err
	}
	if evID := strings.TrimSpace(res.Header.Get("X-Teuet-Event-Id")); evID != "" {
		domain.RecordEventID(ctx, domain.ID(evID))
	}
	if result == nil {
		_, err := io.Copy(io.Discard, res.Body)
		return err
	}
	if legacyRPC(path) {
		body, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		var envelope rpcEnvelope
		if json.Unmarshal(body, &envelope) != nil || envelope.Error != "" || len(envelope.Result) == 0 {
			return fmt.Errorf("%w: it is not a teuet node response", kernel.ErrUnreadable)
		}
		err = json.Unmarshal(envelope.Result, result)
		var refused *domain.JSONError
		if errors.As(err, &refused) {
			return fmt.Errorf("%w: %s", kernel.ErrUnreadable, refused.Problem)
		}
		return err
	}
	if err := json.NewDecoder(res.Body).Decode(result); err != nil {
		return fmt.Errorf("decode API response: %w", err)
	}
	return nil
}

func readRPCError(res *http.Response, result any) error {
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	var envelope rpcEnvelope
	if err := json.NewDecoder(res.Body).Decode(&envelope); err == nil {
		if result != nil && len(envelope.Result) > 0 {
			if err := json.Unmarshal(envelope.Result, result); err != nil {
				return &reportedError{status: res.StatusCode, message: "decode API error result: " + err.Error(), cause: err}
			}
		}
	}
	message := envelope.Error
	if message == "" {
		message = fmt.Sprintf("API returned HTTP %d", res.StatusCode)
	}
	var cause error
	switch envelope.Code {
	case "unauthorized":
		cause = kernel.ErrForbidden
	case "stale":
		cause = store.ErrConflict
	case "rate_limited":
		cause = errSteerRateLimit
	default:
		for _, entry := range rpcErrors {
			if envelope.Code == entry.code {
				cause = entry.cause
				break
			}
		}
	}
	if cause != nil {
		if strings.HasPrefix(message, cause.Error()+": ") ||
			(cause == kernel.ErrStaleEpoch && message != cause.Error()) {
			return &reportedError{status: res.StatusCode, message: message, cause: cause}
		}
		return &reportedError{status: res.StatusCode, message: message + ": " + cause.Error(), cause: cause}
	}
	return &rpcError{status: res.StatusCode, code: envelope.Code, message: message}
}

// Answered reports whether the server itself replied, also when it refused the call. A failure of
// the server and the error page of a proxy in front of it are no answer.
func Answered(err error) bool {
	if err == nil {
		return true
	}
	var failure *rpcError
	if errors.As(err, &failure) {
		return failure.code != "" && failure.status < http.StatusInternalServerError
	}
	for _, entry := range rpcErrors {
		if errors.Is(err, entry.cause) {
			return entry.status < http.StatusInternalServerError
		}
	}
	return false
}

type reportedError struct {
	status  int
	message string
	cause   error
}

func (e *reportedError) Error() string { return e.message }
func (e *reportedError) Unwrap() error { return e.cause }

func (e *reportedError) HTTPStatus() int { return e.status }
