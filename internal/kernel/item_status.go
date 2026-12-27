package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

func dossierReference(ctx context.Context, r store.Reader, raw domain.ID) (domain.ID, error) {
	if !strings.HasPrefix(string(raw), "id-") {
		id, err := r.DossierHandleID(ctx, domain.ID(strings.ToLower(string(raw))))
		if err != nil || id != "" {
			return id, err
		}
	}
	if len(raw) != 8 {
		return raw, nil
	}
	ids, err := r.DossierIDSuffix(ctx, raw)
	if err != nil || len(ids) == 0 || slices.Contains(ids, raw) {
		return raw, err
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	return "", fmt.Errorf("ambiguous dossier ID %q matches %s; pass the full ID", raw, domain.JoinIDs(ids))
}

// DossierStatus projects the same line as Now from the item's own history and
// the current facts that can affect it.
func (s *service) DossierStatus(ctx context.Context, member, id domain.ID) (*domain.StatusLine, error) {
	lines, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) ([]domain.StatusLine, error) {
		w, err := s.readItemStatus(ctx, r, id)
		if err != nil {
			return nil, err
		}
		return projectStatus(w, member, id), nil
	})
	if len(lines) == 0 || err != nil {
		return nil, err
	}
	s.explain(ctx, lines)
	return &lines[0], nil
}

func (s *service) readItemStatus(ctx context.Context, r store.Reader, id domain.ID) (w workFacts, err error) {
	w.asOf = utc(s.clock.Now())
	d, err := r.Dossier(ctx, id)
	if err != nil {
		return w, err
	}
	w.dossiers = []domain.Dossier{d}
	w.byID = indexDossiers(w.dossiers)
	if w.asks, err = r.Asks(ctx, &id); err != nil {
		return w, err
	}
	if err = routeAskDelivery(ctx, r, w.asks, w.asOf, true); err != nil {
		return w, err
	}
	if w.groups, err = inbox.ItemStatusGroups(ctx, r, id, w.asks, w.asOf); err != nil {
		return w, err
	}
	if !isRemainingDossier(d) && len(w.groups) == 0 {
		return w, nil
	}

	for _, dep := range d.DependsOn {
		if err := loadStatusDossier(ctx, r, w.byID, dep); err != nil {
			return w, err
		}
	}
	if w.open, err = dispatch.OpenDependencies(ctx, r, w.dossiers, w.byID); err != nil {
		return w, err
	}
	if w.runs, err = r.Runs(ctx, &id); err != nil {
		return w, err
	}
	if w.rows, err = r.Audit(ctx, store.AuditFilter{DossierID: &id, Kinds: statusAuditKinds}); err != nil {
		return w, err
	}
	tokens, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}, TokenItem: id})
	if err != nil {
		return w, err
	}
	w.rows = append(slices.DeleteFunc(w.rows, func(ev domain.AuditRow) bool { return ev.Kind == domain.EventHostedTokenUsage }), tokens...)
	if isRemainingDossier(d) {
		if err := s.loadItemWaits(ctx, r, &w, d); err != nil {
			return w, err
		}
	}
	w.titles, err = itemStatusTitles(ctx, r, w.byID)
	return w, err
}

func (s *service) loadItemWaits(ctx context.Context, r store.Reader, w *workFacts, d domain.Dossier) error {
	kr, err := r.KeyResult(ctx, d.KRID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	w.krs = []domain.KeyResult{kr}
	if w.effects, err = r.SideEffects(ctx, &d.ID); err != nil {
		return err
	}
	if w.facts, err = collectPipelineFacts(ctx, r, w.dossiers, w.runs, w.byID, &d.ID); err != nil {
		return err
	}
	if err = s.loadStatusWaits(ctx, r, w); err != nil {
		return err
	}
	for _, wait := range w.waits {
		if wait.Detail != nil && wait.Detail.Ref != "" && wait.WaitingOn != domain.WaitDeps {
			if err := loadStatusDossier(ctx, r, w.byID, wait.Detail.Ref); err != nil {
				return err
			}
		}
	}
	if slices.ContainsFunc(w.runs, queuedMerge) {
		w.mergeRuns, err = r.ActiveRuns(ctx)
		if err != nil {
			return err
		}
		w.mergeItems = indexDossiers([]domain.Dossier{d})
		for _, run := range w.mergeRuns {
			if queuedMerge(run) {
				if err := loadStatusDossier(ctx, r, w.mergeItems, *run.DossierID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func loadStatusDossier(ctx context.Context, r store.Reader, items map[domain.ID]domain.Dossier, id domain.ID) error {
	if _, ok := items[id]; ok {
		return nil
	}
	d, err := r.Dossier(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err == nil {
		items[id] = d
	}
	return err
}

func itemStatusTitles(ctx context.Context, r store.Reader, dossiers map[domain.ID]domain.Dossier) (map[domain.ID]string, error) {
	var nodes []domain.DAGNode
	seen := make(map[domain.ID]bool)
	for _, d := range dossiers {
		if d.FoldedInto != nil || d.Intent.Title != "" || seen[d.KRID] {
			continue
		}
		peers, err := r.DerivedTitlePeers(ctx, d.KRID)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, peers...)
		seen[d.KRID] = true
	}
	return dagTitles(nodes), nil
}
