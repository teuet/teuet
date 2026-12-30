package kernel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// recordHostedUsage records increases. seen holds the readings of the prior heartbeat; the result those of this one.
// Tokens between two of them belong to an item when the supervisor named exactly that item in between.
func (c command) recordHostedUsage(report domain.HostedL3Report, seen []domain.HostedUsageReading) ([]domain.HostedUsageReading, error) {
	if len(report.Usage) == 0 {
		return nil, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}, EntityID: &report.MemberID})
	if err != nil {
		return nil, err
	}
	latest := map[string]domain.AuditRow{}
	for _, row := range rows {
		if usage := row.Detail.HostedTokenUsage; usage != nil {
			latest[usage.Session] = row
		}
	}
	record := func(usage domain.HostedTokenUsage, item domain.ID) error {
		increase := hostedIncrease(latest[usage.Session].Detail.HostedTokenUsage, &usage)
		increase.Item = item
		ev := c.event(domain.EventHostedTokenUsage, domain.EntityMember, report.MemberID, nil)
		ev.Detail.HostedTokenUsage, ev.Detail.TokenIncrease = &usage, &increase
		latest[usage.Session] = ev
		return c.tx.AppendEvent(c.ctx, ev)
	}
	var readings []domain.HostedUsageReading
	for _, usage := range report.Usage {
		usage.Model = redact(strings.TrimSpace(usage.Model))
		if len(usage.Model) > 128 || strings.ContainsFunc(usage.Model, unicode.IsControl) {
			usage.Model = ""
		}
		if usage.Turns != nil || usage.Session == "" || len(usage.Session) > 96 ||
			strings.ContainsFunc(usage.Session, func(r rune) bool {
				return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-')
			}) ||
			!usage.TokenParts.Valid() || usage.Tokens != nil && *usage.Tokens < 0 {
			continue
		}
		var named []domain.ID
		prior := latest[usage.Session]
		old := prior.Detail.HostedTokenUsage
		first := usage.Tokens != nil && (old == nil || old.Tokens == nil)
		if usage.Tokens != nil {
			usage.Unavailable = ""
			if first && usage.StartedWhileHosted == nil {
				usage.Unavailable = "session_origin_unavailable"
			}
			reading := domain.HostedUsageReading{HostedTokenUsage: usage, At: c.at}
			if i := slices.IndexFunc(seen, func(r domain.HostedUsageReading) bool { return r.Session == usage.Session }); i >= 0 {
				last := seen[i]
				if *usage.Tokens <= *last.Tokens {
					reading.HostedTokenUsage = last.HostedTokenUsage
				} else if named, err = c.supervisedItems(report.MemberID, last.At); err != nil {
					return nil, err
				}
				if len(named) > 0 && old != nil && old.Tokens != nil && *last.Tokens > *old.Tokens {
					// What was reported before the item was named is not the item's.
					if err := record(last.HostedTokenUsage, ""); err != nil {
						return nil, err
					}
					prior = latest[usage.Session]
					old = prior.Detail.HostedTokenUsage
				}
			}
			readings = append(readings, reading)
		}
		if !first && !usage.Final && len(named) == 0 && c.at.Sub(prior.At) < time.Hour {
			continue
		}
		if usage.Tokens == nil {
			switch usage.Unavailable {
			case "transcript_unavailable", "session_registration_unavailable", "pane_process_unavailable":
			default:
				continue
			}
			if old != nil && old.Unavailable == usage.Unavailable && (!usage.Final || old.Final) {
				continue
			}
		} else if old != nil && old.Tokens != nil && *usage.Tokens <= *old.Tokens {
			continue
		}
		var item domain.ID
		if len(named) == 1 {
			item = named[0]
		}
		if err := record(usage, item); err != nil {
			return nil, err
		}
	}
	return readings, nil
}

// hostedIncrease is what usage adds to old. A reading without tokens keeps the old ones.
func hostedIncrease(old, usage *domain.HostedTokenUsage) domain.HostedTokenUsage {
	increase := domain.HostedTokenUsage{Session: usage.Session, Model: usage.Model}
	switch {
	case usage.Tokens == nil:
		if old != nil {
			usage.Tokens, usage.TokenParts = old.Tokens, old.TokenParts
			usage.Model = old.Model
		}
	case old == nil || old.Tokens == nil:
		if usage.StartedWhileHosted != nil && *usage.StartedWhileHosted {
			increase.Tokens, increase.TokenParts = usage.Tokens, usage.TokenParts
		}
	default:
		increase.Tokens = new(*usage.Tokens - *old.Tokens)
		split := usage.TokenParts
		current, previous := domain.AlignWrites(split, old.TokenParts)
		increase.Input = tokenIncrease(&current.Input, previous.Input)
		increase.CacheWrite = tokenIncrease(&current.CacheWrite, previous.CacheWrite)
		increase.CacheRead = tokenIncrease(&current.CacheRead, previous.CacheRead)
		increase.Output = tokenIncrease(&current.Output, previous.Output)
		if old.CacheWrite == nil && split.CacheWrite != nil {
			// Earlier tokens lacked the part. The next increase starts from the split.
			current.Input, current.CacheWrite = split.Input, split.CacheWrite
		}
		usage.TokenParts = current
	}
	return increase
}

// RecordItemRead notes that a supervisor read an item, which names it like a command does. The event
// belongs to the member and not to the item, so it wakes nobody.
func (s *service) RecordItemRead(ctx context.Context, actor domain.Principal, id domain.ID) error {
	err := s.update(ctx, actor, func(c command) error {
		if c.actor.Kind != domain.PrincipalL3 && (c.planner == nil || c.planner.ProofHash == "") {
			return ErrForbidden
		}
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		ev := c.event(domain.EventSupervisorReadItem, domain.EntityMember, c.actor.ID, nil)
		ev.Detail.RelatedIDs = []domain.ID{d.ID}
		return c.tx.AppendEvent(c.ctx, ev)
	})
	if errors.Is(err, ErrStaleEpoch) {
		return nil // a replaced supervisor may still read, but its reading is no ground
	}
	return err
}

// supervisedItems lists the items that the member's supervisor named since from.
func (c command) supervisedItems(member domain.ID, from time.Time) ([]domain.ID, error) {
	byMember, err := store.ByMember(c.ctx, c.tx)
	if err != nil {
		return nil, err
	}
	supervisor := domain.Principal{ID: member, Kind: domain.PrincipalL3}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Window: domain.TimeRange{From: from}})
	if err != nil {
		return nil, err
	}
	var items []domain.ID
	for _, row := range rows {
		if byMember(row.Actor) != supervisor && !(row.Detail.BySupervisor && row.Actor.ID == member) {
			continue
		}
		if row.Kind == domain.EventSupervisorReadItem {
			items = append(items, row.Detail.RelatedIDs...)
		} else if id := eventDossierID(row); id != "" {
			items = append(items, id)
		}
	}
	return domain.OrderedIDs(items), nil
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
