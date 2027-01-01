package kernel

import (
	"context"
	"errors"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ItemView adds the caller's controls to the item history, from the same snapshot.
type ItemView struct {
	domain.DossierView
	AllowedActions []string    `json:"allowed_actions,omitempty"`
	AnswerableAsks []domain.ID `json:"answerable_asks,omitempty"`
}

func (item *ItemView) setActions(ctx context.Context, r store.Reader, actor domain.Principal, view domain.DossierView) error {
	c := command{ctx: ctx, actor: actor, at: view.AsOf}
	lease, err := c.plannerLease(r, false)
	if errors.Is(err, ErrStaleEpoch) || errors.Is(err, ErrForbidden) {
		return nil
	}
	if err != nil {
		return err
	}
	c.planner = lease
	a := itemAuthority{ctx, r, actor, c.bySupervisor()}
	for _, ask := range view.Asks {
		if len(ask.Options) == 0 || (ask.State != domain.AskOpen && ask.State != domain.AskTimedOut) {
			continue
		}
		if err := a.requireHumanAnswerer(ask, lease != nil); errors.Is(err, ErrForbidden) {
			continue
		} else if err != nil {
			return err
		}
		item.AnswerableAsks = append(item.AnswerableAsks, ask.ID)
	}

	if lease == nil {
		_, err = c.plannerLease(r, true)
		if errors.Is(err, ErrStaleEpoch) || errors.Is(err, ErrForbidden) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	item.AllowedActions = []string{string(domain.SteerInfo)}
	d := view.Dossier
	if domain.TerminalState(d.State) {
		return nil
	}
	change, err := a.mayChangeItem(d.Owner, d.ID)
	if err != nil {
		return err
	}
	delivered := d.State == domain.DossierDelivered && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev
	if delivered && !a.supervisor {
		if err := a.requireMayDecide(d, change); err == nil {
			item.AllowedActions = append(item.AllowedActions, string(domain.DecisionApprove), string(domain.DecisionReject))
		} else if !errors.Is(err, ErrForbidden) {
			return err
		}
	}
	if !change {
		return nil
	}
	if d.State == domain.DossierParked || delivered && len(inconclusiveProbes(d, view.ProbeResults)) > 0 {
		item.AllowedActions = append(item.AllowedActions, string(domain.SteerReactivate))
	}
	if d.State != domain.DossierParked {
		item.AllowedActions = append(item.AllowedActions, string(domain.SteerPark))
	}
	item.AllowedActions = append(item.AllowedActions, string(domain.SteerPriority), string(domain.SteerCancel))
	return nil
}
