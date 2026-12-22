package genome

import (
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// ValidateDeclarationProposal requires a public source and the date it was read
// for each proposal that edits a model declaration.
func ValidateDeclarationProposal(p domain.Proposal) error {
	if len(p.Diff.DeclarationChanges) == 0 {
		return nil
	}
	if strings.TrimSpace(p.SourceCitation) == "" || p.SourceDate == nil || p.SourceDate.IsZero() {
		return fmt.Errorf("declaration-change proposal requires a public source and the date it was read")
	}
	return nil
}
