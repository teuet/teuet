package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

const remoteName = "remote.json"

type remoteProfile struct {
	Server   string    `json:"server"`
	MemberID domain.ID `json:"member_id"`
	NodeID   domain.ID `json:"node_id"`
	TokenDir string    `json:"token_dir"`
	BindL3   bool      `json:"bind_l3,omitempty"`
	Notifier string    `json:"notifier,omitempty"` // unused; joins up to 0.4 could write it
}

type targetOptions struct {
	server, tokenFile string
}

func (o targetOptions) withOverrides(sub targetOptions) targetOptions {
	return targetOptions{server: cmp.Or(sub.server, o.server), tokenFile: cmp.Or(sub.tokenFile, o.tokenFile)}
}

type clientTarget struct {
	api.ClientConfig
	profile remoteProfile
}

func validateServerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("server URL must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return nil
}

func readRemote(home string) (remoteProfile, error) {
	path := filepath.Join(home, remoteName)
	file, err := openPrivate(path, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return remoteProfile{}, nil
	}
	if err != nil {
		return remoteProfile{}, err
	}
	defer file.Close()
	if err := requireLedgerHome(home); err != nil {
		return remoteProfile{}, err
	}
	profile, err := strictJSON[remoteProfile](file)
	if err != nil {
		return remoteProfile{}, fmt.Errorf("read joined profile: %w", err)
	}
	if err := validateServerURL(profile.Server); err != nil {
		return remoteProfile{}, err
	}
	if !strings.HasPrefix(profile.TokenDir, "join-") || filepath.Base(profile.TokenDir) != profile.TokenDir {
		return remoteProfile{}, errors.New("invalid token directory in joined profile")
	}
	return profile, nil
}

func resolveTarget(home string, options targetOptions, kind domain.PrincipalKind) (clientTarget, error) {
	target := clientTarget{ClientConfig: api.ClientConfig{UnixSocket: filepath.Join(home, socketName)}}
	if options.server != "" {
		if err := validateServerURL(options.server); err != nil {
			return target, err
		}
	}
	// An explicit URL with an explicit token is independent of any joined profile.
	if options.server == "" || options.tokenFile == "" {
		profile, err := readRemote(home)
		if err != nil {
			return target, err
		}
		if options.server == "" || sameServer(options.server, profile.Server) {
			target.profile = profile
		}
	}
	target.BaseURL = strings.TrimRight(options.server, "/")
	if target.BaseURL == "" {
		target.BaseURL = target.profile.Server
	}
	if target.BaseURL != "" {
		target.UnixSocket = ""
	}
	path := options.tokenFile
	if path == "" && target.profile.TokenDir != "" {
		if kind == domain.PrincipalL3 && !target.profile.BindL3 {
			kind = domain.PrincipalHuman
		}
		path = joinedTokenPath(home, target.profile.TokenDir, kind)
	}
	if path != "" {
		token, err := readTokenFile(path)
		if err != nil {
			return target, err
		}
		target.Token = token
	}
	return target, nil
}

func sameServer(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func joinedTokenPath(home, dir string, kind domain.PrincipalKind) string {
	return filepath.Join(home, dir, string(kind)+".token")
}

func (t clientTarget) check(home string) error {
	if t.BaseURL != "" {
		if t.Token == "" {
			return errors.New("remote commands require --token-file or a matching joined profile")
		}
		return nil
	}
	return requireLedgerHome(home)
}

// operatorLedger is the portion of the kernel boundary also available to a remote operator.
type operatorLedger interface {
	Now(ctx context.Context, member domain.ID) (domain.NowView, error)
	DossierStatus(ctx context.Context, member, id domain.ID) (*domain.StatusLine, error)
	NowAll(ctx context.Context, member domain.ID) (domain.NowView, error)
	Dossier(context.Context, domain.ID) (domain.Dossier, error)
	DossierView(context.Context, domain.ID) (domain.DossierView, error)
	GoalsView(context.Context) (domain.GoalsView, error)
	EfficiencyView(context.Context, domain.TimeRange) (domain.EfficiencyView, error)
	ViewEvidence(context.Context, string, domain.TimeRange) (domain.Evidence, error)
	EvolutionView(context.Context) (domain.EvolutionView, error)
	TeamView(context.Context, kernel.TeamFilter) (domain.TeamView, error)
	Decisions(context.Context, *domain.ID) ([]domain.RecordedDecision, error)
	L3Brief(context.Context, domain.Principal, domain.ID) (domain.L3Brief, error)
	SayToSupervisor(context.Context, domain.Principal, kernel.SayToSupervisorRequest) (domain.WaitNotice, error)
	ReportBranchChecks(context.Context, domain.Principal, kernel.BranchChecksRequest) (kernel.BranchChecksResult, error)
	L3JournalSet(context.Context, domain.Principal, kernel.L3JournalRequest) (domain.L3Journal, error)
	L3JournalShow(context.Context, domain.Principal, domain.ID) (domain.L3Journal, error)
	KnownShow(context.Context) (domain.KnownPage, error)
	Recall(context.Context, []string, int) (string, error)
	KnownHistory(context.Context) ([]domain.KnownVersion, error)
	KnownMutate(context.Context, domain.Principal, kernel.KnownMutationRequest) (domain.KnownPage, error)
	Proposals(context.Context, *domain.ProposalState) ([]domain.Proposal, error)
	Tokens(context.Context, *domain.ID) ([]domain.PrincipalToken, error)
	Invite(context.Context, domain.Principal, kernel.InviteRequest) (domain.PrincipalToken, error)
	Invites(context.Context, domain.Principal) ([]domain.PrincipalToken, error)
	RevokeInvites(context.Context, domain.Principal, kernel.RevokeInvitesRequest) ([]domain.PrincipalToken, error)
	Members(context.Context) ([]domain.TeamMember, error)
	Grants(context.Context, *domain.ID) ([]domain.AuthorizationGrant, error)
	Audit(context.Context, store.AuditFilter) ([]domain.AuditRow, error)
	Outbox(context.Context, int64, int) ([]domain.OutboxRow, error)
	CreateObjective(ctx context.Context, actor domain.Principal, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error)
	SetObjectivePriority(ctx context.Context, actor domain.Principal, objectiveID domain.ID, priority int, relay ...domain.MessageRelay) error
	CreateKeyResult(ctx context.Context, actor domain.Principal, objectiveID domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error)
	EditObjective(ctx context.Context, actor domain.Principal, objectiveID domain.ID, title string, fields ...domain.GoalFields) error
	SetObjectiveClosed(ctx context.Context, actor domain.Principal, objectiveID domain.ID, closed bool, relay ...domain.MessageRelay) error
	EditKeyResult(ctx context.Context, actor domain.Principal, keyResultID domain.ID, title string, fields ...domain.GoalFields) error
	SetKeyResultClosed(ctx context.Context, actor domain.Principal, keyResultID domain.ID, closed bool, reason string, relay ...domain.MessageRelay) error
	MoveKeyResult(ctx context.Context, actor domain.Principal, keyResultID, objectiveID domain.ID, relay ...domain.MessageRelay) error
	RevertRelayedGoal(ctx context.Context, actor domain.Principal, id domain.ID) error
	MoveDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID, baseRev domain.Revision, keyResultID domain.ID) (domain.Dossier, error)
	FoldDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID, baseRev domain.Revision, parentID domain.ID) (domain.Dossier, error)
	TransferDossier(ctx context.Context, actor domain.Principal, dossierID, to domain.ID, reason string) (domain.Dossier, error)
	CreateDossier(ctx context.Context, actor domain.Principal, draft domain.DossierDraft) (domain.Dossier, error)
	SetDependencies(ctx context.Context, actor domain.Principal, dossierID domain.ID, baseRev domain.Revision, order domain.Order) (domain.OrderResult, error)
	SetFirst(ctx context.Context, actor domain.Principal, dossierID domain.ID, set domain.Setting) (domain.Dossier, error)
	AwaitDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID) (domain.Dossier, error)
	RecordItemRead(ctx context.Context, actor domain.Principal, dossierID domain.ID) error
	SetRunLimit(ctx context.Context, actor domain.Principal, scope domain.ID, most *int, set domain.Setting) error
	SwitchL2(ctx context.Context, actor domain.Principal, scope domain.ID, on bool, set domain.Setting) error
	RetitleDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID, title string, fields ...domain.GoalFields) (domain.Dossier, error)
	ApplySteer(ctx context.Context, actor domain.Principal, req steer.Request) (steer.Result, error)
	RecordVerdict(ctx context.Context, actor domain.Principal, req kernel.VerdictRequest) (domain.Verdict, error)
	DenyVerdict(ctx context.Context, actor domain.Principal, req kernel.DenyVerdictRequest) (domain.Verdict, error)
	OpenAsk(ctx context.Context, actor domain.Principal, req kernel.AskRequest) (domain.Ask, error)
	AnswerAsk(ctx context.Context, actor domain.Principal, req kernel.AskAnswer) (domain.Ask, error)
	AnswerAlert(ctx context.Context, actor domain.Principal, req kernel.AlertAnswerRequest) (domain.Alert, error)
	WithdrawAsk(ctx context.Context, actor domain.Principal, askID domain.ID) (domain.Ask, error)
	DecideFinding(ctx context.Context, actor domain.Principal, req kernel.DecideFindingRequest) (domain.AuditFinding, error)
	ApproveProposal(ctx context.Context, actor domain.Principal, req kernel.ApproveProposalRequest) (domain.Proposal, domain.GenomeVersion, error)
	RejectProposal(ctx context.Context, actor domain.Principal, req kernel.RejectProposalRequest) (domain.Proposal, error)
	RollbackGenome(ctx context.Context, actor domain.Principal, req kernel.RollbackGenomeRequest) (domain.GenomeVersion, error)
	Rules(context.Context) ([]domain.RuleSummary, error)
	AddRule(ctx context.Context, actor domain.Principal, req kernel.AddRuleRequest) (domain.GlobalRule, domain.GenomeVersion, error)
	DecideRule(ctx context.Context, actor domain.Principal, ruleID domain.ID, keep bool, reason string, relay ...domain.MessageRelay) (domain.GlobalRule, domain.GenomeVersion, error)
	RepeatRule(ctx context.Context, actor domain.Principal, req kernel.RepeatRuleRequest) (domain.RuleRepetition, error)
	SetAutonomy(ctx context.Context, actor domain.Principal, policy domain.AutonomyPolicy) (domain.GenomeVersion, error)
	ReportDefect(ctx context.Context, actor domain.Principal, req kernel.DefectReport) error
	ReopenDossier(ctx context.Context, actor domain.Principal, req kernel.ReopenRequest) (domain.Dossier, error)
	CloseAsRight(ctx context.Context, actor domain.Principal, req kernel.CloseAsRightRequest) (domain.Dossier, error)
	SetRollingCap(ctx context.Context, actor domain.Principal, req kernel.SetRollingCapRequest) (domain.BudgetPolicy, error)
	AddEvalCase(ctx context.Context, actor domain.Principal, req kernel.AddEvalCaseRequest) (domain.EvalCase, error)
	RevokeToken(ctx context.Context, actor domain.Principal, tokenID domain.ID) error
	RetireNode(context.Context, domain.Principal, kernel.RetireNodeRequest) error
	UpsertMember(ctx context.Context, actor domain.Principal, req kernel.UpsertMemberRequest) (domain.TeamMember, error)
	CreateGrant(ctx context.Context, actor domain.Principal, req kernel.CreateGrantRequest) (domain.AuthorizationGrant, error)
	RevokeGrant(ctx context.Context, actor domain.Principal, grantID domain.ID) error
}

type commandClient interface {
	deadmanAPI
	Me(ctx context.Context) (api.AuthMeResponse, error)
	Now(ctx context.Context) (domain.NowView, error)
	DossierStatus(ctx context.Context, id domain.ID) (*domain.StatusLine, error)
	NowAll(ctx context.Context) (domain.NowView, error)
	RetireNode(context.Context, kernel.RetireNodeRequest) error
	DossierView(ctx context.Context, id domain.ID) (domain.DossierView, error)
	GoalsView(ctx context.Context) (domain.GoalsView, error)
	EfficiencyView(ctx context.Context, window domain.TimeRange) (domain.EfficiencyView, error)
	ViewEvidence(ctx context.Context, scope string, window domain.TimeRange) (domain.Evidence, error)
	EvolutionView(ctx context.Context) (domain.EvolutionView, error)
	TeamView(ctx context.Context, filter kernel.TeamFilter) (domain.TeamView, error)
	Decisions(ctx context.Context, keyResultID *domain.ID) ([]domain.RecordedDecision, error)
	L3Brief(ctx context.Context, owner domain.ID) (domain.L3Brief, error)
	SayToSupervisor(ctx context.Context, req kernel.SayToSupervisorRequest) (domain.WaitNotice, error)
	ReportBranchChecks(ctx context.Context, req kernel.BranchChecksRequest) (kernel.BranchChecksResult, error)
	L3JournalSet(ctx context.Context, req kernel.L3JournalRequest) (domain.L3Journal, error)
	L3JournalShow(ctx context.Context, owner domain.ID) (domain.L3Journal, error)
	KnownShow(ctx context.Context) (domain.KnownPage, error)
	Recall(ctx context.Context, words []string, limit int) (string, error)
	KnownHistory(ctx context.Context) ([]domain.KnownVersion, error)
	KnownMutate(ctx context.Context, req kernel.KnownMutationRequest) (domain.KnownPage, error)
	WaitInbox(ctx context.Context, req kernel.WaitInboxRequest) (domain.WaitInboxResult, error)
	Tokens(ctx context.Context, owner *domain.ID) ([]domain.PrincipalToken, error)
	Members(ctx context.Context) ([]domain.TeamMember, error)
	Grants(ctx context.Context, granteeID *domain.ID) ([]domain.AuthorizationGrant, error)
	Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error)
	Outbox(ctx context.Context, afterCursor int64, limit int) ([]domain.OutboxRow, error)
	Join(ctx context.Context, req kernel.JoinRequest) (kernel.JoinResult, error)
	IssueToken(ctx context.Context, req kernel.IssueTokenRequest) (domain.PrincipalToken, error)
	CreateObjective(ctx context.Context, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error)
	SetObjectivePriority(ctx context.Context, objectiveID domain.ID, priority int, relay ...domain.MessageRelay) error
	CreateKeyResult(ctx context.Context, objectiveID domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error)
	EditObjective(ctx context.Context, objectiveID domain.ID, title string, fields ...domain.GoalFields) error
	SetObjectiveClosed(ctx context.Context, objectiveID domain.ID, closed bool, relay ...domain.MessageRelay) error
	EditKeyResult(ctx context.Context, keyResultID domain.ID, title string, fields ...domain.GoalFields) error
	SetKeyResultClosed(ctx context.Context, keyResultID domain.ID, closed bool, reason string, relay ...domain.MessageRelay) error
	MoveKeyResult(ctx context.Context, keyResultID, objectiveID domain.ID, relay ...domain.MessageRelay) error
	RevertRelayedGoal(ctx context.Context, id domain.ID) error
	MoveDossier(ctx context.Context, dossierID domain.ID, baseRev domain.Revision, keyResultID domain.ID) (domain.Dossier, error)
	FoldDossier(ctx context.Context, dossierID domain.ID, baseRev domain.Revision, parentID domain.ID) (domain.Dossier, error)
	TransferDossier(ctx context.Context, dossierID, to domain.ID, reason string) (domain.Dossier, error)
	CreateDossier(ctx context.Context, draft domain.DossierDraft) (domain.Dossier, error)
	SetDependencies(ctx context.Context, dossierID domain.ID, baseRev domain.Revision, order domain.Order) (domain.OrderResult, error)
	SetFirst(ctx context.Context, dossierID domain.ID, set domain.Setting) (domain.Dossier, error)
	AwaitDossier(ctx context.Context, dossierID domain.ID) (domain.Dossier, error)
	RecordItemRead(ctx context.Context, dossierID domain.ID) error
	SetRunLimit(ctx context.Context, scope domain.ID, most *int, set domain.Setting) error
	SwitchL2(ctx context.Context, scope domain.ID, on bool, set domain.Setting) error
	RetitleDossier(ctx context.Context, dossierID domain.ID, title string, fields ...domain.GoalFields) (domain.Dossier, error)
	ApplySteer(ctx context.Context, req steer.Request) (steer.Result, error)
	RecordVerdict(ctx context.Context, req kernel.VerdictRequest) (domain.Verdict, error)
	DenyVerdict(ctx context.Context, req kernel.DenyVerdictRequest) (domain.Verdict, error)
	OpenAsk(ctx context.Context, req kernel.AskRequest) (domain.Ask, error)
	AnswerAsk(ctx context.Context, req kernel.AskAnswer) (domain.Ask, error)
	AnswerAlert(ctx context.Context, req kernel.AlertAnswerRequest) (domain.Alert, error)
	WithdrawAsk(ctx context.Context, askID domain.ID) (domain.Ask, error)
	DecideFinding(ctx context.Context, req kernel.DecideFindingRequest) (domain.AuditFinding, error)
	SubmitProposal(ctx context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error)
	ApproveProposal(ctx context.Context, req kernel.ApproveProposalRequest) (domain.Proposal, domain.GenomeVersion, error)
	RejectProposal(ctx context.Context, req kernel.RejectProposalRequest) (domain.Proposal, error)
	RollbackGenome(ctx context.Context, req kernel.RollbackGenomeRequest) (domain.GenomeVersion, error)
	Rules(context.Context) ([]domain.RuleSummary, error)
	AddRule(ctx context.Context, req kernel.AddRuleRequest) (domain.GlobalRule, domain.GenomeVersion, error)
	DecideRule(ctx context.Context, ruleID domain.ID, keep bool, reason string, relay ...domain.MessageRelay) (domain.GlobalRule, domain.GenomeVersion, error)
	RepeatRule(ctx context.Context, req kernel.RepeatRuleRequest) (domain.RuleRepetition, error)
	SetAutonomy(ctx context.Context, policy domain.AutonomyPolicy) (domain.GenomeVersion, error)
	ReportDefect(ctx context.Context, req kernel.DefectReport) error
	ReopenDossier(ctx context.Context, req kernel.ReopenRequest) (domain.Dossier, error)
	CloseAsRight(ctx context.Context, req kernel.CloseAsRightRequest) (domain.Dossier, error)
	SetRollingCap(ctx context.Context, req kernel.SetRollingCapRequest) (domain.BudgetPolicy, error)
	AddEvalCase(ctx context.Context, req kernel.AddEvalCaseRequest) (domain.EvalCase, error)
	RevokeToken(ctx context.Context, tokenID domain.ID) error
	Invite(ctx context.Context, req kernel.InviteRequest) (domain.PrincipalToken, error)
	Invites(ctx context.Context) ([]domain.PrincipalToken, error)
	RevokeInvites(ctx context.Context, req kernel.RevokeInvitesRequest) ([]domain.PrincipalToken, error)
	UpsertMember(ctx context.Context, req kernel.UpsertMemberRequest) (domain.TeamMember, error)
	CreateGrant(ctx context.Context, req kernel.CreateGrantRequest) (domain.AuthorizationGrant, error)
	RevokeGrant(ctx context.Context, grantID domain.ID) error
}

type commandDialer func(api.ClientConfig) (commandClient, error)

func dialCommand(cfg api.ClientConfig) (commandClient, error) {
	return api.NewClient(cfg)
}

// The server always obtains the principal from the bearer credential.
type remoteLedger struct{ commandClient }

var _ operatorLedger = remoteLedger{}

// The server knows from the credential whose status it is.
func (r remoteLedger) Now(ctx context.Context, _ domain.ID) (domain.NowView, error) {
	return r.commandClient.Now(ctx)
}

func (r remoteLedger) DossierStatus(ctx context.Context, _, id domain.ID) (*domain.StatusLine, error) {
	return r.commandClient.DossierStatus(ctx, id)
}

func (r remoteLedger) NowAll(ctx context.Context, _ domain.ID) (domain.NowView, error) {
	return r.commandClient.NowAll(ctx)
}

func (r remoteLedger) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	view, err := r.DossierView(ctx, id)
	return view.Dossier, err
}

func (r remoteLedger) Proposals(ctx context.Context, state *domain.ProposalState) ([]domain.Proposal, error) {
	view, err := r.EvolutionView(ctx)
	if err != nil || state == nil {
		return view.Proposals, err
	}
	var result []domain.Proposal
	for _, proposal := range view.Proposals {
		if proposal.State == *state {
			result = append(result, proposal)
		}
	}
	return result, nil
}

func (r remoteLedger) L3Brief(ctx context.Context, _ domain.Principal, owner domain.ID) (domain.L3Brief, error) {
	return r.commandClient.L3Brief(ctx, owner)
}

func (r remoteLedger) SayToSupervisor(ctx context.Context, _ domain.Principal, req kernel.SayToSupervisorRequest) (domain.WaitNotice, error) {
	return r.commandClient.SayToSupervisor(ctx, req)
}

func (r remoteLedger) ReportBranchChecks(ctx context.Context, _ domain.Principal, req kernel.BranchChecksRequest) (kernel.BranchChecksResult, error) {
	return r.commandClient.ReportBranchChecks(ctx, req)
}

func (r remoteLedger) L3JournalSet(ctx context.Context, _ domain.Principal, req kernel.L3JournalRequest) (domain.L3Journal, error) {
	return r.commandClient.L3JournalSet(ctx, req)
}

func (r remoteLedger) L3JournalShow(ctx context.Context, _ domain.Principal, owner domain.ID) (domain.L3Journal, error) {
	return r.commandClient.L3JournalShow(ctx, owner)
}

func (r remoteLedger) KnownShow(ctx context.Context) (domain.KnownPage, error) {
	return r.commandClient.KnownShow(ctx)
}

func (r remoteLedger) Recall(ctx context.Context, words []string, limit int) (string, error) {
	return r.commandClient.Recall(ctx, words, limit)
}

func (r remoteLedger) KnownHistory(ctx context.Context) ([]domain.KnownVersion, error) {
	return r.commandClient.KnownHistory(ctx)
}

func (r remoteLedger) KnownMutate(ctx context.Context, _ domain.Principal, req kernel.KnownMutationRequest) (domain.KnownPage, error) {
	return r.commandClient.KnownMutate(ctx, req)
}

func (r remoteLedger) CreateObjective(ctx context.Context, _ domain.Principal, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error) {
	return r.commandClient.CreateObjective(ctx, title, priority, fields...)
}

func (r remoteLedger) SetObjectivePriority(ctx context.Context, _ domain.Principal, objectiveID domain.ID, priority int, relay ...domain.MessageRelay) error {
	return r.commandClient.SetObjectivePriority(ctx, objectiveID, priority, relay...)
}

func (r remoteLedger) CreateKeyResult(ctx context.Context, _ domain.Principal, objectiveID domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error) {
	return r.commandClient.CreateKeyResult(ctx, objectiveID, title, fields...)
}

func (r remoteLedger) CreateDossier(ctx context.Context, _ domain.Principal, draft domain.DossierDraft) (domain.Dossier, error) {
	return r.commandClient.CreateDossier(ctx, draft)
}

func (r remoteLedger) SetDependencies(ctx context.Context, _ domain.Principal, dossierID domain.ID, baseRev domain.Revision, order domain.Order) (domain.OrderResult, error) {
	return r.commandClient.SetDependencies(ctx, dossierID, baseRev, order)
}

func (r remoteLedger) SetFirst(ctx context.Context, _ domain.Principal, dossierID domain.ID, set domain.Setting) (domain.Dossier, error) {
	return r.commandClient.SetFirst(ctx, dossierID, set)
}

func (r remoteLedger) AwaitDossier(ctx context.Context, _ domain.Principal, dossierID domain.ID) (domain.Dossier, error) {
	return r.commandClient.AwaitDossier(ctx, dossierID)
}

func (r remoteLedger) RecordItemRead(ctx context.Context, _ domain.Principal, dossierID domain.ID) error {
	return r.commandClient.RecordItemRead(ctx, dossierID)
}

func (r remoteLedger) SwitchL2(ctx context.Context, _ domain.Principal, scope domain.ID, on bool, set domain.Setting) error {
	return r.commandClient.SwitchL2(ctx, scope, on, set)
}

func (r remoteLedger) SetRunLimit(ctx context.Context, _ domain.Principal, scope domain.ID, most *int, set domain.Setting) error {
	return r.commandClient.SetRunLimit(ctx, scope, most, set)
}

func (r remoteLedger) RetitleDossier(ctx context.Context, _ domain.Principal, dossierID domain.ID, title string, fields ...domain.GoalFields) (domain.Dossier, error) {
	return r.commandClient.RetitleDossier(ctx, dossierID, title, fields...)
}

func (r remoteLedger) ApplySteer(ctx context.Context, _ domain.Principal, req steer.Request) (steer.Result, error) {
	return r.commandClient.ApplySteer(ctx, req)
}

func (r remoteLedger) RecordVerdict(ctx context.Context, _ domain.Principal, req kernel.VerdictRequest) (domain.Verdict, error) {
	return r.commandClient.RecordVerdict(ctx, req)
}

func (r remoteLedger) DenyVerdict(ctx context.Context, _ domain.Principal, req kernel.DenyVerdictRequest) (domain.Verdict, error) {
	return r.commandClient.DenyVerdict(ctx, req)
}

func (r remoteLedger) OpenAsk(ctx context.Context, _ domain.Principal, req kernel.AskRequest) (domain.Ask, error) {
	return r.commandClient.OpenAsk(ctx, req)
}

func (r remoteLedger) AnswerAsk(ctx context.Context, _ domain.Principal, req kernel.AskAnswer) (domain.Ask, error) {
	return r.commandClient.AnswerAsk(ctx, req)
}

func (r remoteLedger) AnswerAlert(ctx context.Context, _ domain.Principal, req kernel.AlertAnswerRequest) (domain.Alert, error) {
	return r.commandClient.AnswerAlert(ctx, req)
}

func (r remoteLedger) WithdrawAsk(ctx context.Context, _ domain.Principal, askID domain.ID) (domain.Ask, error) {
	return r.commandClient.WithdrawAsk(ctx, askID)
}

func (r remoteLedger) DecideFinding(ctx context.Context, _ domain.Principal, req kernel.DecideFindingRequest) (domain.AuditFinding, error) {
	return r.commandClient.DecideFinding(ctx, req)
}

func (r remoteLedger) ApproveProposal(ctx context.Context, _ domain.Principal, req kernel.ApproveProposalRequest) (domain.Proposal, domain.GenomeVersion, error) {
	return r.commandClient.ApproveProposal(ctx, req)
}

func (r remoteLedger) RejectProposal(ctx context.Context, _ domain.Principal, req kernel.RejectProposalRequest) (domain.Proposal, error) {
	return r.commandClient.RejectProposal(ctx, req)
}

func (r remoteLedger) RollbackGenome(ctx context.Context, _ domain.Principal, req kernel.RollbackGenomeRequest) (domain.GenomeVersion, error) {
	return r.commandClient.RollbackGenome(ctx, req)
}

func (r remoteLedger) Rules(ctx context.Context) ([]domain.RuleSummary, error) {
	return r.commandClient.Rules(ctx)
}

func (r remoteLedger) AddRule(ctx context.Context, _ domain.Principal, req kernel.AddRuleRequest) (domain.GlobalRule, domain.GenomeVersion, error) {
	return r.commandClient.AddRule(ctx, req)
}

func (r remoteLedger) DecideRule(ctx context.Context, _ domain.Principal, ruleID domain.ID, keep bool, reason string, relay ...domain.MessageRelay) (domain.GlobalRule, domain.GenomeVersion, error) {
	return r.commandClient.DecideRule(ctx, ruleID, keep, reason, relay...)
}

func (r remoteLedger) RepeatRule(ctx context.Context, _ domain.Principal, req kernel.RepeatRuleRequest) (domain.RuleRepetition, error) {
	return r.commandClient.RepeatRule(ctx, req)
}

func (r remoteLedger) SetAutonomy(ctx context.Context, _ domain.Principal, policy domain.AutonomyPolicy) (domain.GenomeVersion, error) {
	return r.commandClient.SetAutonomy(ctx, policy)
}

func (r remoteLedger) ReportDefect(ctx context.Context, _ domain.Principal, req kernel.DefectReport) error {
	return r.commandClient.ReportDefect(ctx, req)
}

func (r remoteLedger) ReopenDossier(ctx context.Context, _ domain.Principal, req kernel.ReopenRequest) (domain.Dossier, error) {
	return r.commandClient.ReopenDossier(ctx, req)
}

func (r remoteLedger) CloseAsRight(ctx context.Context, _ domain.Principal, req kernel.CloseAsRightRequest) (domain.Dossier, error) {
	return r.commandClient.CloseAsRight(ctx, req)
}

func (r remoteLedger) SetRollingCap(ctx context.Context, _ domain.Principal, req kernel.SetRollingCapRequest) (domain.BudgetPolicy, error) {
	return r.commandClient.SetRollingCap(ctx, req)
}

func (r remoteLedger) AddEvalCase(ctx context.Context, _ domain.Principal, req kernel.AddEvalCaseRequest) (domain.EvalCase, error) {
	return r.commandClient.AddEvalCase(ctx, req)
}

func (r remoteLedger) RevokeToken(ctx context.Context, _ domain.Principal, tokenID domain.ID) error {
	return r.commandClient.RevokeToken(ctx, tokenID)
}

func (r remoteLedger) Invite(ctx context.Context, _ domain.Principal, req kernel.InviteRequest) (domain.PrincipalToken, error) {
	return r.commandClient.Invite(ctx, req)
}

func (r remoteLedger) Invites(ctx context.Context, _ domain.Principal) ([]domain.PrincipalToken, error) {
	return r.commandClient.Invites(ctx)
}

func (r remoteLedger) RevokeInvites(ctx context.Context, _ domain.Principal, req kernel.RevokeInvitesRequest) ([]domain.PrincipalToken, error) {
	return r.commandClient.RevokeInvites(ctx, req)
}

func (r remoteLedger) UpsertMember(ctx context.Context, _ domain.Principal, req kernel.UpsertMemberRequest) (domain.TeamMember, error) {
	return r.commandClient.UpsertMember(ctx, req)
}

func (r remoteLedger) CreateGrant(ctx context.Context, _ domain.Principal, req kernel.CreateGrantRequest) (domain.AuthorizationGrant, error) {
	return r.commandClient.CreateGrant(ctx, req)
}

func (r remoteLedger) RevokeGrant(ctx context.Context, _ domain.Principal, grantID domain.ID) error {
	return r.commandClient.RevokeGrant(ctx, grantID)
}

func runRemoteOperator(ctx context.Context, target clientTarget, parsed parsedOp, stdout io.Writer, jsonOut bool, dial commandDialer) error {
	if parsed.localOnly {
		return errors.New("this command requires the watcher's local Unix socket")
	}
	client, err := dial(target.ClientConfig)
	if err != nil {
		return err
	}
	me, err := client.Me(ctx)
	if err != nil {
		return err
	}
	s := &operator{l0: remoteLedger{client}, actor: me.Auth.Principal, supervised: target.L3Session != "", clock: wallClock{},
		serverURL: cmp.Or(target.BaseURL, me.PublicURL)}
	res, err := parsed.run(ctx, s, "")
	if err != nil {
		return err
	}
	if err := writeOperationOutput(stdout, res, jsonOut); err != nil {
		return err
	}
	_, rejection := steerStatus(res)
	if rejection != "" {
		return errors.New(rejection)
	}
	return nil
}

func writeOperationOutput(stdout io.Writer, res opResult, jsonOut bool) error {
	if jsonOut || res.text == "" {
		return writeJSON(stdout, res.data)
	}
	_, err := io.WriteString(stdout, res.text)
	return err
}

func redactedError(err error) error {
	message, _ := domain.RedactText(err.Error())
	return errors.New(message)
}

func (r remoteLedger) EditObjective(ctx context.Context, _ domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) error {
	return r.commandClient.EditObjective(ctx, id, title, fields...)
}

func (r remoteLedger) SetObjectiveClosed(ctx context.Context, _ domain.Principal, id domain.ID, closed bool, relay ...domain.MessageRelay) error {
	return r.commandClient.SetObjectiveClosed(ctx, id, closed, relay...)
}

func (r remoteLedger) EditKeyResult(ctx context.Context, _ domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) error {
	return r.commandClient.EditKeyResult(ctx, id, title, fields...)
}

func (r remoteLedger) SetKeyResultClosed(ctx context.Context, _ domain.Principal, id domain.ID, closed bool, reason string, relay ...domain.MessageRelay) error {
	return r.commandClient.SetKeyResultClosed(ctx, id, closed, reason, relay...)
}

func (r remoteLedger) MoveKeyResult(ctx context.Context, _ domain.Principal, id, objectiveID domain.ID, relay ...domain.MessageRelay) error {
	return r.commandClient.MoveKeyResult(ctx, id, objectiveID, relay...)
}

func (r remoteLedger) RevertRelayedGoal(ctx context.Context, _ domain.Principal, id domain.ID) error {
	return r.commandClient.RevertRelayedGoal(ctx, id)
}

func (r remoteLedger) MoveDossier(ctx context.Context, _ domain.Principal, id domain.ID, baseRev domain.Revision, krID domain.ID) (domain.Dossier, error) {
	return r.commandClient.MoveDossier(ctx, id, baseRev, krID)
}

func (r remoteLedger) FoldDossier(ctx context.Context, _ domain.Principal, id domain.ID, baseRev domain.Revision, parentID domain.ID) (domain.Dossier, error) {
	return r.commandClient.FoldDossier(ctx, id, baseRev, parentID)
}

func (r remoteLedger) TransferDossier(ctx context.Context, _ domain.Principal, id, to domain.ID, reason string) (domain.Dossier, error) {
	return r.commandClient.TransferDossier(ctx, id, to, reason)
}
