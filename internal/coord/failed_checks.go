package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// FailedChecks describes the latest failures on the delivery.
// A new round can name its evidence receipts (SPEC §4.1).
func FailedChecks(ctx context.Context, r store.Reader, d domain.Dossier, evidence ...string) (string, error) {
	return checkBrief(ctx, r, d, false, evidence)
}

// CheckBrief describes failures and scoped comparison notes for the coordinator.
func CheckBrief(ctx context.Context, r store.Reader, d domain.Dossier) (string, error) {
	return checkBrief(ctx, r, d, true, nil)
}

func checkBrief(ctx context.Context, r store.Reader, d domain.Dossier, scopedNotes bool, evidence []string) (string, error) {
	if d.Delivery == nil || (d.Delivery.IntentRev != d.Intent.Rev && len(evidence) == 0) {
		return "", nil
	}
	probes, err := r.ProbeResults(ctx, d.ID)
	if err != nil {
		return "", fmt.Errorf("coord: load check results %s: %w", d.ID, err)
	}
	latest := map[domain.ID]domain.ID{}
	slices.SortStableFunc(probes, func(a, b domain.ProbeResult) int {
		return cmp.Or(a.RecordedAt.Compare(b.RecordedAt), cmp.Compare(a.ID, b.ID))
	})
	for _, p := range probes {
		if p.DeliverySHA256 != d.Delivery.ArtifactSHA256 || p.IntentRev != d.Delivery.IntentRev {
			continue
		}
		if len(evidence) > 0 && !slices.Contains(evidence, "probe:"+string(p.ID)) {
			continue
		}
		delete(latest, p.CheckID)
		if p.Result == domain.VerificationFail || scopedNotes && p.CheckID == domain.ScopedCheckID {
			latest[p.CheckID] = p.ID
		}
	}
	if len(latest) == 0 {
		return "", nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
	if err != nil {
		return "", fmt.Errorf("coord: load check events %s: %w", d.ID, err)
	}
	output := map[domain.ID]string{}
	for _, row := range rows {
		for _, change := range row.Detail.Changes {
			var text string
			switch change.Field {
			case domain.ProbeFailureField:
				if json.Unmarshal(change.After, &text) == nil {
					output[row.EntityID] = text
				}
			}
		}
	}
	var out strings.Builder
	shown := map[string]domain.ID{}
	for _, p := range probes {
		if latest[p.CheckID] != p.ID {
			continue
		}
		if p.Result != domain.VerificationFail {
			if text := output[p.ID]; text != "" {
				fmt.Fprintf(&out, "%s: %s\n", p.CheckID, strings.ReplaceAll(text, "\n", "\n  "))
			}
			continue
		}
		spec := "the tests of the affected packages"
		if i := slices.IndexFunc(d.Intent.Acceptance, func(c domain.Check) bool { return c.ID == p.CheckID }); i >= 0 {
			spec = d.Intent.Acceptance[i].Spec
		}
		text := cmp.Or(output[p.ID], "Its output is not available.")
		if same, ok := shown[text]; ok {
			text = "The same as check " + string(same) + "."
		} else {
			shown[text] = p.CheckID
		}

		fmt.Fprintf(&out, "Failed check %s: %s\n  %s\n", p.CheckID, spec, strings.ReplaceAll(text, "\n", "\n  "))
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}
