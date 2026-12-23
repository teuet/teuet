package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// This private test server stands in for the unfinished API lane so the
// Phase 1–2 CLI fixtures can exercise their node recipes and legacy commands.
func testAPIHandler(s *operator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /command", s.handleCommand)
	mux.HandleFunc("POST /node/", s.handleNode)
	mux.HandleFunc("POST /deadman/", s.handleDeadman)
	return mux
}

func hashToken(raw string) domain.Hash { return api.TokenHash(raw) }

var rpcErrors = []struct {
	err    error
	code   string
	status int
}{
	{kernel.ErrStaleEpoch, "stale_epoch", http.StatusConflict},
	{kernel.ErrForbidden, "forbidden", http.StatusForbidden},
	{genome.ErrForbiddenZone, "forbidden_zone", http.StatusForbidden},
	{genome.ErrCooldownActive, "cooldown_active", http.StatusConflict},
	{genome.ErrRuleCapExceeded, "rule_cap_exceeded", http.StatusUnprocessableEntity},
	{genome.ErrColdStartActive, "cold_start_active", http.StatusConflict},
	{evolution.ErrProposalThrottled, "proposal_throttled", http.StatusTooManyRequests},
	{evolution.ErrExperimentConflict, "experiment_conflict", http.StatusConflict},
	{evolution.ErrEvidenceGateUnmet, "evidence_gate_unmet", http.StatusConflict},
	{store.ErrNotFound, "not_found", http.StatusNotFound},
	{store.ErrConflict, "conflict", http.StatusConflict},
	{kernel.ErrInvalid, "invalid", http.StatusUnprocessableEntity},
}

func writeRPCError(w http.ResponseWriter, err error) {
	for _, rpc := range rpcErrors {
		if errors.Is(err, rpc.err) {
			writeResponse(w, rpc.status, response{Error: err.Error(), Code: rpc.code})
			return
		}
	}
	writeResponse(w, http.StatusUnprocessableEntity, response{Error: err.Error()})
}

func (s *operator) handleNode(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if token = strings.TrimSpace(token); !ok || token == "" {
		writeResponse(w, http.StatusUnauthorized, response{Error: "invalid or missing node token", Code: "unauthorized"})
		return
	}
	auth, err := s.local().AuthenticateToken(r.Context(), api.TokenHash(token))
	principal := auth.Principal
	if err != nil || principal.Kind != domain.PrincipalNode || principal.ID == "" {
		writeResponse(w, http.StatusUnauthorized, response{Error: "invalid or missing node token", Code: "unauthorized"})
		return
	}
	switch r.URL.Path {
	case "/node/pull-lease":
		serveRPC(w, r, principal, s.local().PullLease, func(req *kernel.PullLeaseRequest) *domain.ID { return &req.NodeID })
	case "/node/host-l3":
		serveRPC(w, r, principal, s.local().RequestHostL3, func(req *kernel.HostL3Request) *domain.ID { return &req.NodeID })
	case "/node/heartbeat":
		serveRPC(w, r, principal, s.local().Heartbeat, func(req *kernel.HeartbeatRequest) *domain.ID { return &req.NodeID })
	case "/node/live-messages":
		serveRPC(w, r, principal, s.local().LiveMessages, func(req *kernel.LiveMessagesRequest) *domain.ID { return &req.NodeID })
	case "/node/report-probe":
		serveRPC(w, r, principal, s.local().ReportProbe, func(req *kernel.ReportProbeRequest) *domain.ID { return &req.NodeID })
	case "/node/report-login-challenge":
		serveRPC(w, r, principal, s.local().ReportLoginChallenge, func(req *kernel.ReportLoginChallengeRequest) *domain.ID { return &req.NodeID })
	case "/node/sync-runtimes":
		serveRPC(w, r, principal, s.local().SyncNodeDeclaration, func(req *kernel.SyncNodeDeclarationRequest) *domain.ID { return &req.NodeID })
	case "/node/receipt":
		serveRPC(w, r, principal, s.recordFleetReceipt, nil)
	case "/node/check-side-effect":
		serveRPC(w, r, principal, s.local().CheckSideEffect, nil)
	case "/node/record-side-effect":
		serveRPC(w, r, principal, s.local().RecordSideEffect, nil)
	case "/node/coordinator-decision":
		serveRPC(w, r, principal, s.local().ApplyCoordinatorDecision, nil)
	case "/node/audit-findings":
		serveRPC(w, r, principal, func(ctx context.Context, actor domain.Principal, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
			findings, err := s.local().SubmitAuditFindings(ctx, actor, req)
			return domain.NonNilSlice(findings), err
		}, nil)
	case "/node/proposal":
		serveRPC(w, r, principal, s.local().SubmitProposal, nil)
	case "/node/shadow-result":
		serveRPC(w, r, principal, s.local().RecordShadowResult, nil)
	case "/node/repositories":
		serveRPC(w, r, principal, func(ctx context.Context, _ domain.Principal, _ struct{}) ([]domain.ID, error) {
			repos, err := s.local().Repositories(ctx)
			if err != nil {
				return nil, err
			}
			ids := make([]domain.ID, len(repos))
			for i, repo := range repos {
				ids[i] = repo.ID
			}
			return ids, nil
		}, nil)
	default:
		writeResponse(w, http.StatusNotFound, response{Error: "unknown node endpoint"})
	}
}

func (s *operator) recordFleetReceipt(ctx context.Context, actor domain.Principal, req kernel.RunReceipt) (domain.Run, error) {
	for _, artifact := range req.Artifacts {
		if err := plugin.VerifyCASArtifact(s.casRoot, artifact); err != nil {
			return domain.Run{}, fmt.Errorf("%w: %v", kernel.ErrInvalid, err)
		}
	}
	return s.local().RecordReceipt(ctx, actor, req)
}

func serveRPC[Req, Result any](w http.ResponseWriter, r *http.Request, principal domain.Principal,
	call func(context.Context, domain.Principal, Req) (Result, error), nodeID func(*Req) *domain.ID,
) {
	req, err := readRequest[Req](w, r)
	if err != nil {
		action := filepath.Base(r.URL.Path)
		if action == "alert" {
			action = "deadman alert"
		}
		writeResponse(w, http.StatusBadRequest, response{Error: "invalid " + action + " request"})
		return
	}
	if nodeID != nil {
		id := nodeID(&req)
		if *id != "" && *id != principal.ID {
			writeResponse(w, http.StatusForbidden, response{Error: "node id does not match authenticated token", Code: "forbidden"})
			return
		}
		*id = principal.ID
	}
	result, err := call(r.Context(), principal, req)
	if err != nil {
		writeRPCError(w, err)
		return
	}
	writeResult(w, http.StatusOK, response{}, result, "could not encode response")
}

func (s *operator) handleDeadman(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/deadman/digests":
		serveRPC(w, r, s.actor, func(ctx context.Context, _ domain.Principal, req struct {
			Kind string `json:"kind"`
		}) ([]domain.Digest, error) {
			digests, err := s.local().Digests(ctx, req.Kind)
			return domain.NonNilSlice(digests), err
		}, nil)
	case "/deadman/alert":
		serveRPC(w, r, s.actor, func(ctx context.Context, actor domain.Principal, req kernel.DeadmanAlertRequest) (domain.Alert, error) {
			if req.Addressee == "" {
				req.Addressee = actor.ID
			}
			return s.local().RecordDeadmanAlert(ctx, actor, req)
		}, nil)
	case "/deadman/notifier-status":
		serveRPC(w, r, s.actor, func(ctx context.Context, _ domain.Principal, _ struct{}) (domain.NotifierStatus, error) {
			return s.local().NotifierStatus(ctx)
		}, nil)
	default:
		writeResponse(w, http.StatusNotFound, response{Error: "unknown deadman endpoint"})
	}
}

type socketKernelClient struct {
	home  string
	token string
}

// newSocketKernelClient constructs a node-authenticated KernelClient over the watcher Unix socket.
// The raw token stays strictly in HTTP Authorization headers and never enters request payloads (SPEC §9.2, K5).
func newSocketKernelClient(home, token string) nodeagent.KernelClient {
	return &socketKernelClient{home: home, token: token}
}

func (c *socketKernelClient) post(ctx context.Context, path string, reqBody, dst any) error {
	msg, status, err := postSocket(ctx, c.home, path, c.token, reqBody)
	if err != nil {
		return err
	}
	if msg.Error != "" || status != http.StatusOK {
		return decodeRPCError(msg.Code, msg.Error, status)
	}
	if dst != nil && len(msg.Result) > 0 {
		if err := json.Unmarshal(msg.Result, dst); err != nil {
			return fmt.Errorf("decode watcher response: %w", err)
		}
	}
	return nil
}

func decodeRPCError(code, msg string, status int) error {
	if msg == "" {
		msg = fmt.Sprintf("watcher returned HTTP %d", status)
	}
	if code == "unauthorized" {
		code = "forbidden"
	}
	for _, rpc := range rpcErrors {
		if code == rpc.code {
			return fmt.Errorf("%w: %s", rpc.err, msg)
		}
	}
	return errors.New(msg)
}

func socketResult[T any](ctx context.Context, c *socketKernelClient, path string, req any) (T, error) {
	var out T
	err := c.post(ctx, path, req, &out)
	return out, err
}

func (c *socketKernelClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	return socketResult[kernel.PullLeaseResult](ctx, c, "/node/pull-lease", req)
}

func (c *socketKernelClient) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	return socketResult[domain.HostedL3Lease](ctx, c, "/node/host-l3", req)
}

func (c *socketKernelClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	return socketResult[kernel.HeartbeatResult](ctx, c, "/node/heartbeat", req)
}

func (c *socketKernelClient) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	return socketResult[kernel.LiveMessagesResult](ctx, c, "/node/live-messages", req)
}

func (c *socketKernelClient) SyncNodeDeclaration(ctx context.Context, req kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	return socketResult[domain.Node](ctx, c, "/node/sync-runtimes", req)
}

func (c *socketKernelClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	return socketResult[domain.PoolSnapshot](ctx, c, "/node/report-probe", req)
}

func (c *socketKernelClient) ReportLoginChallenge(ctx context.Context, req kernel.ReportLoginChallengeRequest) (domain.Ask, error) {
	return socketResult[domain.Ask](ctx, c, "/node/report-login-challenge", req)
}

func (c *socketKernelClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	return socketResult[domain.Run](ctx, c, "/node/receipt", req)
}

func (c *socketKernelClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	return socketResult[kernel.CheckSideEffectResult](ctx, c, "/node/check-side-effect", req)
}

func (c *socketKernelClient) ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	return socketResult[domain.SideEffect](ctx, c, "/node/resolve-side-effect", req)
}

func (c *socketKernelClient) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	return socketResult[domain.SideEffect](ctx, c, "/node/record-side-effect", req)
}

func (c *socketKernelClient) ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	return socketResult[kernel.ApplyCoordinatorDecisionResult](ctx, c, "/node/coordinator-decision", req)
}

func (c *socketKernelClient) SubmitAuditFindings(ctx context.Context, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	return socketResult[[]domain.AuditFinding](ctx, c, "/node/audit-findings", req)
}

func (c *socketKernelClient) SubmitProposal(ctx context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
	return socketResult[domain.Proposal](ctx, c, "/node/proposal", req)
}

func (c *socketKernelClient) RecordShadowResult(ctx context.Context, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error) {
	return socketResult[domain.ShadowObservation](ctx, c, "/node/shadow-result", req)
}

func (c *socketKernelClient) RepositoryIDs(ctx context.Context) ([]domain.ID, error) {
	return socketResult[[]domain.ID](ctx, c, "/node/repositories", struct{}{})
}

func newDeadmanClient(home string) deadmanAPI { return &socketKernelClient{home: home} }

func (c *socketKernelClient) Digests(ctx context.Context, kind string) ([]domain.Digest, error) {
	return socketResult[[]domain.Digest](ctx, c, "/deadman/digests", struct {
		Kind string `json:"kind"`
	}{kind})
}

func (c *socketKernelClient) RecordDeadmanAlert(ctx context.Context, req kernel.DeadmanAlertRequest) (domain.Alert, error) {
	return socketResult[domain.Alert](ctx, c, "/deadman/alert", req)
}

func (c *socketKernelClient) NotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	return socketResult[domain.NotifierStatus](ctx, c, "/deadman/notifier-status", struct{}{})
}
