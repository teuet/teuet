package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

const knownHelp = `Holds only what is true now and cannot be seen from the code or repository instructions: decisions, limits, known traps.
Put how to work in rules and repository rules in the repository.

Usage:
  teuet known
  teuet known add <text> --expected-version <v> [--replaces <id> --reason <why>] [--by <member>] [--source person|supervisor] [--item <id>] [--source-msg-id <id>] [--quote <text>]
  teuet known remove <id> --expected-version <v> --reason <why>
  teuet known history
`

func parseKnownCommand(name string, p *options, args []string) (parsedOp, error) {
	switch name {
	case "known":
		return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			page, err := s.l0.KnownShow(ctx)
			return opResult{data: page, text: formatKnownPage(page)}, err
		})
	case "known history":
		return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			versions, err := s.l0.KnownHistory(ctx)
			return opResult{data: versions, text: formatKnownHistory(versions)}, err
		})
	case "known add":
		p.maxPositional = 100
		expected := optional(p, "expected-version", "required current known version (0 when empty)", strconv.Atoi)
		replaces := p.String("replaces", "", "entry ID to replace in the same write (requires --reason)")
		source := p.String("source", "", "person or supervisor")
		by := p.String("by", "", "member ID who said it (for person entries)")
		item := p.String("item", "", "supporting dossier ID (required for supervisor conclusions; a person writing their own entry needs none)")
		sourceMsg := p.String("source-msg-id", "", "verifiable source message ID (for relayed person entries)")
		quote := p.String("quote", "", "verbatim quote from the person (for relayed person entries)")
		reason := p.String("reason", "", "why an entry is replaced (required with --replaces)")
		var text string
		return p.build(args, func() error {
			if *expected == nil || **expected < 0 {
				return errors.New("--expected-version is required and must be non-negative")
			}
			if strings.TrimSpace(*replaces) != "" && strings.TrimSpace(*reason) == "" {
				return errors.New("known add --replaces requires --reason")
			}
			text = strings.TrimSpace(strings.Join(p.positionals, " "))
			if text == "" {
				return errors.New("known add requires text")
			}
			return nil
		}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			var dossierID *domain.ID
			if raw := strings.TrimSpace(*item); raw != "" {
				resolved, err := resolveID(ctx, s, domain.EntityDossier, domain.ID(raw))
				if err != nil {
					return opResult{}, err
				}
				dossierID = &resolved
			}
			var whose domain.ID
			if raw := strings.TrimSpace(*by); raw != "" {
				resolved, err := resolveID(ctx, s, domain.EntityMember, domain.ID(raw))
				if err != nil {
					return opResult{}, err
				}
				whose = resolved
			}
			page, err := s.l0.KnownMutate(ctx, s.actor, kernel.KnownMutationRequest{
				Action:          "add",
				ExpectedVersion: *expected,
				ReplacesID:      strings.TrimSpace(*replaces),
				Text:            text,
				Source:          domain.KnownSource(strings.TrimSpace(*source)),
				Whose:           whose,
				DossierID:       dossierID,
				SourceMsgID:     strings.TrimSpace(*sourceMsg),
				Quote:           strings.TrimSpace(*quote),
				Reason:          strings.TrimSpace(*reason),
			})
			return opResult{data: page, text: formatKnownPage(page)}, err
		})
	case "known remove":
		p.maxPositional = 1
		expected := optional(p, "expected-version", "required current known version", strconv.Atoi)
		reason := p.String("reason", "", "why the entry is removed (required)")
		var entryID string
		return p.build(args, func() error {
			if *expected == nil || **expected < 0 {
				return errors.New("--expected-version is required and must be non-negative")
			}
			if len(p.positionals) != 1 {
				return errors.New("known remove requires one entry id")
			}
			entryID = strings.TrimSpace(p.positionals[0])
			if strings.TrimSpace(*reason) == "" {
				return errors.New("known remove requires --reason")
			}
			return nil
		}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
			page, err := s.l0.KnownMutate(ctx, s.actor, kernel.KnownMutationRequest{
				Action:          "remove",
				ExpectedVersion: *expected,
				EntryID:         entryID,
				Reason:          strings.TrimSpace(*reason),
			})
			return opResult{data: page, text: formatKnownPage(page)}, err
		})
	default:
		return parsedOp{}, errors.New("unknown known subcommand; see teuet known --help")
	}
}

func formatKnownPage(page domain.KnownPage) string {
	if len(page.Entries) == 0 {
		return fmt.Sprintf("Space context is empty (v%d, 0/%d bytes)\n", page.Version, page.MaxBytes)
	}
	return fmt.Sprintf("%s(%d/%d bytes)\n", domain.RenderKnown(page), page.Bytes, page.MaxBytes)
}

func formatKnownHistory(versions []domain.KnownVersion) string {
	if len(versions) == 0 {
		return "No space context versions yet.\n"
	}
	var b strings.Builder
	for _, v := range versions {
		line := fmt.Sprintf("v%d %s %s: %s", v.Version, v.At.UTC().Format(time.RFC3339), v.Author.ID, v.Diff)
		if v.Reason != "" {
			line += " (reason: " + v.Reason + ")"
		}
		fmt.Fprintln(&b, line)
	}
	return b.String()
}
