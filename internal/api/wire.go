package api

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

const maxRequest = 1 << 20

type rpcEnvelope struct {
	Error  string          `json:"error,omitempty"`
	Code   string          `json:"code,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type rpcError struct {
	status  int
	code    string
	message string
}

func (e *rpcError) Error() string   { return e.message }
func (e *rpcError) HTTPStatus() int { return e.status }

var (
	errUnauthorized   = &rpcError{http.StatusUnauthorized, "unauthorized", "invalid or missing credentials; send Authorization: Bearer <token>"}
	errForbidden      = &rpcError{http.StatusForbidden, "forbidden", "action forbidden for this credential"}
	errUnavailable    = &rpcError{http.StatusServiceUnavailable, "unavailable", "service unavailable"}
	errBadRequest     = &rpcError{http.StatusBadRequest, "invalid", "invalid request"}
	errTooLarge       = &rpcError{http.StatusRequestEntityTooLarge, "too_large", "request body is too large"}
	errInternal       = &rpcError{http.StatusInternalServerError, "internal", "internal server error"}
	errStaleSteer     = &rpcError{http.StatusConflict, "stale", "stale steer; review the delta and use the current revision"}
	errSteerRateLimit = &rpcError{http.StatusTooManyRequests, "rate_limited", "corrective steer rate limit reached"}
	errDemoRateLimit  = &rpcError{http.StatusTooManyRequests, "rate_limited", "too many demo entry attempts from this address; try again later"}
)

// Legacy node clients rely on these error codes.
var rpcErrors = []struct {
	cause  error
	code   string
	status int
}{
	{kernel.ErrHostL3LeaseHeld, "host_l3_held", http.StatusConflict},
	{kernel.ErrStaleEpoch, "stale_epoch", http.StatusConflict},
	{kernel.ErrInvitationUsed, "invitation_used", http.StatusForbidden},
	{kernel.ErrInvitationExpired, "invitation_expired", http.StatusForbidden},
	{kernel.ErrInvitationRevoked, "invitation_revoked", http.StatusForbidden},
	{kernel.ErrForbidden, "forbidden", http.StatusForbidden},
	{genome.ErrForbiddenZone, "forbidden_zone", http.StatusForbidden},
	{genome.ErrRuleCapExceeded, "rule_cap_exceeded", http.StatusUnprocessableEntity},
	{genome.ErrComparingCapExceeded, "comparing_cap_exceeded", http.StatusConflict},
	{genome.ErrColdStartActive, "cold_start_active", http.StatusConflict},
	{evolution.ErrProposalThrottled, "proposal_throttled", http.StatusTooManyRequests},
	{evolution.ErrEvidenceGateUnmet, "evidence_gate_unmet", http.StatusConflict},
	{store.ErrNotFound, "not_found", http.StatusNotFound},
	{cas.ErrNotFound, "cas_not_found", http.StatusNotFound},
	{store.ErrConflict, "conflict", http.StatusConflict},
	{kernel.ErrInvalid, "invalid", http.StatusUnprocessableEntity},
	{cas.ErrInvalidRef, "invalid_ref", http.StatusUnprocessableEntity},
	{cas.ErrSecretBlocked, "secret_blocked", http.StatusUnprocessableEntity},
	{cas.ErrDigestMismatch, "digest_mismatch", http.StatusUnprocessableEntity},
	{store.ErrReadOnly, "unavailable", http.StatusServiceUnavailable},
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var failure *rpcError
	if !errors.As(err, &failure) {
		failure = errInternal
		for _, entry := range rpcErrors {
			if errors.Is(err, entry.cause) {
				failure = &rpcError{entry.status, entry.code, err.Error()}
				break
			}
		}
	}
	if failure.status == http.StatusInternalServerError {
		LogFailure(r, err)
	}
	writeJSON(w, r, failure.status, rpcEnvelope{Error: failure.message, Code: failure.code})
}

// LogFailure records why a call ends with status 500. The caller does not learn the cause, so this
// line is the only trace. It names the route pattern, because a raw URL can carry a signature.
func LogFailure(r *http.Request, err error) {
	_, route, _ := strings.Cut(r.Pattern, " ")
	cause, _ := domain.RedactText(err.Error())
	log.Printf("api: %s %s failed: %q", r.Method, route, cause)
}

// failCall answers a failed call. A stopping server cancels its open calls: it drops the connection,
// so the caller does not take the lost server for a refusal.
func failCall(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		panic(http.ErrAbortHandler)
	}
	writeError(w, r, err)
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		LogFailure(r, err)
		status = http.StatusInternalServerError
		body = []byte(`{"error":"could not encode response","code":"internal"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func readJSON[T any](w http.ResponseWriter, r *http.Request, options ...json.Options) (T, error) {
	body := http.MaxBytesReader(w, r.Body, maxRequest)
	defer body.Close()
	data, err := io.ReadAll(body)
	var sizeError *http.MaxBytesError
	if errors.As(err, &sizeError) {
		return *new(T), errTooLarge
	}
	if err != nil {
		return *new(T), errBadRequest
	}
	var value *T
	options = append([]json.Options{domain.RejectUnknownFields, domain.IgnoreFieldCase}, options...)
	err = domain.DecodeJSON(data, &value, options...)
	var refused *domain.JSONError
	if errors.As(err, &refused) {
		return *new(T), invalidBody(refused.Problem)
	}
	if value == nil {
		return *new(T), invalidBody("document: expected a value, not null")
	}
	return *value, nil
}

func invalidBody(problem string) error {
	return &rpcError{errBadRequest.status, errBadRequest.code, errBadRequest.message + ": " + problem}
}

func query[T any](rt router, pattern string, permitted access, read func(*http.Request, domain.AuthenticatedPrincipal) (T, error)) {
	rt.handle(pattern, permitted, func(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
		result, err := read(r, auth)
		if err != nil {
			failCall(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, result)
	})
}

func readView[T any](rt router, pattern string, read func(context.Context) (T, error)) {
	query(rt, pattern, viewerReads, func(r *http.Request, _ domain.AuthenticatedPrincipal) (T, error) {
		return read(r.Context())
	})
}

func post[Req, T any](rt router, pattern string, permitted access, call func(*http.Request, domain.AuthenticatedPrincipal, Req) (T, error)) {
	rt.handle(pattern, permitted, func(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
		req, err := readJSON[Req](w, r, jsonv2.RejectUnknownMembers(auth.Principal.Kind != domain.PrincipalNode))
		if err != nil {
			writeError(w, r, err)
			return
		}
		var evID domain.ID
		result, err := call(r.WithContext(domain.CaptureEventID(r.Context(), &evID)), auth, req)
		if err != nil {
			failCall(w, r, err)
			return
		}
		if evID != "" {
			w.Header().Set("X-Teuet-Event-Id", string(evID))
		}
		if legacyRPC(r.URL.Path) {
			data, err := json.Marshal(result)
			if err != nil {
				writeError(w, r, err)
				return
			}
			writeJSON(w, r, http.StatusOK, rpcEnvelope{Result: data})
			return
		}
		writeJSON(w, r, http.StatusOK, result)
	})
}

func legacyRPC(path string) bool {
	return strings.HasPrefix(path, "/node/") || strings.HasPrefix(path, "/deadman/")
}

func command[Req, T any](rt router, pattern string, permitted access, call func(context.Context, domain.Principal, Req) (T, error),
	pathID func(*Req) *domain.ID,
) {
	post(rt, pattern, permitted, func(r *http.Request, auth domain.AuthenticatedPrincipal, req Req) (T, error) {
		if pathID != nil {
			if err := bindID(pathID(&req), domain.ID(r.PathValue("id"))); err != nil {
				return *new(T), err
			}
		}
		return call(r.Context(), auth.Principal, req)
	})
}

func action[T any](rt router, pattern string, call func(context.Context, domain.Principal, domain.ID) (T, error)) {
	query(rt, pattern, human, func(r *http.Request, auth domain.AuthenticatedPrincipal) (T, error) {
		return call(r.Context(), auth.Principal, domain.ID(r.PathValue("id")))
	})
}

func bindID(field *domain.ID, id domain.ID) error {
	if *field != "" && *field != id {
		return &rpcError{http.StatusBadRequest, "id_mismatch", "body ID does not match route ID"}
	}
	*field = id
	return nil
}

func optionalCommand[S any, Req, T any](svc kernel.Service, call func(S, context.Context, domain.Principal, Req) (T, error)) func(context.Context, domain.Principal, Req) (T, error) {
	return func(ctx context.Context, actor domain.Principal, req Req) (T, error) {
		impl, ok := any(svc).(S)
		if !ok {
			return *new(T), errUnavailable
		}
		return call(impl, ctx, actor, req)
	}
}

func optionalAction[S any, Req any](svc kernel.Service, call func(S, context.Context, domain.Principal, Req) error) func(context.Context, domain.Principal, Req) (success, error) {
	return optionalCommand(svc, func(impl S, ctx context.Context, actor domain.Principal, req Req) (success, error) {
		err := call(impl, ctx, actor, req)
		return success{OK: err == nil}, err
	})
}

type success struct {
	OK bool `json:"ok"`
}

func acknowledge[Req any](call func(context.Context, domain.Principal, Req) error) func(context.Context, domain.Principal, Req) (success, error) {
	return func(ctx context.Context, actor domain.Principal, req Req) (success, error) {
		err := call(ctx, actor, req)
		return success{OK: err == nil}, err
	}
}

func list[T any](rows []T) []T {
	if rows == nil {
		return []T{}
	}
	return rows
}

func invalidQuery(name string) error {
	return &rpcError{http.StatusBadRequest, "invalid", fmt.Sprintf("invalid %s query value", name)}
}
