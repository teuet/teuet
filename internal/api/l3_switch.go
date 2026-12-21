package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

const L3SessionHeader = "X-Teuet-L3-Session"

func (rt router) l3Switch() {
	svc := rt.cfg.Service
	query(rt, "GET /api/v1/l3/status", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal) (domain.HostedL3Lease, error) {
		if r.URL.RawQuery != "" {
			return domain.HostedL3Lease{}, errBadRequest
		}
		return svc.L3Status(r.Context(), auth.Principal)
	})
	command(rt, "POST /api/v1/l3/switch", human, svc.SwitchL3, nil)
	command(rt, "POST /api/v1/l3/renew", planners, func(ctx context.Context, actor domain.Principal, _ struct{}) (domain.HostedL3Lease, error) {
		return svc.RenewL3(ctx, actor)
	}, nil)
}

func parseL3Session(value string) (int64, domain.Hash, error) {
	number, proof, ok := strings.Cut(value, ".")
	epoch, err := strconv.ParseInt(number, 10, 64)
	if !ok || err != nil || epoch < 1 || !validToken(proof) || len(proof) < 32 {
		return 0, "", errBadRequest
	}
	return epoch, TokenHash(proof), nil
}

func (c *Client) L3Status(ctx context.Context) (domain.HostedL3Lease, error) {
	return get[domain.HostedL3Lease](ctx, c, "/api/v1/l3/status", nil)
}

func (c *Client) SwitchL3(ctx context.Context, req kernel.L3SwitchRequest) (domain.HostedL3Lease, error) {
	return send[domain.HostedL3Lease](ctx, c, "/api/v1/l3/switch", req)
}

func (c *Client) RenewL3(ctx context.Context) (domain.HostedL3Lease, error) {
	return send[domain.HostedL3Lease](ctx, c, "/api/v1/l3/renew", struct{}{})
}
