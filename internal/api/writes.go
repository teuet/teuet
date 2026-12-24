package api

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/work"
)

type objectiveRequest struct {
	domain.GoalFields
	Title    string `json:"title"`
	Priority int    `json:"priority"`
}

type priorityRequest struct {
	domain.MessageRelay
	Priority int `json:"priority"`
}

type emergencyRequest struct {
	Emergency bool `json:"emergency"`
}

type aliasRequest struct {
	Kind  domain.EntityKind `json:"kind"`
	ID    domain.ID         `json:"id"`
	Alias string            `json:"alias"`
}

type keyResultRequest struct {
	domain.GoalFields
	ObjectiveID domain.ID `json:"objective_id"`
	Title       string    `json:"title"`
}

type dependenciesRequest struct {
	BaseRev      domain.Revision `json:"base_rev"`
	Dependencies []domain.ID     `json:"dependencies"`
	AtMerge      bool            `json:"at_merge,omitempty"`
	settingRequest
}

type settingRequest struct {
	Reason string `json:"reason,omitempty"`
	Pin    bool   `json:"pin,omitempty"`
}

func (r settingRequest) setting() domain.Setting {
	return domain.Setting{Reason: r.Reason, Pin: r.Pin}
}

type limitRequest struct {
	Scope domain.ID `json:"scope"`
	Max   *int      `json:"max"` // null removes the limit
	settingRequest
}

type l2SwitchRequest struct {
	Scope  domain.ID `json:"scope"`
	On     bool      `json:"on"`
	Reason string    `json:"reason,omitempty"`
}

type proposalApproval struct {
	Proposal domain.Proposal      `json:"proposal"`
	Version  domain.GenomeVersion `json:"version"`
}

type ruleMutation struct {
	Rule    domain.GlobalRule    `json:"rule"`
	Version domain.GenomeVersion `json:"version"`
}

type ruleDecideRequest struct {
	domain.MessageRelay
	Keep   bool   `json:"keep"`
	Reason string `json:"reason,omitempty"`
	// ActionToken is sent by the web client; deciding twice changes nothing, so it is not recorded.
	ActionToken string `json:"action_token,omitempty"`
}

type steerCommand interface {
	ApplySteer(context.Context, domain.Principal, steer.Request) (steer.Result, error)
}

type withdrawCommand interface {
	WithdrawAsk(context.Context, domain.Principal, domain.ID) (domain.Ask, error)
}

type claimCommand interface {
	Claim(context.Context, domain.Principal, work.ClaimRequest) (work.ClaimResult, error)
}

type defectCommand interface {
	ReportDefect(context.Context, domain.Principal, kernel.DefectReport) error
}

type reopenCommand interface {
	ReopenDossier(context.Context, domain.Principal, kernel.ReopenRequest) (domain.Dossier, error)
}

type closeAsRightCommand interface {
	CloseAsRight(context.Context, domain.Principal, kernel.CloseAsRightRequest) (domain.Dossier, error)
}

type capCommand interface {
	SetRollingCap(context.Context, domain.Principal, kernel.SetRollingCapRequest) (domain.BudgetPolicy, error)
}

func (rt router) writes() {
	svc := rt.cfg.Service
	rt.okrWrites()
	command(rt, "POST /api/v1/objectives", planners, func(ctx context.Context, actor domain.Principal, req objectiveRequest) (domain.Objective, error) {
		return svc.CreateObjective(ctx, actor, req.Title, req.Priority, req.GoalFields)
	}, nil)
	post(rt, "POST /api/v1/objectives/{id}/priority", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req priorityRequest) (success, error) {
		err := svc.SetObjectivePriority(r.Context(), auth.Principal, domain.ID(r.PathValue("id")), req.Priority, req.MessageRelay)
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/objectives/{id}/emergency", human, func(r *http.Request, auth domain.AuthenticatedPrincipal, req emergencyRequest) (success, error) {
		err := svc.SetObjectiveEmergency(r.Context(), auth.Principal, domain.ID(r.PathValue("id")), req.Emergency)
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/aliases", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req aliasRequest) (success, error) {
		err := svc.SetAlias(r.Context(), auth.Principal, req.Kind, req.ID, req.Alias)
		return success{OK: err == nil}, err
	})
	command(rt, "POST /api/v1/key-results", planners, func(ctx context.Context, actor domain.Principal, req keyResultRequest) (domain.KeyResult, error) {
		return svc.CreateKeyResult(ctx, actor, req.ObjectiveID, req.Title, req.GoalFields)
	}, nil)
	command(rt, "POST /api/v1/dossiers", planners, svc.CreateDossier, nil)
	post(rt, "POST /api/v1/dossiers/{id}/dependencies", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req dependenciesRequest) (domain.Dossier, error) {
		return svc.SetDependencies(r.Context(), auth.Principal, domain.ID(r.PathValue("id")), req.BaseRev,
			domain.Order{After: req.Dependencies, AtMerge: req.AtMerge, Setting: req.setting()})
	})
	post(rt, "POST /api/v1/dossiers/{id}/first", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req settingRequest) (domain.Dossier, error) {
		return svc.SetFirst(r.Context(), auth.Principal, domain.ID(r.PathValue("id")), req.setting())
	})
	post(rt, "POST /api/v1/dossiers/{id}/await", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, _ struct{}) (domain.Dossier, error) {
		return svc.AwaitDossier(r.Context(), auth.Principal, domain.ID(r.PathValue("id")))
	})
	post(rt, "POST /api/v1/dossiers/{id}/read", planners|headless, func(r *http.Request, auth domain.AuthenticatedPrincipal, _ struct{}) (success, error) {
		err := svc.RecordItemRead(r.Context(), auth.Principal, domain.ID(r.PathValue("id")))
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/limits", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req limitRequest) (success, error) {
		err := svc.SetRunLimit(r.Context(), auth.Principal, req.Scope, req.Max, req.setting())
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/l2", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req l2SwitchRequest) (success, error) {
		err := svc.SwitchL2(r.Context(), auth.Principal, req.Scope, req.On, domain.Setting{Reason: req.Reason})
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/dossiers/{id}/title", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req editFieldsRequest) (domain.Dossier, error) {
		return svc.RetitleDossier(r.Context(), auth.Principal, domain.ID(r.PathValue("id")), req.Title, req.GoalFields)
	})
	command(rt, "POST /api/v1/dossiers/{id}/reopen", planners, optionalCommand(svc, reopenCommand.ReopenDossier),
		func(req *kernel.ReopenRequest) *domain.ID { return &req.DossierID })
	command(rt, "POST /api/v1/dossiers/{id}/close-as-right", planners, optionalCommand(svc, closeAsRightCommand.CloseAsRight),
		func(req *kernel.CloseAsRightRequest) *domain.ID { return &req.DossierID })
	rt.handle("POST /api/v1/dossiers/{id}/steer", viewers, rt.applySteer)
	post(rt, "POST /api/v1/verdicts", planners|run, rt.recordVerdict)
	command(rt, "POST /api/v1/verdicts/{id}/deny", human, svc.DenyVerdict,
		func(req *kernel.DenyVerdictRequest) *domain.ID { return &req.VerdictID })
	post(rt, "POST /api/v1/asks", viewers|run, rt.openAsk)
	command(rt, "POST /api/v1/asks/{id}/answer", planners, svc.AnswerAsk,
		func(req *kernel.AskAnswer) *domain.ID { return &req.AskID })
	action(rt, "POST /api/v1/asks/{id}/withdraw", optionalCommand(svc, withdrawCommand.WithdrawAsk))
	command(rt, "POST /api/v1/unclaimed/{id}/claim", planners, optionalCommand(svc, claimCommand.Claim),
		func(req *work.ClaimRequest) *domain.ID { return &req.ItemID })
	post(rt, "POST /api/v1/findings/{id}/decide", viewers, rt.decideFinding)
	command(rt, "POST /api/v1/proposals/{id}/approve", planners, func(ctx context.Context, actor domain.Principal, req kernel.ApproveProposalRequest) (proposalApproval, error) {
		proposal, version, err := svc.ApproveProposal(ctx, actor, req)
		return proposalApproval{Proposal: proposal, Version: version}, err
	}, func(req *kernel.ApproveProposalRequest) *domain.ID { return &req.ProposalID })
	command(rt, "POST /api/v1/proposals/{id}/reject", planners, svc.RejectProposal,
		func(req *kernel.RejectProposalRequest) *domain.ID { return &req.ProposalID })
	post(rt, "POST /api/v1/proposals", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
		if req.RunID != nil {
			return domain.Proposal{}, errForbidden
		}
		return svc.SubmitProposal(r.Context(), auth.Principal, req)
	})
	command(rt, "POST /api/v1/genome/rollback", human, svc.RollbackGenome, nil)
	command(rt, "POST /api/v1/rules", planners, func(ctx context.Context, actor domain.Principal, req kernel.AddRuleRequest) (ruleMutation, error) {
		rule, version, err := svc.AddRule(ctx, actor, req)
		return ruleMutation{Rule: rule, Version: version}, err
	}, nil)
	post(rt, "POST /api/v1/rules/{id}/decide", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req ruleDecideRequest) (ruleMutation, error) {
		rule, version, err := svc.DecideRule(r.Context(), auth.Principal, domain.ID(r.PathValue("id")), req.Keep, req.Reason, req.MessageRelay)
		return ruleMutation{Rule: rule, Version: version}, err
	})
	command(rt, "POST /api/v1/rules/{id}/again", planners, svc.RepeatRule,
		func(req *kernel.RepeatRuleRequest) *domain.ID { return &req.RuleID })
	command(rt, "POST /api/v1/autonomy", human, svc.SetAutonomy, nil)
	command(rt, "POST /api/v1/defects", planners, optionalAction(svc, defectCommand.ReportDefect), nil)
	command(rt, "POST /api/v1/budget", human, optionalCommand(svc, capCommand.SetRollingCap), nil)
	command(rt, "POST /api/v1/nodes/retire", human, acknowledge(svc.RetireNode), nil)
	command(rt, "POST /api/v1/eval-cases", human, svc.AddEvalCase, nil)
	command(rt, "POST /api/v1/audit/cold-start", human, svc.EvaluateAuditColdStart, nil)
	command(rt, "POST /api/v1/l3/journal", planners, svc.L3JournalSet, nil)
	command(rt, "POST /api/v1/l3/say", planners, svc.SayToSupervisor, nil)
	command(rt, "POST /api/v1/known", planners, svc.KnownMutate, nil)
	command(rt, "POST /api/v1/tokens", human, svc.IssueToken, nil)
	action(rt, "POST /api/v1/tokens/{id}/revoke", acknowledge(rt.revokeToken))
	command(rt, "POST /api/v1/members/profile", human, svc.UpsertMember, nil)
	command(rt, "POST /api/v1/grants", human, svc.CreateGrant, nil)
	action(rt, "POST /api/v1/grants/{id}/revoke", acknowledge(svc.RevokeGrant))
	post(rt, "POST /api/v1/join", human|invite, rt.join)
}

func (s *Server) applySteer(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
	req, err := readJSON[steer.Request](w, r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := bindID(&req.DossierID, domain.ID(r.PathValue("id"))); err != nil {
		writeError(w, r, err)
		return
	}
	if role(auth) == headless && (req.Scope == domain.SteerCancel || req.OnBehalfOf != nil || req.SourceMsgID != "") {
		writeError(w, r, errForbidden)
		return
	}
	call := optionalCommand(s.cfg.Service, steerCommand.ApplySteer)
	result, err := call(r.Context(), auth.Principal, req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var failure *rpcError
	switch result.Outcome {
	case steer.Stale:
		failure = errStaleSteer
	case steer.RateLimited:
		failure = &rpcError{http.StatusTooManyRequests, "rate_limited", result.RateLimitMessage()}
	default:
		writeJSON(w, r, http.StatusOK, result)
		return
	}
	data, err := json.Marshal(result)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, r, failure.status, rpcEnvelope{Error: failure.message, Code: failure.code, Result: data})
}

func (s *Server) recordVerdict(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.VerdictRequest) (domain.Verdict, error) {
	switch role(auth) {
	case human:
		if req.Provenance == domain.VerdictHuman {
			return s.cfg.Service.RecordVerdict(r.Context(), auth.Principal, req)
		}
	case l3:
		if req.Provenance == domain.VerdictHumanRelayed || req.Provenance == domain.VerdictL3Delegated {
			return s.cfg.Service.RecordVerdict(r.Context(), auth.Principal, req)
		}
	case run:
		if req.Provenance == domain.VerdictAgent && req.DossierID == *auth.Scope.DossierID && req.AskID == nil {
			return s.cfg.Service.RecordVerdict(r.Context(), auth.Principal, req)
		}
	}
	return domain.Verdict{}, errForbidden
}

func (s *Server) openAsk(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.AskRequest) (domain.Ask, error) {
	switch role(auth) {
	case run:
		if len(req.DossierIDs) != 1 || req.DossierIDs[0] != *auth.Scope.DossierID {
			return domain.Ask{}, errForbidden
		}
	case headless:
		if req.Kind == domain.AskIrreversibleRisk || req.Kind == domain.AskAuthorization {
			return domain.Ask{}, errForbidden
		}
	}
	return s.cfg.Service.OpenAsk(r.Context(), auth.Principal, req)
}

func (s *Server) decideFinding(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.DecideFindingRequest) (domain.AuditFinding, error) {
	if err := bindID(&req.FindingID, domain.ID(r.PathValue("id"))); err != nil {
		return domain.AuditFinding{}, err
	}
	if role(auth) == headless && (req.ScheduleRework || (req.Action != domain.FindingAcknowledged && req.Action != domain.FindingDismissed)) {
		return domain.AuditFinding{}, errForbidden
	}
	return s.cfg.Service.DecideFinding(r.Context(), auth.Principal, req)
}

func (s *Server) join(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.JoinRequest) (kernel.JoinResult, error) {
	if auth.Scope.InviteOnly && auth.Owner != req.MemberID {
		return kernel.JoinResult{}, errForbidden
	}
	return s.cfg.Service.Join(r.Context(), auth.Principal, req)
}
