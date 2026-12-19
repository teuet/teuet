package nodeagent

import (
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// InstructionSurfaceWarning is the pure decision behind the `teuet node doctor` warning
// for a node owner's personal agent configuration leaking into shared team runs (SPEC §9.3,
// §12.2; dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). A non-empty digest on an own_only node is
// expected (the node serves only its owner) and never warns; the same digest on a
// team_pool node means every runtime adapter on it would load that owner's global
// instructions, memory, skills, hooks, and MCP servers into teammates' runs.
func InstructionSurfaceWarning(quota domain.QuotaSharing, digest string) string {
	if quota != domain.QuotaTeamPool || strings.TrimSpace(digest) == "" {
		return ""
	}
	return "this node's runtime adapters would load the owner's personal instructions, memory, skills, hooks, and MCP servers into team_pool runs; " +
		"rerun `teuet node run --isolate-user-config`, or switch --quota-sharing to own_only"
}
