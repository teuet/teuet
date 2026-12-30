package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// okrOperation handles the related OKR restructuring commands (SPEC §2.6).
func okrOperation(p *options, args []string) (parsedOp, error) {
	group, verb, _ := strings.Cut(strings.TrimPrefix(p.Name(), "teuet "), " ")
	kind := map[string]domain.EntityKind{"objective": domain.EntityObjective, "kr": domain.EntityKeyResult, "dossier": domain.EntityDossier}[group]
	rawArg := p.idArg(group, group)
	var apply func(context.Context, *operator, domain.ID) (string, domain.MessageRelay, error)
	var validateEdit func() error
	switch {
	case verb == "edit":
		title := p.String("title", "", "new title")
		fields := goalFlags(p, kind == domain.EntityKeyResult)
		validateEdit = func() error {
			patch := fields()
			if strings.TrimSpace(*title) == "" && patch.Empty() {
				return errors.New("--title is required")
			}
			return nil
		}
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, domain.MessageRelay, error) {
			msg := "title updated"
			patch := fields()
			if !patch.Empty() {
				msg = "updated"
			}
			if kind == domain.EntityObjective {
				return msg, patch.MessageRelay, s.l0.EditObjective(ctx, s.actor, id, *title, patch)
			}
			return msg, patch.MessageRelay, s.l0.EditKeyResult(ctx, s.actor, id, *title, patch)
		}
	case verb == "close" || verb == "reopen":
		closed := verb == "close"
		relay, reason := relayFlags(p), new(string)
		if kind == domain.EntityKeyResult {
			reason = p.String("reason", "", "why; a supervisor says how the target was met unless the due date has passed")
		}
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, domain.MessageRelay, error) {
			r, done := relay(), verb+"d"
			if kind == domain.EntityObjective {
				return done, r, s.l0.SetObjectiveClosed(ctx, s.actor, id, closed, r)
			}
			if closed && !r.Any() && s.actor.Kind == domain.PrincipalL3 {
				done += "; the person opens it again with teuet kr reopen " + shortID(id)
			}
			return done, r, s.l0.SetKeyResultClosed(ctx, s.actor, id, closed, *reason, r)
		}
	case kind == domain.EntityKeyResult:
		objective := p.text("objective", "target Objective ID or handle")
		relay := relayFlags(p)
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, domain.MessageRelay, error) {
			objID, err := resolveID(ctx, s, domain.EntityObjective, domain.ID(*objective))
			if err != nil {
				return "", domain.MessageRelay{}, err
			}
			r := relay()
			return "moved", r, s.l0.MoveKeyResult(ctx, s.actor, id, objID, r)
		}
	default:
		kr := p.text("kr", "target Key Result ID or handle")
		baseRev := optional(p, "base-rev", "current dossier revision (default: the revision read now)", revision)
		apply = func(ctx context.Context, s *operator, id domain.ID) (string, domain.MessageRelay, error) {
			var krID domain.ID
			if *kr != "none" {
				var err error
				krID, err = resolveID(ctx, s, domain.EntityKeyResult, domain.ID(*kr))
				if err != nil {
					return "", domain.MessageRelay{}, err
				}
			}
			before, err := s.l0.Dossier(ctx, id)
			if err != nil {
				return "", domain.MessageRelay{}, err
			}
			rev := before.Rev
			if *baseRev != nil {
				rev = **baseRev
			}
			moved, err := s.l0.MoveDossier(ctx, s.actor, id, rev, krID)
			if err != nil {
				return "", domain.MessageRelay{}, err
			}
			return "moved " + before.Handle.Handle + " -> " + moved.Handle.Handle, domain.MessageRelay{}, nil
		}
	}
	var raw domain.ID
	return p.build(args, func() (err error) {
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
		var eventID domain.ID
		msg, relay, err := apply(domain.CaptureEventID(ctx, &eventID), s, id)
		if err != nil {
			if kind != domain.EntityDossier {
				err = goalRefused(err, s, relay)
			}
			return opResult{}, err
		}
		res := summary(success{true}, "%s %s: %s", group, shortID(id), msg)
		return withRelayedGoalLine(res, relay, eventID), nil
	})
}

func clearable[T ~string](raw string) (T, error) {
	if raw == "none" {
		return "", nil
	}
	return nonempty[T](raw)
}

func relayFlags(p *options) func() domain.MessageRelay {
	onBehalfOf := optional(p, "on-behalf-of", "member ID the supervisor is acting for", nonempty[domain.ID])
	sourceMsgID := p.String("source-msg-id", "", "verified ID of the person's message")
	quote := p.String("quote", "", "quoted words from the person's message")
	return func() domain.MessageRelay {
		var r domain.MessageRelay
		if *onBehalfOf != nil {
			r.OnBehalfOf = **onBehalfOf
		}
		r.SourceMsgID = strings.TrimSpace(*sourceMsgID)
		r.Quote = strings.TrimSpace(*quote)
		return r
	}
}

func goalFlags(p *options, kr bool) func() domain.GoalFields {
	relay := relayFlags(p)
	owner := optional(p, "owner", "member ID, or none", clearable[domain.ID])
	starts := optional(p, "starts", "calendar date (YYYY-MM-DD) the work starts, or none", clearable[string])
	expectedHelp := "what is expected by when, as YYYY-MM-DD=value,... with rising dates and rising whole numbers (at most 12 points), or none"
	if kr {
		expectedHelp = "what is expected by when, as YYYY-MM-DD=value,... with rising dates and values that all rise or all fall (at most 12 points), or none"
	}
	expected := optional(p, "expected", expectedHelp, expectedPoints)
	due := optional(p, "due", "calendar date (YYYY-MM-DD), or none", clearable[string])
	reason := p.String("reason", "", "reason for changing or clearing an owner, a date or the expected values")
	target, current, recheck := new(*string), new(*string), new(*string)
	if kr {
		target = optional(p, "target", "target value, or none", clearable[string])
		current = optional(p, "current", "current value, or none", clearable[string])
		recheck = optional(p, "recheck", "percent of closing items checked again (0-100), or none for the weekly draw", clearable[string])
	}
	return func() domain.GoalFields {
		return domain.GoalFields{
			MessageRelay: relay(),
			Owner:        *owner,
			StartsOn:     *starts,
			DueOn:        *due,
			Expected:     *expected,
			TargetValue:  *target,
			CurrentValue: *current,
			Recheck:      *recheck,
			Reason:       *reason,
		}
	}
}

func expectedPoints(raw string) ([]domain.ExpectedPoint, error) {
	points := []domain.ExpectedPoint{}
	if raw == "none" {
		return points, nil
	}
	for part := range strings.SplitSeq(raw, ",") {
		on, text, _ := strings.Cut(strings.TrimSpace(part), "=")
		value, err := strconv.ParseFloat(text, 64)
		if on == "" || err != nil {
			return nil, fmt.Errorf("%q: want YYYY-MM-DD=value", part)
		}
		points = append(points, domain.ExpectedPoint{On: on, Value: value})
	}
	return points, nil
}

func goalRefused(err error, s *operator, relay domain.MessageRelay) error {
	if err == nil || (!relay.Any() && s.actor.Kind != domain.PrincipalL3) || !errors.Is(err, kernel.ErrForbidden) {
		return err
	}
	return fmt.Errorf("%w; run the same command as a person without --on-behalf-of, --source-msg-id and --quote", err)
}

func withRelayedGoalLine(res opResult, relay domain.MessageRelay, eventID domain.ID) opResult {
	if !relay.Any() || eventID == "" {
		return res
	}
	tell := fmt.Sprintf("Tell %s: %s (quote: %q). To take it back: teuet okr revert %s",
		relay.OnBehalfOf, res.text, relay.Quote, eventID)
	res.text += "\n" + tell
	switch v := res.data.(type) {
	case domain.Objective:
		res.data = struct {
			domain.Objective
			EventID domain.ID `json:"event_id"`
			Tell    string    `json:"tell"`
		}{Objective: v, EventID: eventID, Tell: tell}
	case domain.KeyResult:
		res.data = struct {
			domain.KeyResult
			EventID domain.ID `json:"event_id"`
			Tell    string    `json:"tell"`
		}{KeyResult: v, EventID: eventID, Tell: tell}
	default:
		res.data = struct {
			OK      bool      `json:"ok"`
			EventID domain.ID `json:"event_id"`
			Tell    string    `json:"tell"`
		}{OK: true, EventID: eventID, Tell: tell}
	}
	return res
}
