package kernel

import (
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func (c command) tokenWaste() (metrics.TokenWaste, error) {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return metrics.TokenWaste{}, err
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	return metrics.NewTokenWaste(dossiers, runs, c.at), err
}

// sweepTokenWaste opens and closes the token_waste alerts. An open alert keeps its first text
// and lists the current items; `teuet l3 wait` ignores that update.
func (c command) sweepTokenWaste() error {
	waste, err := c.tokenWaste()
	if err != nil {
		return err
	}
	existing, err := c.tx.Alerts(c.ctx, nil)
	if err != nil {
		return err
	}
	since, err := c.closedItemsRuleStart()
	if err != nil {
		return err
	}
	usage, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}})
	if err != nil {
		return err
	}
	alerts := append(waste.Alerts(since), waste.SupervisorAlerts(usage)...)
	for _, current := range existing {
		i := slices.IndexFunc(alerts, func(a domain.Alert) bool {
			return a.Kind == current.Kind && a.RootCauseKey == current.RootCauseKey
		})
		switch {
		case i < 0:
		case current.State == domain.AlertOpen:
			alerts[i].Message = current.Message
		case strings.HasPrefix(current.RootCauseKey, metrics.SupervisorTokensRoot):
			alerts = slices.Delete(alerts, i, i+1) // an item gets this alert once
		}
	}
	return audit.ReconcileAlerts(c.ctx, c.tx, c.s.ids, domain.AlertTokenWaste, alerts, c.at)
}

// closedItemsRuleStart returns when the token_waste rule for closed items took effect. The first
// sweep records it, so an upgrade opens nothing about items that closed before.
func (c command) closedItemsRuleStart() (time.Time, error) {
	started, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDetectorStarted}})
	if err != nil {
		return time.Time{}, err
	}
	if len(started) > 0 {
		return started[0].At, nil
	}
	return c.at, c.tx.AppendEvent(c.ctx, c.event(domain.EventDetectorStarted, domain.EntityAlert, "token_waste:closed_items", nil))
}
