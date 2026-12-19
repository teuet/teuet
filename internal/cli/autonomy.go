package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

var uncertaintyClasses = []domain.UncertaintyClass{
	domain.UncertaintyDetailNaming, domain.UncertaintyDetailParameter,
	domain.UncertaintyDirectionScope, domain.UncertaintyDirectionIntent,
}

// activeAutonomy reads the autonomy slice of the active policy_pack and its version label.
func activeAutonomy(ctx context.Context, s *operator) (string, domain.AutonomyPolicy, error) {
	view, err := s.l0.EvolutionView(ctx)
	if err != nil {
		return "", domain.AutonomyPolicy{}, err
	}
	if view.ActivePolicy == nil {
		return "", domain.AutonomyPolicy{}, errors.New("there is no active policy_pack")
	}
	var payload domain.PolicyPackPayload
	if err := json.Unmarshal([]byte(view.ActivePolicy.PayloadJSON), &payload); err != nil {
		return "", domain.AutonomyPolicy{}, err
	}
	return view.ActivePolicy.Label, payload.Autonomy, nil
}

func formatAutonomy(label string, a domain.AutonomyPolicy) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Autonomy policy (%s)\n", label)
	b.WriteString("  uncertainty classes acceptable to proceed on:")
	for _, c := range uncertaintyClasses {
		if a.Acceptable(c) {
			b.WriteString(" " + string(c))
		}
	}
	budget := a.Envelope.IrreversibleActionBudget
	fmt.Fprintf(&b, "\n  irreversible-action budget: %d per %ds\n  irreversibility tolerance: %s\n", budget.MaxActions, budget.WindowSeconds, a.Envelope.IrreversibilityTolerance)
	return b.String()
}

func autonomyShowOperation(p *options, args []string) (parsedOp, error) {
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		label, a, err := activeAutonomy(ctx, s)
		if err != nil {
			return opResult{}, err
		}
		return opResult{data: struct {
			PolicyVersion string                `json:"policy_version"`
			Autonomy      domain.AutonomyPolicy `json:"autonomy"`
		}{label, a}, text: formatAutonomy(label, a)}, nil
	})
}

// autonomySetOperation changes only the flags given, keeping the rest of the active autonomy policy.
func autonomySetOperation(p *options, args []string) (parsedOp, error) {
	accept := p.String("accept", "", "comma-separated uncertainty classes acceptable to proceed on (empty for none): "+joinClasses())
	budget := optional(p, "max-irreversible", "irreversible actions allowed per window", positiveInt64)
	window := optional(p, "window-hours", "irreversible-action budget window in hours", positiveInt64)
	tolerance := p.String("tolerance", "", "least reversible effect allowed: reversible, staged-reversible, or irreversible")
	var next domain.AutonomyPolicy
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		_, current, err := activeAutonomy(ctx, s)
		if err != nil {
			return opResult{}, err
		}
		next = current
		set := map[string]bool{}
		p.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if !(set["accept"] || set["max-irreversible"] || set["window-hours"] || set["tolerance"]) {
			return opResult{}, errors.New("autonomy set requires at least one of --accept, --max-irreversible, --window-hours, --tolerance")
		}
		if set["accept"] {
			if next.Envelope.AcceptableUncertainties, next.Taxonomy, err = parseAccept(*accept); err != nil {
				return opResult{}, err
			}
		}
		if *budget != nil {
			next.Envelope.IrreversibleActionBudget.MaxActions = int(**budget)
		}
		if *window != nil {
			next.Envelope.IrreversibleActionBudget.WindowSeconds = int(**window) * 3600
		}
		if set["tolerance"] {
			t := domain.Reversibility(*tolerance)
			if t != domain.Reversible && t != domain.StagedReversible && t != domain.Irreversible {
				return opResult{}, fmt.Errorf("--tolerance must be reversible, staged-reversible, or irreversible")
			}
			next.Envelope.IrreversibilityTolerance = t
		}
		gv, err := s.l0.SetAutonomy(ctx, s.actor, next)
		if err != nil {
			return opResult{}, err
		}
		return summary(gv, "%s", strings.TrimSuffix(formatAutonomy(gv.Label, next), "\n")), nil
	})
}

func joinClasses() string {
	names := make([]string, len(uncertaintyClasses))
	for i, c := range uncertaintyClasses {
		names[i] = string(c)
	}
	return strings.Join(names, ", ")
}

// parseAccept builds the envelope list and the full taxonomy map from one class list, so the two never disagree.
func parseAccept(raw string) ([]domain.UncertaintyClass, map[domain.UncertaintyClass]bool, error) {
	taxonomy := map[domain.UncertaintyClass]bool{}
	for _, c := range uncertaintyClasses {
		taxonomy[c] = false
	}
	var accepted []domain.UncertaintyClass
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		c := domain.UncertaintyClass(name)
		if _, ok := taxonomy[c]; !ok {
			return nil, nil, fmt.Errorf("unknown uncertainty class %q (known: %s)", name, joinClasses())
		}
		taxonomy[c] = true
		accepted = append(accepted, c)
	}
	return accepted, taxonomy, nil
}
