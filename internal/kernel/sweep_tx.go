package kernel

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var errSweepSnapshotChanged = errors.New("ledger changed while preparing sweep")

// Some budget and audit rules use lifetime run history. Read it before
// reserving the writer, then reconcile changes from the audit tail before using it.
func readSweepRuns(ctx context.Context, db store.Store) (int64, []domain.Run, error) {
	var cursor int64
	var runs []domain.Run
	err := db.View(ctx, func(r store.Reader) error {
		var err error
		if cursor, err = r.LatestAuditPosition(ctx); err != nil {
			return err
		}
		runs, err = r.Runs(ctx, nil)
		return err
	})
	return cursor, runs, err
}

func newSweepTx(ctx context.Context, tx store.Tx, cursor int64, runs []domain.Run) (*sweepTx, error) {
	events, err := tx.Audit(ctx, store.AuditFilter{AfterPosition: cursor})
	if err != nil {
		return nil, err
	}
	changed := make(map[domain.ID]struct{})
	pruned := make(map[domain.ID]bool)
	for _, event := range events {
		if event.EntityKind == domain.EntityRun {
			changed[event.EntityID] = struct{}{}
		}
		if event.EntityKind == domain.EntityDossier && event.Kind == domain.EventOKRPruned {
			pruned[event.EntityID] = true
		}
	}
	// Heartbeats update leases without recording an outbox event.
	active, err := tx.ActiveRuns(ctx)
	if err != nil {
		return nil, err
	}
	runs = slices.DeleteFunc(runs, func(run domain.Run) bool {
		_, touched := changed[run.ID]
		return run.EndedAt == nil || touched || run.DossierID != nil && pruned[*run.DossierID]
	})
	for _, run := range active {
		delete(changed, run.ID)
	}
	for _, id := range slices.Sorted(maps.Keys(changed)) {
		run, err := tx.Run(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue // A later prune in the same tail can remove the run.
		}
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	runs = append(runs, active...)
	slices.SortFunc(runs, func(a, b domain.Run) int { return cmp.Compare(a.ID, b.ID) })
	return &sweepTx{Tx: tx, runs: sweepRows[domain.Run]{rows: runs, dirty: make(map[domain.ID]struct{})}}, nil
}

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
	return tx.runs.read(ctx, nil, tx.Tx.Run, func(r domain.Run, id domain.ID) int { return cmp.Compare(r.ID, id) })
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
