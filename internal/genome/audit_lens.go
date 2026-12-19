package genome

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// AuditLensBrief is the lens content delivered to the auditor.
type AuditLensBrief struct {
	ID       domain.ID            `json:"id"`
	Name     string               `json:"name"`
	Category domain.AuditCategory `json:"category,omitempty"`
	Prompt   string               `json:"prompt"`
}

// GatingRule states in plain words what a required human check and a passing probe each gate under
// the active autonomy policy, so the auditor judges deliveries against it instead of re-raising it.
func GatingRule(a domain.AutonomyPolicy) string {
	if a.HumanChecksGateMerge {
		return "Required kind:human checks and required probes must both pass before a delivery merges."
	}
	return "Required kind:human checks are acceptance evidence that hold only the delivered to confirmed " +
		"transition; the owner approves later. They do not block merge or delivery. Reversible merges " +
		"land automatically once the required probes pass, so probes are the merge gate."
}

func AuditLensContent(l domain.Lens) AuditLensBrief {
	return AuditLensBrief{ID: l.ID, Name: l.Name, Category: l.Category, Prompt: l.Prompt}
}

func AuditLensContents(lenses []domain.Lens) []AuditLensBrief {
	out := make([]AuditLensBrief, 0, len(lenses))
	for _, lens := range lenses {
		if lens.Kind == "audit" {
			out = append(out, AuditLensContent(lens))
		}
	}
	return out
}

func (l AuditLensBrief) EvidenceID() domain.ID {
	raw, _ := json.Marshal(l)
	return domain.ID(domain.SHA256Hex(raw))
}

// LiveAuditLenses keeps only exact lens contents with a recorded passing evaluation.
func LiveAuditLenses(ctx context.Context, r store.Reader, lenses []AuditLensBrief) ([]AuditLensBrief, error) {
	if len(lenses) == 0 {
		return lenses, nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAuditLensEvaluated}})
	if err != nil {
		return nil, err
	}
	passed := make(map[domain.ID]bool, len(rows))
	for _, row := range rows {
		if row.Detail.ReasonCode == "passed" {
			passed[row.EntityID] = true
		}
	}
	return slices.DeleteFunc(lenses, func(l AuditLensBrief) bool { return !passed[l.EvidenceID()] }), nil
}
