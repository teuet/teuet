package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
)

type heartbeatCommand interface {
	Heartbeat(context.Context, domain.Principal, kernel.HeartbeatRequest) (kernel.HeartbeatResult, error)
}

type probeCommand interface {
	ReportProbe(context.Context, domain.Principal, kernel.ReportProbeRequest) (domain.PoolSnapshot, error)
}

type loginChallengeCommand interface {
	ReportLoginChallenge(context.Context, domain.Principal, kernel.ReportLoginChallengeRequest) (domain.Alert, error)
}

type sideEffectCommand interface {
	CheckSideEffect(context.Context, domain.Principal, kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error)
}

type digestsRequest struct {
	Kind string `json:"kind"`
}

func (rt router) fleet() {
	svc := rt.cfg.Service
	nodeCommand(rt, "POST /node/pull-lease", func(ctx context.Context, actor domain.Principal, req kernel.PullLeaseRequest) (leaseResponse, error) {
		result, err := svc.PullLease(ctx, actor, req)
		return leaseResponse(result), err
	}, func(req *kernel.PullLeaseRequest) *domain.ID { return &req.NodeID })
	nodeCommand(rt, "POST /node/host-l3", svc.RequestHostL3, func(req *kernel.HostL3Request) *domain.ID { return &req.NodeID })
	nodeCommand(rt, "POST /node/heartbeat", optionalCommand(svc, heartbeatCommand.Heartbeat), func(req *kernel.HeartbeatRequest) *domain.ID { return &req.NodeID })
	nodeCommand(rt, "POST /node/live-messages", svc.LiveMessages, func(req *kernel.LiveMessagesRequest) *domain.ID { return &req.NodeID })
	nodeCommand(rt, "POST /node/sync-runtimes", svc.SyncNodeDeclaration, func(req *kernel.SyncNodeDeclarationRequest) *domain.ID { return &req.NodeID })
	nodeCommand(rt, "POST /node/report-probe", optionalCommand(svc, probeCommand.ReportProbe),
		func(req *kernel.ReportProbeRequest) *domain.ID { return &req.NodeID })
	nodeCommand(rt, "POST /node/report-login-challenge", optionalCommand(svc, loginChallengeCommand.ReportLoginChallenge),
		func(req *kernel.ReportLoginChallengeRequest) *domain.ID { return &req.NodeID })
	rt.handle("GET /node/artifacts/{sha256}", node, rt.nodeArtifact)
	post(rt, "POST /node/receipt", node|run, rt.recordReceipt)
	command(rt, "POST /node/check-side-effect", node, optionalCommand(svc, sideEffectCommand.CheckSideEffect), nil)
	command(rt, "POST /node/record-side-effect", node, svc.RecordSideEffect, nil)
	command(rt, "POST /node/resolve-side-effect", node, svc.ResolveSideEffect, nil)
	command(rt, "POST /node/coordinator-decision", node, svc.ApplyCoordinatorDecision, nil)
	command(rt, "POST /node/audit-findings", node, func(ctx context.Context, actor domain.Principal, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
		rows, err := svc.SubmitAuditFindings(ctx, actor, req)
		return list(rows), err
	}, nil)
	post(rt, "POST /node/proposal", node, func(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
		if req.RunID == nil {
			return domain.Proposal{}, errForbidden
		}
		return svc.SubmitProposal(r.Context(), auth.Principal, req)
	})
	command(rt, "POST /node/shadow-result", node, svc.RecordShadowResult, nil)
	post(rt, "POST /node/repositories", node, func(r *http.Request, _ domain.AuthenticatedPrincipal, _ struct{}) ([]domain.ID, error) {
		repos, err := svc.Repositories(r.Context())
		if err != nil {
			return nil, err
		}
		ids := make([]domain.ID, len(repos))
		for i, repo := range repos {
			ids[i] = repo.ID
		}
		return ids, nil
	})
	post(rt, "POST /node/shared-repositories", node, func(r *http.Request, _ domain.AuthenticatedPrincipal, _ struct{}) ([]SharedRepository, error) {
		repos, err := svc.Repositories(r.Context())
		shared := []SharedRepository{}
		for _, repo := range repos {
			targets := slices.Clone(repo.Targets)
			slices.SortStableFunc(targets, func(a, b domain.PublicationTarget) int {
				return cmp.Or(cmp.Compare(branchOrder(a.Branch), branchOrder(b.Branch)), cmp.Compare(a.Branch, b.Branch))
			})
			for _, target := range targets {
				if address, branch, ok := target.SharedGit(); ok {
					shared = append(shared, SharedRepository{ID: repo.ID, Address: address, Branch: branch})
					break
				}
			}
		}
		return shared, err
	})
	post(rt, "POST /node/match-repository", node, func(r *http.Request, _ domain.AuthenticatedPrincipal, key string) ([]domain.ID, error) {
		ctx := r.Context()
		repos, err := svc.Repositories(ctx)
		ids := []domain.ID{}
		for _, repo := range repos {
			if key != "" && !repo.External() && observer.OriginKey(observer.Origin(ctx, repo.Root)) == key {
				ids = append(ids, repo.ID)
			}
		}
		return ids, err
	})
	post(rt, "POST /node/terminal-dossiers", node, func(r *http.Request, _ domain.AuthenticatedPrincipal, ids []domain.ID) ([]domain.ID, error) {
		terminal := []domain.ID{}
		for _, id := range ids {
			if d, err := svc.Dossier(r.Context(), id); err == nil && domain.TerminalState(d.State) {
				terminal = append(terminal, id)
			}
		}
		return terminal, nil
	})
	post(rt, "POST /deadman/digests", human|node, func(r *http.Request, _ domain.AuthenticatedPrincipal, req digestsRequest) ([]domain.Digest, error) {
		rows, err := svc.Digests(r.Context(), req.Kind)
		return list(rows), err
	})
	post(rt, "POST /deadman/alert", human|node, func(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.DeadmanAlertRequest) (domain.Alert, error) {
		req.Addressee = cmp.Or(req.Addressee, auth.Owner, auth.Principal.ID)
		return svc.RecordDeadmanAlert(r.Context(), auth.Principal, req)
	})
	post(rt, "POST /deadman/notifier-status", human|node, func(r *http.Request, _ domain.AuthenticatedPrincipal, _ struct{}) (domain.NotifierStatus, error) {
		return svc.NotifierStatus(r.Context())
	})
	post(rt, "POST /api/v1/cas/presign", node|run, rt.presign)
}

func nodeCommand[Req, T any](rt router, pattern string, call func(context.Context, domain.Principal, Req) (T, error), nodeID func(*Req) *domain.ID) {
	post(rt, pattern, node, func(r *http.Request, auth domain.AuthenticatedPrincipal, req Req) (T, error) {
		id := nodeID(&req)
		if *id != "" && *id != auth.Principal.ID {
			return *new(T), errForbidden
		}
		*id = auth.Principal.ID
		return call(r.Context(), auth.Principal, req)
	})
}

func (s *Server) recordReceipt(r *http.Request, auth domain.AuthenticatedPrincipal, req kernel.RunReceipt) (domain.Run, error) {
	if role(auth) == run {
		if req.RunID != *auth.Scope.RunID {
			return domain.Run{}, errForbidden
		}
		if req.LeaseEpoch != *auth.Scope.LeaseEpoch {
			return domain.Run{}, kernel.ErrStaleEpoch
		}
	}
	if s.cfg.CAS == nil && s.cfg.CASRoot != "" {
		for _, artifact := range req.Artifacts {
			if err := plugin.VerifyCASArtifact(s.cfg.CASRoot, artifact); err != nil {
				return domain.Run{}, fmt.Errorf("%w: %v", kernel.ErrInvalid, err)
			}
		}
	}
	return s.cfg.Service.RecordReceipt(r.Context(), auth.Principal, req)
}

func (s *Server) presign(r *http.Request, _ domain.AuthenticatedPrincipal, req PresignCASRequest) (cas.PresignedURL, error) {
	if !domain.ValidDigest(req.SHA256) || req.Size < 0 {
		return cas.PresignedURL{}, cas.ErrInvalidRef
	}
	if s.cfg.CAS == nil {
		// A solo node using a legacy local CAS root can continue writing directly.
		return cas.PresignedURL{}, errUnavailable
	}
	return s.cfg.CAS.PresignUpload(r.Context(), req.SHA256, req.Size, cas.DefaultPresignTTL)
}

// The local signed HTTP route buffers a bounded object for the CAS PutRaw contract.
const maxLocalUpload = 64 << 20

func (s *Server) casObject(w http.ResponseWriter, r *http.Request) {
	hash := domain.Hash(r.PathValue("sha256"))
	q := r.URL.Query()
	expires, err := strconv.ParseInt(q.Get("expires"), 10, 64)
	if len(s.cfg.SigningSecret) == 0 || !domain.ValidDigest(hash) || err != nil ||
		q.Get("sig") == "" || !cas.VerifyLocalSignature(s.cfg.SigningSecret, r.Method, hash, expires, q.Get("sig"), s.now()) {
		writeError(w, r, errForbidden)
		return
	}
	if s.cfg.CAS == nil {
		writeError(w, r, errUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		body, err := s.cfg.CAS.Get(r.Context(), hash)
		if err != nil {
			writeError(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
		return
	}
	if r.ContentLength > maxLocalUpload {
		writeError(w, r, errTooLarge)
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxLocalUpload)
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		if _, ok := err.(*http.MaxBytesError); ok {
			writeError(w, r, errTooLarge)
		} else {
			writeError(w, r, errBadRequest)
		}
		return
	}
	if err := s.cfg.CAS.PutRaw(r.Context(), hash, data); err != nil {
		if errors.Is(err, cas.ErrSecretBlocked) {
			if auditErr := s.cfg.Service.RecordArtifactScanBlocked(r.Context(), hash); auditErr != nil {
				writeError(w, r, auditErr)
				return
			}
		}
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) nodeArtifact(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
	content, err := s.cfg.Service.NodeArtifact(r.Context(), auth.Principal, domain.Hash(r.PathValue("sha256")))
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(content)
}

func (s *Server) artifact(w http.ResponseWriter, r *http.Request, _ domain.AuthenticatedPrincipal) {
	hash := domain.Hash(r.PathValue("sha256"))
	if !domain.ValidDigest(hash) {
		writeError(w, r, cas.ErrInvalidRef)
		return
	}
	artifact, body, err := s.cfg.Service.ArtifactContent(r.Context(), hash)
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Artifact-Type", string(artifact.Type))
	w.Header().Set("X-Secret-Scan", string(artifact.SecretScan))
	w.Header().Set("X-Artifact-Size", strconv.FormatInt(artifact.Size, 10))
	_, _ = w.Write(body)
}

// commit serves a commit of an item as the text a reader opens or downloads.
func (s *Server) commit(w http.ResponseWriter, r *http.Request, _ domain.AuthenticatedPrincipal) {
	name, text, err := s.cfg.Service.CommitText(r.Context(), domain.ID(r.PathValue("id")), domain.Hash(r.PathValue("sha256")))
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = w.Write(text)
}

func branchOrder(branch string) int {
	if branch == "refs/heads/main" {
		return 0
	}
	return 1
}
