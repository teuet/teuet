package kernel

import (
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (c command) recordHostedUsage(report domain.HostedL3Report) error {
	if len(report.Usage) == 0 {
		return nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}, EntityID: &report.MemberID})
	if err != nil {
		return err
	}
	latest := map[string]domain.AuditRow{}
	for _, row := range rows {
		if usage := row.Detail.HostedTokenUsage; usage != nil {
			latest[usage.Session] = row
		}
	}
	for _, usage := range report.Usage {
		if usage.Turns != nil || usage.Session == "" || len(usage.Session) > 96 ||
			strings.ContainsFunc(usage.Session, func(r rune) bool {
				return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-')
			}) ||
			!usage.TokenParts.Valid() || usage.Tokens != nil && *usage.Tokens < 0 {
			continue
		}
		prior := latest[usage.Session]
		if !usage.Final && c.at.Sub(prior.At) < time.Hour {
			continue
		}
		if usage.Tokens != nil {
			usage.Unavailable = ""
		}
		old := prior.Detail.HostedTokenUsage
		increase := domain.HostedTokenUsage{Session: usage.Session}
		if usage.Tokens == nil {
			switch usage.Unavailable {
			case "transcript_unavailable", "session_registration_unavailable", "pane_process_unavailable":
			default:
				continue
			}
			if old != nil {
				if old.Unavailable == usage.Unavailable && (!usage.Final || old.Final) {
					continue
				}
				usage.Tokens, usage.TokenParts = old.Tokens, old.TokenParts
			}
		} else if old == nil || old.Tokens == nil {
			increase.Tokens, increase.TokenParts = usage.Tokens, usage.TokenParts
		} else {
			if *usage.Tokens <= *old.Tokens {
				continue
			}
			increase.Tokens = new(*usage.Tokens - *old.Tokens)
			increase.Input = tokenIncrease(&usage.Input, old.Input)
			increase.CacheRead = tokenIncrease(&usage.CacheRead, old.CacheRead)
			increase.Output = tokenIncrease(&usage.Output, old.Output)
		}
		ev := c.event(domain.EventHostedTokenUsage, domain.EntityMember, report.MemberID, nil)
		ev.Detail.HostedTokenUsage, ev.Detail.TokenIncrease = &usage, &increase
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return err
		}
		latest[usage.Session] = ev
	}
	return nil
}

func tokenIncrease(current **int64, previous *int64) *int64 {
	if previous == nil {
		// Earlier tokens lacked this measurement. Establish the new baseline.
		return nil
	}
	if *current == nil || **current < *previous {
		*current = previous
		return nil
	}
	return new(**current - *previous)
}
