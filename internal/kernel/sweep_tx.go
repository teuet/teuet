package kernel

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// sweepTx shares the full-list reads across maintenance steps. The sweep can
// insert or update rows and touch item activity. Its other queries still use
// the transaction directly, including indexed lookups by item, run or state.
// Planning commands handle moves, handle renumbering and deletion separately.
type sweepTx struct {
	store.Tx
	dossiers sweepRows[domain.Dossier]
	runs     sweepRows[domain.Run]
	budget   *dispatch.BudgetFacts
	budgetAt time.Time
}

func (tx *sweepTx) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	return tx.dossiers.read(ctx, tx.Tx.Dossiers, tx.Tx.Dossier, compareDossierID)
}

func (tx *sweepTx) Runs(ctx context.Context, dossier *domain.ID) ([]domain.Run, error) {
	if dossier != nil {
		return tx.Tx.Runs(ctx, dossier)
	}
	return tx.runs.read(ctx, func(ctx context.Context) ([]domain.Run, error) {
		return tx.Tx.Runs(ctx, nil)
	}, tx.Tx.Run, func(r domain.Run, id domain.ID) int { return cmp.Compare(r.ID, id) })
}

func (tx *sweepTx) InsertDossier(ctx context.Context, d domain.Dossier, event domain.AuditRow) error {
	tx.budget = nil
	return tx.dossiers.changed(d.ID, tx.Tx.InsertDossier(ctx, d, event))
}

func (tx *sweepTx) UpdateDossier(ctx context.Context, base domain.Revision, d domain.Dossier, event domain.AuditRow) error {
	if tx.budget != nil {
		i, found := slices.BinarySearchFunc(tx.dossiers.rows, d.ID, compareDossierID)
		if !found || !sameOptional(tx.dossiers.rows[i].ComplexityTier, d.ComplexityTier) {
			tx.budget = nil
		}
	}
	return tx.dossiers.changed(d.ID, tx.Tx.UpdateDossier(ctx, base, d, event))
}

func compareDossierID(d domain.Dossier, id domain.ID) int { return cmp.Compare(d.ID, id) }

func (tx *sweepTx) TouchDossier(ctx context.Context, id domain.ID, event domain.AuditRow) error {
	return tx.dossiers.changed(id, tx.Tx.TouchDossier(ctx, id, event))
}

func (tx *sweepTx) InsertRun(ctx context.Context, r domain.Run, event domain.AuditRow) error {
	// A queued run can add a reservation, but has no usage or measured cost.
	if r.Tokens != nil || r.LeasedAt != nil || r.EndedAt != nil || r.Cost != nil {
		tx.budget = nil
	}
	return tx.runs.changed(r.ID, tx.Tx.InsertRun(ctx, r, event))
}

func (tx *sweepTx) UpdateRun(ctx context.Context, epoch int64, r domain.Run, event domain.AuditRow) error {
	tx.budget = nil
	return tx.runs.changed(r.ID, tx.Tx.UpdateRun(ctx, epoch, r, event))
}

// EnqueueBudget shares usage and tier medians while enqueueing. Dispatch
// reads rolling team spend separately, since each reservation changes it.
func (tx *sweepTx) EnqueueBudget(ctx context.Context, d domain.Dossier, now time.Time) (dispatch.DossierBudget, error) {
	if tx.budget == nil || !tx.budgetAt.Equal(now) {
		runs, err := tx.Runs(ctx, nil)
		if err != nil {
			return dispatch.DossierBudget{}, err
		}
		dossiers, err := tx.Dossiers(ctx)
		if err != nil {
			return dispatch.DossierBudget{}, err
		}
		facts := dispatch.NewBudgetFacts(dossiers, runs, now, "")
		tx.budget, tx.budgetAt = &facts, now
	}
	return tx.budget.Dossier(d), nil
}

type sweepRows[T any] struct {
	rows  []T
	dirty map[domain.ID]struct{}
}

func (s *sweepRows[T]) changed(id domain.ID, err error) error {
	if err == nil && s.dirty != nil {
		s.dirty[id] = struct{}{}
	}
	return err
}

func (s *sweepRows[T]) read(ctx context.Context, list func(context.Context) ([]T, error),
	one func(context.Context, domain.ID) (T, error), compareID func(T, domain.ID) int) ([]T, error) {
	if s.dirty == nil {
		rows, err := list(ctx)
		if err != nil {
			return nil, err
		}
		s.rows = rows
		s.dirty = make(map[domain.ID]struct{})
	}
	for _, id := range slices.Sorted(maps.Keys(s.dirty)) {
		row, err := one(ctx, id)
		if err != nil {
			return nil, err
		}
		// Both stores list rows in bytewise ID order.
		i, found := slices.BinarySearchFunc(s.rows, id, compareID)
		if found {
			s.rows[i] = row
		} else {
			s.rows = slices.Insert(s.rows, i, row)
		}
		delete(s.dirty, id)
	}
	// Callers may sort or filter their list in place.
	return slices.Clone(s.rows), nil
}
