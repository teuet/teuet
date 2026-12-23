package kernel

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// MineView projects the operator's personal dossier lens (K4): "awaiting you" is every dossier named by an open Ask
// addressed to the owner plus owned delivered dossiers waiting on a human, most urgent first; "your active" is every
// owned running or delivered dossier, delivered first, then most recent.
func (s *service) MineView(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.MineView, error) {
	if !authenticated(actor) {
		return domain.MineView{}, ErrForbidden
	}
	if owner == "" {
		owner = actor.ID
	}
	at := utc(s.clock.Now())
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.MineView, error) {
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return domain.MineView{}, err
		}
		asks, err := r.Asks(ctx, nil)
		if err != nil {
			return domain.MineView{}, err
		}
		if err := routeAsks(ctx, r, asks, at); err != nil {
			return domain.MineView{}, err
		}
		return buildMineView(dossiers, asks, owner, at), nil
	})
}

func buildMineView(dossiers []domain.Dossier, asks []domain.Ask, owner domain.ID, at time.Time) domain.MineView {
	view := domain.MineView{ContractVersion: domain.ReadContractVersion, AsOf: at, Owner: owner, AwaitingYou: []domain.MineRow{}, YourActive: []domain.MineRow{}, RecentlyDelivered: []domain.MineRow{}}
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		byID[d.ID] = d
	}
	row := func(d domain.Dossier) domain.MineRow {
		return domain.MineRow{DossierID: d.ID, Handle: d.Handle.Handle, Alias: d.Alias, Goal: d.Intent.Goal, Title: d.DisplayTitle(), State: d.State, WaitingOn: d.WaitingOn, Since: d.LastEventAt}
	}
	listed := map[domain.ID]bool{}
	slices.SortFunc(asks, func(a, b domain.Ask) int { return cmp.Or(a.Deadline.Compare(b.Deadline), cmp.Compare(a.ID, b.ID)) })
	for _, a := range asks {
		if a.Addressee != owner || a.State != domain.AskOpen || a.SupervisorSince != nil {
			continue
		}
		for _, id := range a.DossierIDs {
			d, ok := byID[id]
			if !ok || listed[id] || terminal(d.State) {
				continue
			}
			listed[id] = true
			ask, deadline := a.ID, a.Deadline
			m := row(d)
			m.AskID, m.Deadline, m.Since = &ask, &deadline, a.OpenedAt
			view.AwaitingYou = append(view.AwaitingYou, m)
		}
	}
	for _, d := range dossiers {
		if d.Owner != owner || listed[d.ID] {
			continue
		}
		if a := blockingAsk(asks, d.ID); a != nil && a.SupervisorSince != nil {
			continue
		}
		if d.State == domain.DossierDelivered && d.WaitingOn == domain.WaitHuman {
			view.AwaitingYou = append(view.AwaitingYou, row(d))
		}
	}
	// Asks are already deadline-ordered and lead; the remaining pending verdicts follow oldest first.
	n := len(view.AwaitingYou)
	for n > 0 && view.AwaitingYou[n-1].Deadline == nil {
		n--
	}
	slices.SortFunc(view.AwaitingYou[n:], func(a, b domain.MineRow) int {
		return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.DossierID, b.DossierID))
	})
	for _, d := range dossiers {
		if d.Owner == owner && (d.State == domain.DossierRunning || d.State == domain.DossierDelivered) {
			view.YourActive = append(view.YourActive, row(d))
		}
	}
	slices.SortFunc(view.YourActive, func(a, b domain.MineRow) int {
		return cmp.Or(-cmp.Compare(rankDelivered(a.State), rankDelivered(b.State)), b.Since.Compare(a.Since), cmp.Compare(a.DossierID, b.DossierID))
	})
	view.RecentlyDelivered = recentlyDelivered(dossiers, at)
	return view
}

const (
	recentWindow = 72 * time.Hour
	recentCap    = 15
)

// recentlyDelivered lists fleet-wide dossiers delivered or confirmed within the window, newest first, capped.
func recentlyDelivered(dossiers []domain.Dossier, at time.Time) []domain.MineRow {
	rows := []domain.MineRow{}
	for _, d := range dossiers {
		var when time.Time
		switch {
		case d.State == domain.DossierConfirmed && d.ConfirmedAt != nil:
			when = *d.ConfirmedAt
		case d.State == domain.DossierDelivered && d.Delivery != nil:
			when = d.Delivery.DeliveredAt
		default:
			continue
		}
		if when.Before(at.Add(-recentWindow)) || when.After(at) {
			continue
		}
		rows = append(rows, domain.MineRow{DossierID: d.ID, Handle: d.Handle.Handle, Alias: d.Alias, Goal: d.Intent.Goal, Title: d.DisplayTitle(), State: d.State, WaitingOn: d.WaitingOn, Since: when, Owner: d.Owner})
	}
	slices.SortFunc(rows, func(a, b domain.MineRow) int {
		return cmp.Or(b.Since.Compare(a.Since), cmp.Compare(a.DossierID, b.DossierID))
	})
	return rows[:min(len(rows), recentCap)]
}

func rankDelivered(s domain.DossierState) int {
	if s == domain.DossierDelivered {
		return 1
	}
	return 0
}

func terminal(s domain.DossierState) bool {
	return s == domain.DossierConfirmed || s == domain.DossierCancelled
}
