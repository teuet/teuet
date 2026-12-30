package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// settingOperation parses `teuet order`, `limit` and `first` (SPEC §7.3).
func settingOperation(p *options, args []string) (parsedOp, error) {
	name := strings.TrimPrefix(p.Name(), "teuet ")
	p.positionalUsage, p.maxPositional = "<item>", 1
	after, at := &[]domain.ID{}, new(string)
	switch name {
	case "order":
		after = repeated(p, "after", "prerequisite ID. Wait for landing on all targets or confirmation. For start, prior confirmation counts after reopening. For merge, cancelled items and items without a merge never block. Repeat to replace the order, or pass none to clear", nonempty[domain.ID])
		at = p.String("at", "start", "what waits: start, or merge to write, review and check meanwhile")
	case "limit":
		p.positionalUsage, p.maxPositional = "<key result, runtime or node/ID> <n>|none", 2
	}
	reason := p.String("reason", "", "why, kept with who and when")
	pin := p.Bool("pin", false, "keep the coordinator and other supervisors from changing it")
	var most *int
	return p.build(args, func() error {
		if len(p.positionals) != p.maxPositional {
			return errors.New("usage: teuet " + name + " " + p.positionalUsage)
		}
		if name == "limit" && p.positionals[1] != "none" {
			n, err := integer(p.positionals[1])
			if err != nil || n < 0 {
				return errors.New("the limit is a number from 0, or none")
			}
			most = &n
		}
		if name != "order" {
			return nil
		}
		if len(*after) == 0 || (*at != "start" && *at != "merge") {
			return errors.New("order requires --after, and --at takes start or merge")
		}
		if slices.Contains(*after, "none") {
			if len(*after) > 1 {
				return errors.New("--after none must be used alone")
			}
			*after = nil
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		target, set := domain.ID(p.positionals[0]), domain.Setting{Reason: *reason, Pin: *pin}
		if name == "limit" {
			if id, node := strings.CutPrefix(string(target), "node/"); node {
				resolved, err := resolveID(ctx, s, domain.EntityNode, domain.ID(id))
				if err != nil {
					return opResult{}, err
				}
				target = "node/" + resolved
			} else if kr, err := resolveID(ctx, s, domain.EntityKeyResult, target); err == nil {
				target = kr // otherwise a runtime, or L0 refuses the name
			}
			if err := s.l0.SetRunLimit(ctx, s.actor, target, most, set); err != nil {
				return opResult{}, err
			}
			return summary(success{true}, "limit of %s set to %s", p.positionals[0], p.positionals[1]), nil
		}
		id, err := resolveID(ctx, s, domain.EntityDossier, target)
		if err != nil {
			return opResult{}, err
		}
		if name == "first" {
			d, err := s.l0.SetFirst(ctx, s.actor, id, set)
			return summary(d, "%s comes first in its rank", shortID(id)), notFound(domain.EntityDossier, id, err)
		}
		firsts, err := resolveIDs(ctx, s, domain.EntityDossier, *after)
		if err != nil {
			return opResult{}, err
		}
		d, err := s.l0.Dossier(ctx, id)
		if err != nil {
			return opResult{}, notFound(domain.EntityDossier, id, err)
		}
		result, err := s.l0.SetDependencies(ctx, s.actor, id, d.Rev, domain.Order{After: firsts, AtMerge: *at == "merge", Setting: set})
		if err != nil {
			return opResult{}, notFound(domain.EntityDossier, id, err)
		}
		var waiting []domain.ID
		var released []string
		for _, upstream := range domain.OrderedIDs(firsts) {
			if reason := result.Released[upstream]; reason != "" {
				released = append(released, fmt.Sprintf("%s (%s)", shortID(upstream), reason))
			} else {
				waiting = append(waiting, upstream)
			}
		}
		var answer string
		switch {
		case len(firsts) == 0:
			answer = fmt.Sprintf("%s waits for no other item", shortID(id))
		case len(waiting) == 0:
			answer = fmt.Sprintf("%s: the order holds nothing", shortID(id))
		default:
			answer = fmt.Sprintf("%s: its %s waits for %s", shortID(id), *at, formatShortIDs(waiting))
		}
		if len(released) > 0 {
			answer += ". No wait for " + strings.Join(released, ", ")
		}
		return summary(result, "%s", answer), nil
	})
}

// l2Operation parses `teuet l2 off|on` (SPEC §4.2).
func l2Operation(p *options, args []string) (parsedOp, error) {
	p.positionalUsage, p.maxPositional = "off|on <objective, key result or item>", 2
	reason := p.String("reason", "", "why, kept with who and when")
	return p.build(args, func() error {
		if len(p.positionals) != 2 || p.positionals[0] != "off" && p.positionals[0] != "on" {
			return errors.New("usage: teuet l2 " + p.positionalUsage)
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		scope := domain.ID(p.positionals[1])
		for _, kind := range []domain.EntityKind{domain.EntityDossier, domain.EntityKeyResult, domain.EntityObjective} {
			id, err := resolveID(ctx, s, kind, scope)
			if err != nil {
				return opResult{}, err
			}
			if id != scope {
				scope = id
				break
			}
		}
		if err := s.l0.SwitchL2(ctx, s.actor, scope, p.positionals[0] == "on", domain.Setting{Reason: *reason}); err != nil {
			return opResult{}, err
		}
		return summary(success{true}, "L2 is %s for %s", p.positionals[0], p.positionals[1]), nil
	})
}

// awaitOperation parses `teuet await <item>` (SPEC §7.4).
func awaitOperation(p *options, args []string) (parsedOp, error) {
	p.positionalUsage, p.maxPositional = "<item>", 1
	return p.build(args, func() error {
		if len(p.positionals) != 1 {
			return errors.New("usage: teuet await <item>")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		id, err := resolveID(ctx, s, domain.EntityDossier, domain.ID(p.positionals[0]))
		if err != nil {
			return opResult{}, err
		}
		d, err := s.l0.AwaitDossier(ctx, s.actor, id)
		return summary(d, "awaiting %s", shortID(id)), notFound(domain.EntityDossier, id, err)
	})
}
