package kernel

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// krDossierMovedKind is the dossier-lifecycle event whose Detail.RelatedIDs names the Key Result a
// dossier moved away from: used only to report, on a pruned record's audit event, which dossiers
// once lived there — never to decide whether the record is prunable.
var krDossierMovedKind = domain.EventDossierMoved

// OKRPrune lists (apply false) or removes (apply true) closed Objectives and Key Results that
// currently hold zero dossiers, or hold only cancelled dossiers with nothing open — no Ask,
// finding, alert, or surviving dependency — pointing at any of them (SPEC §2.6).
// A confirmed or delivered dossier always blocks pruning; an open
// or running one already blocked closing the KR (requireNoOpenWork), so a closed KR's dossiers are
// always confirmed, cancelled, or parked — only all-cancelled (including none at all) ever
// qualifies. Removing such a Key Result also removes its cancelled dossiers and every row that
// exists only because of them (store.Tx.DeleteDossier); the Key Result's own removal event carries
// their IDs and titles alongside its handle and title, and each removed dossier gets its own
// paired removal event too, since it is its own mutation (K3) — so that history survives in the
// audit log even once every one of these records is gone. This also prunes a shell whose dossiers
// were long ago moved to the current OKRs: the removal's event carries those dossiers' IDs too.
// Idempotent: once removed, a record no longer appears in Objectives/KeyResults, so a second run
// finds nothing left to prune. Human or L3 principal only.
func (s *service) OKRPrune(ctx context.Context, actor domain.Principal, apply bool) (domain.OKRPruneReport, error) {
	if actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3 {
		return domain.OKRPruneReport{}, ErrForbidden
	}
	if !apply {
		return read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.OKRPruneReport, error) {
			plan, err := okrPrunePlan(ctx, r)
			if err != nil {
				return domain.OKRPruneReport{}, err
			}
			return plan.report(false), nil
		})
	}
	var report domain.OKRPruneReport
	err := s.restructure(ctx, actor, func(c command) error {
		plan, err := okrPrunePlan(ctx, c.tx)
		if err != nil {
			return err
		}
		for _, kr := range plan.krs {
			for _, d := range plan.removedDossiers[kr.ID] {
				if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
					return err
				}
			}
		}
		for _, kr := range plan.krs {
			removed := plan.removedDossiers[kr.ID]
			for _, d := range removed {
				if err := c.tx.DeleteDossier(ctx, d.ID, dossierPruneEvent(c, d)); err != nil {
					return err
				}
			}
			ev, err := okrPruneEvent(c, domain.EntityKeyResult, kr.ID, kr.Handle.Handle, kr.Title, plan.movedOut[kr.ID], removed)
			if err != nil {
				return err
			}
			if err := c.tx.DeleteKeyResult(ctx, kr.ID, ev); err != nil {
				return err
			}
		}
		for _, o := range plan.objs {
			ev, err := okrPruneEvent(c, domain.EntityObjective, o.ID, o.Handle.Handle, o.Title, plan.movedOut[o.ID], plan.removedForObjective(o.ID))
			if err != nil {
				return err
			}
			if err := c.tx.DeleteObjective(ctx, o.ID, ev); err != nil {
				return err
			}
		}
		report = plan.report(true)
		return nil
	})
	return report, err
}

// dossierPruneEvent is the paired audit event `teuet okr prune` writes for each cancelled dossier
// it deletes alongside its Key Result (K3): same shape as okrPruneEvent, one record at a time.
func dossierPruneEvent(c command, d domain.Dossier) domain.AuditRow {
	ev := c.event(domain.EventOKRPruned, domain.EntityDossier, d.ID, nil)
	ev.Detail.Changes, _ = fieldChange(nil, "handle", d.Handle.Handle, "")
	ev.Detail.Changes, _ = fieldChange(ev.Detail.Changes, "title", d.DisplayTitle(), "")
	return ev
}

func okrPruneEvent(c command, kind domain.EntityKind, id domain.ID, handle, title string, movedOut []domain.ID, removed []domain.Dossier) (domain.AuditRow, error) {
	ev := c.event(domain.EventOKRPruned, kind, id, nil)
	var err error
	if ev.Detail.Changes, err = fieldChange(nil, "handle", handle, ""); err != nil {
		return ev, err
	}
	if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, "title", title, ""); err != nil {
		return ev, err
	}
	removedRecords := prunedDossiers(removed)
	if len(removedRecords) > 0 {
		if ev.Detail.Changes, err = fieldChange(ev.Detail.Changes, "removed_dossiers", removedRecords, []domain.PrunedDossier{}); err != nil {
			return ev, err
		}
	}
	ev.Detail.RelatedIDs = append(slices.Clone(movedOut), dossierIDs(removed)...)
	return ev, nil
}

func dossierIDs(ds []domain.Dossier) []domain.ID {
	ids := make([]domain.ID, len(ds))
	for i, d := range ds {
		ids[i] = d.ID
	}
	return ids
}

func prunedDossiers(ds []domain.Dossier) []domain.PrunedDossier {
	if len(ds) == 0 {
		return nil
	}
	out := make([]domain.PrunedDossier, len(ds))
	for i, d := range ds {
		out[i] = domain.PrunedDossier{ID: d.ID, Title: d.DisplayTitle()}
	}
	return out
}

// okrPruneResult is the plan okrPrunePlan builds: the closed Objectives and Key Results eligible
// for removal, the dossiers an audit trail shows were once moved out of each, and the cancelled
// dossiers (keyed by Key Result ID) that go with it.
type okrPruneResult struct {
	objs            []domain.Objective
	krs             []domain.KeyResult
	krsByObj        map[domain.ID][]domain.KeyResult
	movedOut        map[domain.ID][]domain.ID
	removedDossiers map[domain.ID][]domain.Dossier
	kept            []domain.OKRPruneRecord
}

func (p okrPruneResult) removedForObjective(objID domain.ID) []domain.Dossier {
	var all []domain.Dossier
	for _, kr := range p.krsByObj[objID] {
		all = append(all, p.removedDossiers[kr.ID]...)
	}
	return all
}

func (p okrPruneResult) report(applied bool) domain.OKRPruneReport {
	removed := make([]domain.OKRPruneRecord, 0, len(p.objs)+len(p.krs))
	for _, kr := range p.krs {
		removed = append(removed, domain.OKRPruneRecord{
			ID: kr.ID, Kind: domain.EntityKeyResult, Handle: kr.Handle.Handle, Title: kr.Title,
			MovedDossierIDs: p.movedOut[kr.ID], RemovedDossiers: prunedDossiers(p.removedDossiers[kr.ID]),
		})
	}
	for _, o := range p.objs {
		removed = append(removed, domain.OKRPruneRecord{
			ID: o.ID, Kind: domain.EntityObjective, Handle: o.Handle.Handle, Title: o.Title,
			MovedDossierIDs: p.movedOut[o.ID], RemovedDossiers: prunedDossiers(p.removedForObjective(o.ID)),
		})
	}
	return domain.OKRPruneReport{Removed: removed, Kept: p.kept, Applied: applied}
}

// okrPrunePlan lists the closed Objectives and Key Results eligible for removal: a Key Result
// qualifies when it (or its Objective) is closed and every dossier it currently holds, if any, is cancelled and named
// by no open Ask, finding, alert, or surviving dependency (SPEC §2.6). An Objective
// qualifies when it is closed and every Key Result currently under it qualifies too (so removing
// both in the same transaction never orphans a live Key Result). movedOut reports, for every
// prunable record, the dossiers an audit trail shows were once moved out of it.
func okrPrunePlan(ctx context.Context, r store.Reader) (okrPruneResult, error) {
	krs, err := r.KeyResults(ctx)
	if err != nil {
		return okrPruneResult{}, err
	}
	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return okrPruneResult{}, err
	}
	objs, err := r.Objectives(ctx)
	if err != nil {
		return okrPruneResult{}, err
	}
	blocked, err := openWorkDossiers(ctx, r)
	if err != nil {
		return okrPruneResult{}, err
	}

	dossiersByKR := make(map[domain.ID][]domain.Dossier, len(krs))
	for _, d := range dossiers {
		dossiersByKR[d.KRID] = append(dossiersByKR[d.KRID], d)
	}
	krsByObj := make(map[domain.ID][]domain.KeyResult, len(objs))
	for _, kr := range krs {
		krsByObj[kr.ObjectiveID] = append(krsByObj[kr.ObjectiveID], kr)
	}

	closedObj := make(map[domain.ID]bool, len(objs))
	for _, o := range objs {
		closedObj[o.ID] = o.Closed
	}
	krPrunable := make(map[domain.ID]bool, len(krs))
	for _, kr := range krs {
		// A KR under a closed Objective is closed with it, whether or not its own flag was set.
		krPrunable[kr.ID] = (kr.Closed || closedObj[kr.ObjectiveID]) && onlyCancelledAndClear(dossiersByKR[kr.ID], blocked)
	}
	dependencyReasons := keepPruneDependencies(dossiers, dossiersByKR, krPrunable)

	var kept []domain.OKRPruneRecord
	var prunableKRs []domain.KeyResult
	removedDossiers := make(map[domain.ID][]domain.Dossier, len(krs))
	for _, kr := range krs {
		if reason := dependencyReasons[kr.ID]; reason != "" {
			kept = append(kept, domain.OKRPruneRecord{
				ID: kr.ID, Kind: domain.EntityKeyResult, Handle: kr.Handle.Handle, Title: kr.Title, Reason: reason,
			})
		}
		if !krPrunable[kr.ID] {
			continue
		}
		prunableKRs = append(prunableKRs, kr)
		if cancelled := dossiersByKR[kr.ID]; len(cancelled) > 0 {
			slices.SortFunc(cancelled, func(a, b domain.Dossier) int { return cmp.Compare(a.ID, b.ID) })
			removedDossiers[kr.ID] = cancelled
		}
	}
	var prunableObjs []domain.Objective
	for _, o := range objs {
		if !o.Closed {
			continue
		}
		eligible := true
		var reason string
		for _, kr := range krsByObj[o.ID] {
			eligible = eligible && krPrunable[kr.ID]
			reason = cmp.Or(reason, dependencyReasons[kr.ID])
		}
		if reason != "" {
			kept = append(kept, domain.OKRPruneRecord{
				ID: o.ID, Kind: domain.EntityObjective, Handle: o.Handle.Handle, Title: o.Title, Reason: reason,
			})
		}
		if eligible {
			prunableObjs = append(prunableObjs, o)
		}
	}
	slices.SortFunc(prunableKRs, func(a, b domain.KeyResult) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(prunableObjs, func(a, b domain.Objective) int { return cmp.Compare(a.ID, b.ID) })

	slices.SortFunc(kept, func(a, b domain.OKRPruneRecord) int { return cmp.Compare(a.ID, b.ID) })

	movedOut, err := okrPruneMovedOut(ctx, r, prunableObjs, prunableKRs)
	if err != nil {
		return okrPruneResult{}, err
	}
	return okrPruneResult{objs: prunableObjs, krs: prunableKRs, krsByObj: krsByObj, movedOut: movedOut, removedDossiers: removedDossiers, kept: kept}, nil
}

// A surviving item keeps each upstream KR it depends on. All items in a kept
// KR then survive too, so follow their dependencies before pruning anything.
func keepPruneDependencies(dossiers []domain.Dossier, dossiersByKR map[domain.ID][]domain.Dossier, prunable map[domain.ID]bool) map[domain.ID]string {
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	var survivors []domain.Dossier
	for _, d := range dossiers {
		byID[d.ID] = d
		if !prunable[d.KRID] {
			survivors = append(survivors, d)
		}
	}
	reasons := make(map[domain.ID]string)
	for i := 0; i < len(survivors); i++ {
		d := survivors[i]
		for _, id := range d.DependsOn {
			upstream := byID[id]
			if !prunable[upstream.KRID] {
				continue
			}
			prunable[upstream.KRID] = false
			reasons[upstream.KRID] = fmt.Sprintf("item %s is required by item %s",
				cmp.Or(upstream.Handle.Handle, string(upstream.ID)), cmp.Or(d.Handle.Handle, string(d.ID)))
			survivors = append(survivors, dossiersByKR[upstream.KRID]...)
		}
	}
	return reasons
}

// onlyCancelledAndClear reports whether every dossier in ds is cancelled and named by no open Ask,
// finding, or alert (SPEC §2.6); an empty ds is vacuously true, matching a KR that never held one.
func onlyCancelledAndClear(ds []domain.Dossier, blocked map[domain.ID]bool) bool {
	for _, d := range ds {
		if d.State != domain.DossierCancelled || blocked[d.ID] {
			return false
		}
	}
	return true
}

// openWorkDossiers names every dossier with an open Ask, finding, or alert (SPEC §2.6).
func openWorkDossiers(ctx context.Context, r store.Reader) (map[domain.ID]bool, error) {
	blocked := make(map[domain.ID]bool)
	asks, err := r.Asks(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, a := range asks {
		if a.State != domain.AskOpen {
			continue
		}
		for _, id := range a.DossierIDs {
			blocked[id] = true
		}
	}
	findings, err := r.AuditFindings(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, f := range findings {
		if f.Undecided() {
			blocked[f.DossierID] = true
		}
	}
	openState := domain.AlertOpen
	alerts, err := r.Alerts(ctx, &openState)
	if err != nil {
		return nil, err
	}
	for _, al := range alerts {
		for _, id := range al.DossierIDs {
			blocked[id] = true
		}
	}
	return blocked, nil
}

// okrPruneMovedOut maps every prunable KR (and, for an Objective, the union over its KRs) to the
// dossier IDs that a EventDossierMoved audit trail shows once left it, for reporting only.
func okrPruneMovedOut(ctx context.Context, r store.Reader, objs []domain.Objective, krs []domain.KeyResult) (map[domain.ID][]domain.ID, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{krDossierMovedKind}})
	if err != nil {
		return nil, err
	}
	fromKR := make(map[domain.ID][]domain.ID)
	for _, row := range rows {
		if row.DossierID == nil || len(row.Detail.RelatedIDs) == 0 {
			continue
		}
		fromKR[row.Detail.RelatedIDs[0]] = append(fromKR[row.Detail.RelatedIDs[0]], *row.DossierID)
	}
	krsByObj := make(map[domain.ID][]domain.ID, len(objs))
	for _, kr := range krs {
		krsByObj[kr.ObjectiveID] = append(krsByObj[kr.ObjectiveID], kr.ID)
	}
	result := make(map[domain.ID][]domain.ID, len(objs)+len(krs))
	for _, kr := range krs {
		if ids := fromKR[kr.ID]; len(ids) > 0 {
			result[kr.ID] = ids
		}
	}
	for _, o := range objs {
		var all []domain.ID
		for _, krID := range krsByObj[o.ID] {
			all = append(all, fromKR[krID]...)
		}
		if len(all) > 0 {
			result[o.ID] = all
		}
	}
	return result, nil
}
