package api

import (
	"context"
	"net/http"

	"github.com/teuet/teuet/internal/domain"
)

// OKR restructuring writes (SPEC §2.6): planners (human, L3) only, one audited event each.

type editFieldsRequest struct {
	domain.GoalFields
	Title string `json:"title"`
}

type closedRequest struct {
	domain.MessageRelay
	Closed bool `json:"closed"`
}

type keyResultClosedRequest struct {
	closedRequest
	Reason string `json:"reason,omitempty"`
}

type moveKeyResultRequest struct {
	domain.MessageRelay
	ObjectiveID domain.ID `json:"objective_id"`
}

type moveDossierRequest struct {
	BaseRev domain.Revision `json:"base_rev"`
	KRID    domain.ID       `json:"kr_id"`
}

type foldDossierRequest struct {
	BaseRev  domain.Revision `json:"base_rev"`
	ParentID domain.ID       `json:"parent_id"`
}

type transferDossierRequest struct {
	To     domain.ID `json:"to"`
	Reason string    `json:"reason"`
}

func (rt router) okrWrites() {
	svc := rt.cfg.Service
	id := func(r *http.Request) domain.ID { return domain.ID(r.PathValue("id")) }
	post(rt, "POST /api/v1/objectives/{id}/edit", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req editFieldsRequest) (success, error) {
		err := svc.EditObjective(r.Context(), auth.Principal, id(r), req.Title, req.GoalFields)
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/objectives/{id}/closed", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req closedRequest) (success, error) {
		err := svc.SetObjectiveClosed(r.Context(), auth.Principal, id(r), req.Closed, req.MessageRelay)
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/key-results/{id}/edit", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req editFieldsRequest) (success, error) {
		err := svc.EditKeyResult(r.Context(), auth.Principal, id(r), req.Title, req.GoalFields)
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/key-results/{id}/closed", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req keyResultClosedRequest) (success, error) {
		err := svc.SetKeyResultClosed(r.Context(), auth.Principal, id(r), req.Closed, req.Reason, req.MessageRelay)
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/key-results/{id}/move", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req moveKeyResultRequest) (success, error) {
		err := svc.MoveKeyResult(r.Context(), auth.Principal, id(r), req.ObjectiveID, req.MessageRelay)
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/okr/relayed/{id}/revert", human, func(r *http.Request, auth domain.AuthenticatedPrincipal, _ struct {
		ActionToken string `json:"action_token,omitempty"`
	}) (success, error) {
		err := svc.RevertRelayedGoal(r.Context(), auth.Principal, id(r))
		return success{OK: err == nil}, err
	})
	post(rt, "POST /api/v1/dossiers/{id}/move", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req moveDossierRequest) (domain.Dossier, error) {
		return svc.MoveDossier(r.Context(), auth.Principal, id(r), req.BaseRev, req.KRID)
	})
	post(rt, "POST /api/v1/dossiers/{id}/fold", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req foldDossierRequest) (domain.Dossier, error) {
		return svc.FoldDossier(r.Context(), auth.Principal, id(r), req.BaseRev, req.ParentID)
	})
	post(rt, "POST /api/v1/dossiers/{id}/transfer", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal, req transferDossierRequest) (domain.Dossier, error) {
		return svc.TransferDossier(r.Context(), auth.Principal, id(r), req.To, req.Reason)
	})
}

func (c *Client) EditObjective(ctx context.Context, id domain.ID, title string, fields ...domain.GoalFields) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/objectives/", id, "/edit"), nil, editFieldsRequest{GoalFields: domain.FirstGoalFields(fields), Title: title}, nil)
}

func (c *Client) SetObjectiveClosed(ctx context.Context, id domain.ID, closed bool, relay ...domain.MessageRelay) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/objectives/", id, "/closed"), nil, closedRequest{MessageRelay: domain.FirstRelay(relay), Closed: closed}, nil)
}

func (c *Client) EditKeyResult(ctx context.Context, id domain.ID, title string, fields ...domain.GoalFields) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/key-results/", id, "/edit"), nil, editFieldsRequest{GoalFields: domain.FirstGoalFields(fields), Title: title}, nil)
}

func (c *Client) SetKeyResultClosed(ctx context.Context, id domain.ID, closed bool, reason string, relay ...domain.MessageRelay) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/key-results/", id, "/closed"), nil, keyResultClosedRequest{closedRequest{MessageRelay: domain.FirstRelay(relay), Closed: closed}, reason}, nil)
}

func (c *Client) MoveKeyResult(ctx context.Context, id, objectiveID domain.ID, relay ...domain.MessageRelay) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/key-results/", id, "/move"), nil, moveKeyResultRequest{MessageRelay: domain.FirstRelay(relay), ObjectiveID: objectiveID}, nil)
}

func (c *Client) RevertRelayedGoal(ctx context.Context, id domain.ID) error {
	return c.json(ctx, http.MethodPost, idPath("/api/v1/okr/relayed/", id, "/revert"), nil, struct{}{}, nil)
}

func (c *Client) MoveDossier(ctx context.Context, id domain.ID, baseRev domain.Revision, krID domain.ID) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", id, "/move"), moveDossierRequest{BaseRev: baseRev, KRID: krID})
}

func (c *Client) FoldDossier(ctx context.Context, id domain.ID, baseRev domain.Revision, parentID domain.ID) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", id, "/fold"), foldDossierRequest{BaseRev: baseRev, ParentID: parentID})
}

func (c *Client) TransferDossier(ctx context.Context, id, to domain.ID, reason string) (domain.Dossier, error) {
	return send[domain.Dossier](ctx, c, idPath("/api/v1/dossiers/", id, "/transfer"), transferDossierRequest{To: to, Reason: reason})
}
