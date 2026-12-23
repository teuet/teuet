package cli

import (
	"context"
	"errors"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// parseOKROperator handles the OKR restructuring commands (SPEC §2.6): objective and kr
// edit/close/reopen, kr move, and dossier move. ok is false for any other command.
func parseOKROperator(name string, p *options, args []string) (parsed parsedOp, ok bool, err error) {
	group, verb, _ := strings.Cut(name, " ")
	kind := map[string]domain.EntityKind{"objective": domain.EntityObjective, "kr": domain.EntityKeyResult, "dossier": domain.EntityDossier}[group]
	if kind == "" || !map[string]bool{"edit": group != "dossier", "close": group != "dossier", "reopen": group != "dossier",
		"move": group != "objective"}[verb] {
		return parsedOp{}, false, nil
	}
	rawArg := p.idArg(group, group)
	var apply func(context.Context, *operator, domain.ID) (string, error)
	var validateEdit func() error
	switch {
	case verb == "edit":
		title := p.String("title", "", "new title")
		fields := goalFlags(p, kind == domain.EntityKeyResult)
		validateEdit = func() error {
			patch := fields()
			if strings.TrimSpace(*title) == "" && patch.Owner == nil && patch.DueOn == nil && patch.TargetValue == nil && patch.CurrentValue == nil {
				return errors.New("--title is required")
			}
			return nil
		}
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, error) {
			msg := "title updated"
			patch := fields()
			if patch.Owner != nil || patch.DueOn != nil || patch.TargetValue != nil || patch.CurrentValue != nil {
				msg = "updated"
			}
			if kind == domain.EntityObjective {
				return msg, s.l0.EditObjective(ctx, s.actor, id, *title, patch)
			}
			return msg, s.l0.EditKeyResult(ctx, s.actor, id, *title, patch)
		}
	case verb == "close" || verb == "reopen":
		closed := verb == "close"
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, error) {
			if kind == domain.EntityObjective {
				return verb + "d", s.l0.SetObjectiveClosed(ctx, s.actor, id, closed)
			}
			return verb + "d", s.l0.SetKeyResultClosed(ctx, s.actor, id, closed)
		}
	case kind == domain.EntityKeyResult:
		objective := p.text("objective", "target Objective ID or handle")
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, error) {
			objID, err := resolveID(ctx, s, domain.EntityObjective, domain.ID(*objective))
			if err != nil {
				return "", err
			}
			return "moved", s.l0.MoveKeyResult(ctx, s.actor, id, objID)
		}
	default:
		kr := p.text("kr", "target Key Result ID or handle")
		baseRev := optional(p, "base-rev", "current dossier revision (default: the revision read now)", revision)
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, error) {
			var krID domain.ID
			if *kr != "none" {
				var err error
				krID, err = resolveID(ctx, s, domain.EntityKeyResult, domain.ID(*kr))
				if err != nil {
					return "", err
				}
			}
			before, err := s.l0.Dossier(ctx, id)
			if err != nil {
				return "", err
			}
			rev := before.Rev
			if *baseRev != nil {
				rev = **baseRev
			}
			moved, err := s.l0.MoveDossier(ctx, s.actor, id, rev, krID)
			if err != nil {
				return "", err
			}
			return "moved " + before.Handle.Handle + " -> " + moved.Handle.Handle, nil
		}
	}
	var raw domain.ID
	parsed, err = p.build(args, func() (err error) {
		if validateEdit != nil {
			if err := validateEdit(); err != nil {
				return err
			}
		}
		raw, err = resolveIDArg(group, group, *rawArg, p.positionals)
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		id, err := resolveID(ctx, s, kind, raw)
		if err != nil {
			return opResult{}, err
		}
		msg, err := apply(ctx, s, id)
		if err != nil {
			return opResult{}, err
		}
		return summary(success{true}, "%s %s: %s", group, shortID(id), msg), nil
	})
	return parsed, true, err
}

func clearable[T ~string](raw string) (T, error) {
	if raw == "none" {
		return "", nil
	}
	return nonempty[T](raw)
}

func goalFlags(p *options, kr bool) func() domain.GoalFields {
	owner := optional(p, "owner", "member ID, or none", clearable[domain.ID])
	due := optional(p, "due", "calendar date (YYYY-MM-DD), or none", clearable[string])
	reason := p.String("reason", "", "reason for changing or clearing an owner or date")
	target, current := new(*string), new(*string)
	if kr {
		target = optional(p, "target", "target value, or none", clearable[string])
		current = optional(p, "current", "current value, or none", clearable[string])
	}
	return func() domain.GoalFields {
		return domain.GoalFields{Owner: *owner, DueOn: *due, TargetValue: *target, CurrentValue: *current, Reason: *reason}
	}
}
