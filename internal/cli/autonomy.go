package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

var uncertaintyClasses = []domain.UncertaintyClass{
	domain.UncertaintyDetailNaming, domain.UncertaintyDetailParameter,
	domain.UncertaintyDirectionScope, domain.UncertaintyDirectionIntent,
}

// activeAutonomy reads the autonomy slice of the active policy_pack and its version label.
func activeAutonomy(ctx context.Context, s *operator) (string, domain.AutonomyPolicy, error) {
	label, payload, err := activePolicy(ctx, s)
	return label, payload.Autonomy, err
}

func activePolicy(ctx context.Context, s *operator) (string, domain.PolicyPackPayload, error) {
	var payload domain.PolicyPackPayload
	view, err := s.l0.EvolutionView(ctx)
	if err != nil {
		return "", payload, err
	}
	if view.ActivePolicy == nil {
		return "", payload, errors.New("there is no active policy_pack")
	}
	err = json.Unmarshal([]byte(view.ActivePolicy.PayloadJSON), &payload)
	return view.ActivePolicy.Label, payload, err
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
	wait := "without end"
	if a.OtherVendorWaitMinutes >= 0 {
		wait = fmt.Sprintf("%d min", cmp.Or(a.OtherVendorWaitMinutes, int(dispatch.QuotaWaitWindow/time.Minute)))
	}
	fmt.Fprintf(&b, "  a review waits for another vendor: %s\n", wait)
	learned := "off (recording only)"
	if a.LearnedRoutingEnabled() {
		learned = "on"
	}
	fmt.Fprintf(&b, "  learned routing: %s\n", learned)
	return b.String()
}

func onOff(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true":
		return true, nil
	case "off", "false":
		return false, nil
	default:
		return false, errors.New("value must be on or off")
	}
}

func vendorWait(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < -1 {
		return 0, errors.New("value must be a number of minutes, 0 for the default or -1 for no end")
	}
	return n, nil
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
	wait := optional(p, "other-vendor-wait", "minutes a review waits for a vendor other than the author's (0 for the default, -1 without end)", vendorWait)
	learned := optional(p, "learned-routing", "publish and use learned routing (on or off)", onOff)
	var next domain.AutonomyPolicy
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		_, current, err := activeAutonomy(ctx, s)
		if err != nil {
			return opResult{}, err
		}
		next = current
		next.LearnedRouting = nil
		set := map[string]bool{}
		p.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if !(set["accept"] || set["max-irreversible"] || set["window-hours"] || set["tolerance"] || *wait != nil || *learned != nil) {
			return opResult{}, errors.New("autonomy set requires at least one of --accept, --max-irreversible, --window-hours, --tolerance, --other-vendor-wait, --learned-routing")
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
		if *wait != nil {
			next.OtherVendorWaitMinutes = **wait
		}
		if *learned != nil {
			v := **learned
			next.LearnedRouting = &v
		}
		gv, err := s.l0.SetAutonomy(ctx, s.actor, next)
		if err != nil {
			return opResult{}, err
		}
		stored := next
		var payload domain.PolicyPackPayload
		if gv.PayloadJSON != "" && json.Unmarshal([]byte(gv.PayloadJSON), &payload) == nil {
			stored = payload.Autonomy
		}
		return summary(gv, "%s", strings.TrimSuffix(formatAutonomy(gv.Label, stored), "\n")), nil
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
