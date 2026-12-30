package kernel

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// readOnce is the snapshot behind one view. It keeps the history that the view has read, answers
// later reads from it and asks the ledger only for the rest.
type readOnce struct {
	store.Reader
	dossiers []domain.Dossier
	asks     []domain.Ask               // with their routing once that is known
	ids      []domain.ID                // the items whose runs and effects are held, nil when that is every item
	runs     []domain.Run               // of these items, the active ones and the recent ones
	byItem   map[domain.ID][]domain.Run // of these items, nil until they are read
	effects  []domain.SideEffect        // of these items, nil until they are read
	events   map[domain.EventKind][]*domain.AuditRow
	probes   []domain.ProbeResult // of these items, nil until they are read
	verdicts []domain.Verdict     // of these items, nil until they are read
	findings []domain.AuditFinding
}

func onceOf(r store.Reader) *readOnce {
	if once, ok := r.(*readOnce); ok {
		return once
	}
	return &readOnce{Reader: r}
}

func (r *readOnce) Dossiers(ctx context.Context) (_ []domain.Dossier, err error) {
	if r.dossiers == nil {
		r.dossiers, err = r.Reader.Dossiers(ctx)
	}
	return r.dossiers, err
}

func (r *readOnce) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	if i := slices.IndexFunc(r.dossiers, func(d domain.Dossier) bool { return d.ID == id }); i >= 0 {
		return r.dossiers[i], nil
	}
	return r.Reader.Dossier(ctx, id)
}

func (r *readOnce) PendingAsks(ctx context.Context) (_ []domain.Ask, err error) {
	if r.asks == nil {
		r.asks, err = r.Reader.PendingAsks(ctx)
	}
	return r.asks, err
}

// readRuns reads the runs of the items, those that are active and those that ended since then.
func (r *readOnce) readRuns(ctx context.Context, since time.Time) (err error) {
	if r.ids == nil {
		r.runs, err = r.Reader.Runs(ctx, nil)
	} else {
		r.runs, err = r.RunsOf(ctx, r.ids, since)
	}
	r.byItem = make(map[domain.ID][]domain.Run, len(r.ids))
	for _, id := range r.ids {
		r.byItem[id] = nil
	}
	for _, run := range r.runs {
		id := ptrID(run.DossierID)
		if _, known := r.byItem[id]; id != "" && (known || r.ids == nil) {
			r.byItem[id] = append(r.byItem[id], run)
		}
	}
	return err
}

func (r *readOnce) ActiveRuns(ctx context.Context) ([]domain.Run, error) {
	if r.byItem == nil {
		return r.Reader.ActiveRuns(ctx)
	}
	return slices.DeleteFunc(slices.Clone(r.runs), func(run domain.Run) bool { return run.EndedAt != nil }), nil
}

func (r *readOnce) Runs(ctx context.Context, item *domain.ID) ([]domain.Run, error) {
	if item == nil && r.ids == nil && r.byItem != nil {
		return slices.Clone(r.runs), nil
	}
	if runs, ok := r.byItem[ptrID(item)]; ok {
		return slices.Clone(runs), nil
	}
	return r.Reader.Runs(ctx, item)
}

func (r *readOnce) Run(ctx context.Context, id domain.ID) (domain.Run, error) {
	i, ok := slices.BinarySearchFunc(r.runs, id, func(run domain.Run, id domain.ID) int { return cmp.Compare(run.ID, id) })
	if ok {
		return r.runs[i], nil
	}
	return r.Reader.Run(ctx, id)
}

// SideEffects keeps the effects of a list of items, which are then those whose runs readRuns reads.
func (r *readOnce) SideEffects(ctx context.Context, f store.SideEffectFilter) (_ []domain.SideEffect, err error) {
	if f.DossierID == nil && f.Scope == store.SideEffectsAll {
		r.ids = f.DossierIDs
		r.effects, err = r.Reader.SideEffects(ctx, f)
		return r.effects, err
	}
	if r.effects == nil || f.DossierID == nil || f.Scope != store.SideEffectsAll || !r.holds(*f.DossierID) {
		return r.Reader.SideEffects(ctx, f)
	}
	return selected(r.effects, func(e domain.SideEffect) bool { return e.DossierID == *f.DossierID }), nil
}

func (r *readOnce) SideEffect(ctx context.Context, op domain.Hash) (domain.SideEffect, error) {
	if i := slices.IndexFunc(r.effects, func(e domain.SideEffect) bool { return e.OpID == op }); i >= 0 {
		return r.effects[i], nil
	}
	return r.Reader.SideEffect(ctx, op)
}

func (r *readOnce) holds(item domain.ID) bool { return r.ids == nil || slices.Contains(r.ids, item) }

func (r *readOnce) Audit(ctx context.Context, f store.AuditFilter) ([]domain.AuditRow, error) {
	var held []domain.AuditRow
	for kind, rows := range r.events {
		if len(f.Kinds) == 0 || slices.Contains(f.Kinds, kind) {
			for _, row := range rows {
				if f.Match(*row) {
					held = append(held, *row)
				}
			}
		}
	}
	f.Except = idsOf(held, func(row domain.AuditRow) int64 { return row.Position })
	rest, err := r.Reader.Audit(ctx, f)
	if r.events == nil {
		r.events = map[domain.EventKind][]*domain.AuditRow{}
	}
	kept := slices.Clone(rest) // the caller may change its rows
	for i := range kept {
		r.events[kept[i].Kind] = append(r.events[kept[i].Kind], &kept[i])
	}
	if len(held) == 0 {
		return rest, err
	}
	rows := append(held, rest...)
	slices.SortFunc(rows, func(a, b domain.AuditRow) int { return cmp.Compare(a.Position, b.Position) })
	return rows, err
}

func (r *readOnce) VerdictsOf(ctx context.Context, items []domain.ID) (_ []domain.Verdict, err error) {
	r.verdicts, err = r.Reader.VerdictsOf(ctx, items)
	return r.verdicts, err
}

func (r *readOnce) Verdicts(ctx context.Context, item domain.ID) ([]domain.Verdict, error) {
	if r.verdicts == nil || !r.holds(item) {
		return r.Reader.Verdicts(ctx, item)
	}
	return selected(r.verdicts, func(v domain.Verdict) bool { return v.DossierID == item }), nil
}

func (r *readOnce) ProbeResultsOf(ctx context.Context, items []domain.ID) (_ []domain.ProbeResult, err error) {
	r.probes, err = r.Reader.ProbeResultsOf(ctx, items)
	return r.probes, err
}

func (r *readOnce) ProbeResults(ctx context.Context, item domain.ID) ([]domain.ProbeResult, error) {
	if r.probes == nil || !r.holds(item) {
		return r.Reader.ProbeResults(ctx, item)
	}
	return selected(r.probes, func(p domain.ProbeResult) bool { return p.DossierID == item }), nil
}

func (r *readOnce) RelayedVerdictsSince(ctx context.Context, since time.Time, _ []domain.ID) ([]domain.Verdict, error) {
	held := selected(r.verdicts, func(v domain.Verdict) bool { return relayedVerdict(v.Provenance) && !v.CreatedAt.Before(since) })
	rest, err := r.Reader.RelayedVerdictsSince(ctx, since, idsOf(held, func(v domain.Verdict) domain.ID { return v.ID }))
	rows := append(held, rest...)
	slices.SortFunc(rows, func(a, b domain.Verdict) int { return recentFirst(a.CreatedAt, a.ID, b.CreatedAt, b.ID) })
	return rows, err
}

func (r *readOnce) AuditFindingsOf(ctx context.Context, items, _ []domain.ID) ([]domain.AuditFinding, error) {
	return r.findingsOnce(func(f domain.AuditFinding) bool { return items == nil || slices.Contains(items, f.DossierID) },
		func(except []domain.ID) ([]domain.AuditFinding, error) {
			return r.Reader.AuditFindingsOf(ctx, items, except)
		})
}

func (r *readOnce) PendingFindings(ctx context.Context, _ []domain.ID) ([]domain.AuditFinding, error) {
	return r.findingsOnce(func(f domain.AuditFinding) bool { return f.State == domain.FindingOpen || f.PassedOn() },
		func(except []domain.ID) ([]domain.AuditFinding, error) { return r.Reader.PendingFindings(ctx, except) })
}

func (r *readOnce) findingsOnce(match func(domain.AuditFinding) bool, read func(except []domain.ID) ([]domain.AuditFinding, error)) ([]domain.AuditFinding, error) {
	held := selected(r.findings, match)
	rest, err := read(idsOf(held, func(f domain.AuditFinding) domain.ID { return f.ID }))
	r.findings = append(r.findings, rest...)
	rows := append(held, rest...)
	slices.SortFunc(rows, func(a, b domain.AuditFinding) int { return cmp.Compare(a.ID, b.ID) })
	return rows, err
}

func selected[T any](rows []T, match func(T) bool) (out []T) {
	for _, row := range rows {
		if match(row) {
			out = append(out, row)
		}
	}
	return out
}

func idsOf[T, K any](rows []T, id func(T) K) (out []K) {
	for _, row := range rows {
		out = append(out, id(row))
	}
	return out
}
