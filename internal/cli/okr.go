package cli

import (
	"context"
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
	switch {
	case verb == "edit":
		title := p.text("title", "new title")
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, error) {
			if kind == domain.EntityObjective {
				return "title updated", s.l0.EditObjective(ctx, s.actor, id, *title)
			}
			return "title updated", s.l0.EditKeyResult(ctx, s.actor, id, *title)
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
			krID, err := resolveID(ctx, s, domain.EntityKeyResult, domain.ID(*kr))
			if err != nil {
				return "", err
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
