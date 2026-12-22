package kernel

import (
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func scorecardRun(id, dossierID domain.ID, runtime, model, effort string, outcome domain.RunOutcome, started time.Time) domain.Run {
	m := model
	ended := started.Add(time.Minute)
	measured := domain.BasisMeasured
	cost := 1.5
	return domain.Run{
		ID: id, DossierID: &dossierID, Role: domain.RunWorker, Runtime: runtime, Model: &m, Effort: effort,
		StartedAt: started, EndedAt: &ended, Outcome: &outcome, CostBasis: &measured, Cost: &cost,
	}
}
