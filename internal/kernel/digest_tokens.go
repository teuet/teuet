package kernel

import (
	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func (c command) tokenWaste() (metrics.TokenWaste, error) {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return metrics.TokenWaste{}, err
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	return metrics.NewTokenWaste(dossiers, runs, c.at), err
}

// sweepTokenWaste opens and closes the token_waste alerts. An open alert keeps its first text,
// because each update would wake the supervisor again for the same cause.
func (c command) sweepTokenWaste() error {
	waste, err := c.tokenWaste()
	if err != nil {
		return err
	}
	open := domain.AlertOpen
	existing, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	alerts := waste.Alerts()
	for i := range alerts {
		for _, current := range existing {
			if current.Kind == alerts[i].Kind && current.RootCauseKey == alerts[i].RootCauseKey {
				alerts[i].Message, alerts[i].DossierIDs = current.Message, current.DossierIDs
			}
		}
	}
	return audit.ReconcileAlerts(c.ctx, c.tx, c.s.ids, domain.AlertTokenWaste, alerts, c.at)
}
