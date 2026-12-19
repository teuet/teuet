package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// evidenceOperation answers the full event/artifact ids a first-screen view's summarized
// Evidence stands for (live-budget requirement 1): `teuet evidence goals`, `teuet evidence
// efficiency` or `teuet evidence efficiency:<metric name>`, the window flags scoping the
// efficiency scopes exactly like `teuet efficiency` itself.
func evidenceOperation(p *options, args []string) (parsedOp, error) {
	p.positionalUsage, p.maxPositional = "<scope>", 1
	validate, window := windowFlags(p)
	return p.build(args, func() error {
		if err := validate(); err != nil {
			return err
		}
		if len(p.positionals) != 1 || strings.TrimSpace(p.positionals[0]) == "" {
			return errors.New("evidence requires exactly one scope argument: goals, efficiency, or efficiency:METRIC")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		scope := strings.TrimSpace(p.positionals[0])
		ev, err := s.l0.ViewEvidence(ctx, scope, *window)
		if err != nil {
			return opResult{}, err
		}
		return opResult{data: ev, text: formatEvidence(scope, ev)}, nil
	})
}

func formatEvidence(scope string, ev domain.Evidence) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Evidence (%s): %d event(s), %d artifact(s)\n", scope, len(ev.EventIDs), len(ev.ArtifactHashes))
	for _, id := range ev.EventIDs {
		fmt.Fprintf(&b, "  event %s\n", id)
	}
	for _, hash := range ev.ArtifactHashes {
		fmt.Fprintf(&b, "  artifact %s\n", hash)
	}
	return b.String()
}
