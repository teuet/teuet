package api

import (
	"net/http"
	"slices"

	"github.com/teuet/teuet/internal/domain"
)

const mcpToolsPath = "/api/v1/views/mcp-tools"

// Each tool requires access to all routes it can call. The routes themselves
// still authorize individual requests, including argument and resource checks.
var mcpToolRoutes = []struct {
	name     string
	patterns []string
}{
	{"next_item", []string{"POST /node/pull-lease"}},
	{"heartbeat", []string{"POST /node/heartbeat"}},
	{"submit", []string{"POST /node/receipt"}},
	{"progress", []string{"GET /api/v1/views/now", "GET /api/v1/views/goals"}},
	{"attention", []string{"GET /api/v1/views/attention"}},
	{"dispatch", []string{"POST /api/v1/dossiers"}},
	{"steer", []string{"POST /api/v1/dossiers/{id}/steer"}},
	{"answer", []string{"POST /api/v1/asks/{id}/answer"}},
	{"findings", []string{"GET /api/v1/views/now", "POST /api/v1/findings/{id}/decide"}},
	{"node_health", []string{"GET /api/v1/views/now"}},
}

func (rt router) mcpTools() {
	query(rt, "GET "+mcpToolsPath, authenticated|demo, func(_ *http.Request, auth domain.AuthenticatedPrincipal) ([]string, error) {
		access := role(auth)
		allowed := make([]string, 0, len(mcpToolRoutes))
		for _, tool := range mcpToolRoutes {
			denied := slices.ContainsFunc(tool.patterns, func(pattern string) bool {
				return !slices.ContainsFunc(*rt.registered, func(route routeRecord) bool {
					return route.pattern == pattern && route.permitted&access != 0
				})
			})
			if !denied {
				allowed = append(allowed, tool.name)
			}
		}
		return allowed, nil
	})
}
