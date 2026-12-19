package genome

import (
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// ValidateDeclarationProposal rejects a declaration-change proposal (SPEC §4.3, evaluation
// requirement 4: an L3 may propose a declared model's tier/cost/tags through the existing
// proposal funnel) that does not name its public evidence source and the date it was read —
// for example the Artificial Analysis Coding Agent Index, Vals AI Terminal-Bench, or a vendor
// price page. A proposal touching no declaration carries no such requirement.
func ValidateDeclarationProposal(p domain.Proposal) error {
	if len(p.Diff.DeclarationChanges) == 0 {
		return nil
	}
	if strings.TrimSpace(p.SourceCitation) == "" || p.SourceDate == nil {
		return fmt.Errorf("declaration-change proposal requires a public source and the date it was read")
	}
	return nil
}
