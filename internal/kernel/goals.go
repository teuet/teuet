package kernel

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) GoalsView(ctx context.Context) (domain.GoalsView, error) {
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.GoalsView, error) {
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return domain.GoalsView{}, err
		}
		rows, err := r.Audit(ctx, store.AuditFilter{Summary: true, Kinds: []domain.EventKind{
			domain.EventOKREntered, domain.EventOKRPrioritySet,
			domain.EventOKREdited, domain.EventOKRClosed, domain.EventOKRReopened, domain.EventOKRMoved, domain.EventDossierMoved,
			domain.EventDossierCreated, domain.EventDependencyChanged,
			domain.EventDossierStateChanged, domain.EventDossierWaitingChanged, domain.EventDossierReopened,
		}})
		if err != nil {
			return domain.GoalsView{}, err
		}
		open, err := openDependencies(ctx, r, dossiers, indexDossiers(dossiers))
		if err != nil {
			return domain.GoalsView{}, err
		}
		view, err := loadGoals(ctx, r, dossiers, open, rows, utc(s.clock.Now()))
		if err != nil {
			return domain.GoalsView{}, err
		}
		if err := loadKROutlook(ctx, r, &view, dossiers); err != nil {
			return domain.GoalsView{}, err
		}
		trimGoalsView(&view, dossiers)
		return view, nil
	})
}

func loadKROutlook(ctx context.Context, r store.Reader, view *domain.GoalsView, dossiers []domain.Dossier) error {
	var totals map[domain.ID]float64
	if slices.ContainsFunc(dossiers, func(d domain.Dossier) bool {
		return isRemainingDossier(d) && d.ComplexityTier != nil
	}) {
		var err error
		totals, err = r.WorkingSeconds(ctx, view.AsOf)
		if err != nil {
			return err
		}
	}
	populateKROutlook(view, dossiers, totals)
	return nil
}

func isRemainingDossier(d domain.Dossier) bool {
	return d.FoldedInto == nil && !domain.TerminalState(d.State)
}

func populateKROutlook(view *domain.GoalsView, dossiers []domain.Dossier, totals map[domain.ID]float64) {
	remaining := remainingByKR(dossiers)
	at := view.AsOf
	medians := make(map[domain.ComplexityTier]*float64)
	samples := map[domain.ComplexityTier][]float64{}
	for _, d := range dossiers {
		if seconds, ok := totals[d.ID]; ok {
			tier := *d.ComplexityTier
			samples[tier] = append(samples[tier], seconds)
		}
	}
	for tier, times := range samples {
		slices.Sort(times)
		medians[tier] = new(metrics.MedianSorted(times))
	}
	for _, group := range [][]domain.ObjectiveProgress{view.Objectives, view.Closed} {
		for _, objective := range group {
			for i := range objective.KeyResults {
				kr := &objective.KeyResults[i]
				dossiers := remaining[kr.KeyResult.ID]
				kr.Owner = effectiveKROwner(kr.KeyResult, dossiers)
				if kr.Owner == "" && kr.KeyResult.DueOn == "" && kr.KeyResult.TargetValue == "" && kr.KeyResult.CurrentValue == "" {
					kr.Owner = krOwner(kr.KeyResult.CreatedBy.ID, dossiers)
				}
				kr.ETASeconds = krETA(dossiers, medians, at)
			}
		}
	}
}

func krOwner(creator domain.ID, remaining []domain.Dossier) domain.ID {
	owner, maxCount := creator, 0
	counts := make(map[domain.ID]int)
	for _, d := range remaining {
		if d.Owner == "" {
			continue
		}
		counts[d.Owner]++
		switch n := counts[d.Owner]; {
		case n > maxCount:
			owner, maxCount = d.Owner, n
		case n == maxCount:
			owner = creator
		}
	}
	return owner
}

func krETA(remaining []domain.Dossier, medians map[domain.ComplexityTier]*float64, at time.Time) domain.Reading[float64] {
	if len(remaining) == 0 {
		return domain.Unavailable[float64]("kr_eta_no_open_dossiers", at)
	}
	var seconds float64
	for _, d := range remaining {
		if d.ComplexityTier == nil {
			return domain.Unavailable[float64]("kr_eta_missing_tier", at)
		}
		median := medians[*d.ComplexityTier]
		if median == nil {
			reason := metrics.ReasonCode("kr_eta_no_wall_history", map[string]any{"tier": *d.ComplexityTier})
			return domain.Unavailable[float64](reason, at)
		}
		seconds += *median
	}
	return domain.Reading[float64]{Value: &seconds, Basis: new(domain.BasisEstimated), Freshness: &at}
}

// goalsDAGCap bounds how many terminal (confirmed or cancelled) dossiers the public Goals read
// contract keeps in DAG (SPEC §14.1–§14.2): once the ledger has confirmed or cancelled more than
// this, DAG keeps only the most recently touched ones plus every dossier still open, running,
// delivered, or parked — the live dependency graph, which every DAG consumer actually needs, never
// drops a dossier still in flight. A dropped dossier's own fields stay available from its own
// detail view; DAGTotal says the true count and whether any were dropped (K7).
const goalsDAGCap = 200

// goalsKRDossierCap bounds each Key Result's DossierIDs list the same way `briefList` bounds the
// L3 brief's own lists (SPEC §7.4): TotalDossiers and the per-state counts already carry the true
// totals, so the list itself only needs enough entries to be useful, not every dossier a long-
// running Key Result has ever owned.
const goalsKRDossierCap = briefLimit

// trimGoalsView bounds the Goals read contract's per-dossier detail to the first-screen payload
// (SPEC §1.3 K7): used only by the public GoalsView() read, not by Board or the L3 brief,
// each of which calls loadGoals directly and keeps the full detail it needs.
func trimGoalsView(view *domain.GoalsView, dossiers []domain.Dossier) {
	lastEventAt := make(map[domain.ID]time.Time, len(dossiers))
	for _, d := range dossiers {
		lastEventAt[d.ID] = d.LastEventAt
	}
	var active, terminal []domain.DAGNode
	for _, n := range view.DAG {
		if domain.TerminalState(n.State) {
			terminal = append(terminal, n)
		} else {
			active = append(active, n)
		}
	}
	view.DAGTotal = domain.ListCount{Total: len(view.DAG)}
	if len(terminal) > goalsDAGCap {
		slices.SortFunc(terminal, func(a, b domain.DAGNode) int {
			return cmp.Or(lastEventAt[b.DossierID].Compare(lastEventAt[a.DossierID]), cmp.Compare(a.DossierID, b.DossierID))
		})
		view.DAGTotal.HasMore = true
		terminal = terminal[:goalsDAGCap]
	}
	kept := append(active, terminal...)
	slices.SortFunc(kept, func(a, b domain.DAGNode) int { return cmp.Compare(a.DossierID, b.DossierID) })
	view.DAG = kept
	// view.Evidence carries a count and digest on the wire, never the full id list (live-budget
	// requirement 1): the ids themselves are available from Queries.ViewEvidence("goals").
	view.Evidence = domain.SummarizeEvidence(view.Evidence)

	for _, group := range [][]domain.ObjectiveProgress{view.Objectives, view.Closed} {
		for i := range group {
			for j := range group[i].KeyResults {
				kr := &group[i].KeyResults[j]
				if len(kr.DossierIDs) > goalsKRDossierCap {
					kr.DossierIDs = kr.DossierIDs[:goalsKRDossierCap]
				}
			}
		}
	}
}

func loadGoals(ctx context.Context, r store.Reader, dossiers []domain.Dossier, open map[domain.ID]map[domain.ID]domain.DossierState, rows []domain.AuditRow, at time.Time) (domain.GoalsView, error) {
	former, err := r.FormerHandles(ctx)
	if err != nil {
		return domain.GoalsView{}, err
	}
	objectives, err := r.Objectives(ctx)
	if err != nil {
		return domain.GoalsView{}, err
	}
	krs, err := r.KeyResults(ctx)
	if err != nil {
		return domain.GoalsView{}, err
	}
	valueRows := rows
	if rows == nil {
		var ids []domain.ID
		for _, kr := range krs {
			if kr.TargetValue != "" && kr.CurrentValue != "" {
				ids = append(ids, kr.ID)
			}
		}
		valueRows, err = krValueEvents(ctx, r, ids)
		if err != nil {
			return domain.GoalsView{}, err
		}
	}
	reported := map[domain.ID]time.Time{}
	for _, row := range valueRows {
		if row.EntityKind == domain.EntityKeyResult && !row.At.After(at) {
			if _, ok := changeString(row, "current_value"); ok {
				reported[row.EntityID] = row.At
			}
		}
	}
	for i, kr := range krs {
		krs[i].CurrentValueStatus = krValueStatus(kr, reported[kr.ID], at.Add(-krWasteWindow))
	}
	dossiers = slices.Clone(dossiers)
	reader := deadlineReader{ctx, r, at, make(map[domain.ID]*time.Location)}
	if err := reader.project(objectives, krs, dossiers, remainingByKR(dossiers)); err != nil {
		return domain.GoalsView{}, err
	}
	view := buildGoalsView(objectives, krs, dossiers, rows, at, open)
	view.FormerHandles = former
	samples, err := r.BlindSamples(ctx, "")
	if err != nil {
		return domain.GoalsView{}, err
	}
	countChecks(&view, dossiers, samples)
	for _, d := range dossiers {
		if d.KRID == domain.UnfiledKR && d.FoldedInto == nil {
			view.Unfiled = append(view.Unfiled, d.ID)
		}
	}
	return view, nil
}

// countChecks splits the confirmed items of each Key Result by the newest blind sample that covers
// their present delivery.
func countChecks(view *domain.GoalsView, dossiers []domain.Dossier, samples []domain.BlindSample) {
	closed := make(map[domain.ID]domain.Dossier)
	for _, d := range dossiers {
		if d.State == domain.DossierConfirmed && d.FoldedInto == nil {
			closed[d.ID] = d
		}
	}
	newest := make(map[domain.ID]domain.BlindSample)
	for _, s := range samples {
		if s.Covers(closed[s.DossierID]) && s.SelectedAt.After(newest[s.DossierID].SelectedAt) {
			newest[s.DossierID] = s
		}
	}
	checks := make(map[domain.ID]domain.ClosedChecks)
	for _, d := range closed {
		n := checks[d.KRID]
		switch state := newest[d.ID].State; {
		case state == domain.BlindSampleMissedDrift:
			n.Wrong++
		case state == domain.BlindSampleReviewedClean, state == domain.BlindSampleWronglyJudged:
			n.Right++
		case len(d.RepoTargets) != 1:
			n.Impossible++
		default:
			n.NotYet++
		}
		checks[d.KRID] = n
	}
	for _, group := range [][]domain.ObjectiveProgress{view.Objectives, view.Closed} {
		for _, objective := range group {
			for i := range objective.KeyResults {
				objective.KeyResults[i].Checks = checks[objective.KeyResults[i].KeyResult.ID]
			}
		}
	}
}

func buildGoalsView(objectives []domain.Objective, krs []domain.KeyResult, dossiers []domain.Dossier, rows []domain.AuditRow, asOf time.Time, open map[domain.ID]map[domain.ID]domain.DossierState) domain.GoalsView {
	sortedObjs := slices.Clone(objectives)
	slices.SortFunc(sortedObjs, func(a, b domain.Objective) int {
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), cmp.Compare(a.ID, b.ID))
	})

	krsByObj := make(map[domain.ID][]domain.KeyResult)
	krToObj := make(map[domain.ID]domain.ID, len(krs))
	for _, kr := range krs {
		krsByObj[kr.ObjectiveID] = append(krsByObj[kr.ObjectiveID], kr)
		if kr.ID != domain.UnfiledKR {
			krToObj[kr.ID] = kr.ObjectiveID
		}
	}
	for objID := range krsByObj {
		slices.SortFunc(krsByObj[objID], func(a, b domain.KeyResult) int {
			return cmp.Or(cmp.Compare(a.Ordinal, b.Ordinal), cmp.Compare(a.ID, b.ID))
		}) // KR1, KR2, KR3
	}

	sortedDossiers := slices.Clone(dossiers)
	slices.SortFunc(sortedDossiers, func(a, b domain.Dossier) int { return cmp.Compare(a.ID, b.ID) })
	dossierByID := make(map[domain.ID]domain.Dossier, len(sortedDossiers))
	for _, d := range sortedDossiers {
		dossierByID[d.ID] = d
	}
	// A folded dossier (SPEC §2.6) is a duplicate retry recorded as the parent's earlier
	// attempt: it never renders as a separate row, so Board/Goals/efficiency counts and the
	// dependency graph are built from the visible set only. dossierByID keeps every dossier so
	// a dependency on a folded (terminal) item still resolves correctly.
	visibleDossiers := slices.DeleteFunc(slices.Clone(sortedDossiers), func(d domain.Dossier) bool { return d.FoldedInto != nil })
	dossiersByKR := make(map[domain.ID][]domain.Dossier)
	for _, d := range visibleDossiers {
		dossiersByKR[d.KRID] = append(dossiersByKR[d.KRID], d)
	}

	reopenedByDossier := make(map[domain.ID]int)
	for _, row := range rows {
		if row.Kind == domain.EventDossierReopened && row.DossierID != nil {
			reopenedByDossier[*row.DossierID]++
		}
	}

	blockedBy := make(map[domain.ID][]domain.ID, len(visibleDossiers))
	for _, d := range visibleDossiers {
		blockers := []domain.ID{}
		for _, depID := range domain.OrderedIDs(d.DependsOn) {
			if _, holds := open[d.ID][depID]; holds {
				blockers = append(blockers, depID)
			}
		}
		blockedBy[d.ID] = blockers
	}

	totalReopened := 0
	objProgress := make([]domain.ObjectiveProgress, 0, len(sortedObjs))
	closedProgress := []domain.ObjectiveProgress{}
	for _, obj := range sortedObjs {
		if obj.ID == unfiledObjective {
			continue
		}
		objKRs := krsByObj[obj.ID]
		krProg := make([]domain.KRProgress, 0, len(objKRs))
		for _, kr := range objKRs {
			ds := dossiersByKR[kr.ID]
			prog := domain.KRProgress{
				KeyResult:     kr,
				TotalDossiers: len(ds),
				DossierIDs:    make([]domain.ID, 0, len(ds)),
			}
			for _, d := range ds {
				prog.DossierIDs = append(prog.DossierIDs, d.ID)
				prog.ReopenedCount += reopenedByDossier[d.ID]
				totalReopened += reopenedByDossier[d.ID]
				if isRemainingDossier(d) {
					prog.Remaining++
				}
				switch d.State {
				case domain.DossierOpen:
					prog.OpenCount++
				case domain.DossierRunning:
					prog.RunningCount++
				case domain.DossierDelivered:
					prog.DeliveredCount++
				case domain.DossierConfirmed:
					prog.ConfirmedCount++
				case domain.DossierParked:
					prog.ParkedCount++
				case domain.DossierCancelled:
					prog.CancelledCount++
				}
			}
			prog.Next = nextMilestone(ds, blockedBy)
			if prog.TotalDossiers == 0 {
				prog.ConfirmedRatio = domain.Unavailable[float64]("no_dossiers", asOf)
			} else {
				prog.ConfirmedRatio = domain.Measured(float64(prog.ConfirmedCount)/float64(prog.TotalDossiers), asOf)
			}
			krProg = append(krProg, prog)
		}
		status := objectiveStatus(obj, objKRs, dossiersByKR)
		if obj.Closed {
			closedProgress = append(closedProgress, domain.ObjectiveProgress{Objective: obj, KeyResults: krProg, Status: status})
		} else {
			objProgress = append(objProgress, domain.ObjectiveProgress{Objective: obj, KeyResults: krProg, Status: status})
		}
	}

	criticalPath := computeCriticalPath(visibleDossiers, dossierByID)
	onCritical := make(map[domain.ID]bool, len(criticalPath))
	for _, id := range criticalPath {
		onCritical[id] = true
	}

	dag := make([]domain.DAGNode, 0, len(visibleDossiers))
	for _, d := range visibleDossiers {
		deps := domain.OrderedIDs(d.DependsOn)
		dag = append(dag, domain.DAGNode{
			DossierID:      d.ID,
			Deadline:       d.Deadline,
			Handle:         d.Handle.Handle,
			KRID:           d.KRID,
			ObjectiveID:    krToObj[d.KRID],
			Goal:           d.Intent.Goal,
			Title:          d.Intent.Title,
			State:          d.State,
			WaitingOn:      d.WaitingOn,
			ComplexityTier: d.ComplexityTier,
			DependsOn:      deps,
			BlockedBy:      blockedBy[d.ID],
			OnCriticalPath: onCritical[d.ID],
		})
	}
	// Title is always set, never left for a reader to derive from the now wire-hidden Goal
	// (live-budget requirement 2): the same per-KR disambiguation Board's own cells use
	// (dagTitles), so two nodes with near-identical goals never show the same title here either.
	titles := dagTitles(dag)
	for i := range dag {
		dag[i].Title = titles[dag[i].DossierID]
	}

	waitChains := buildWaitChains(visibleDossiers, dossierByID, blockedBy)

	evidence := domain.EmptyEvidence()
	for _, row := range rows {
		evidence.EventIDs = append(evidence.EventIDs, row.EventID)
	}

	return domain.GoalsView{
		HistorySince:    metrics.EarliestDossier(dossiers),
		ContractVersion: domain.ReadContractVersion,
		AsOf:            asOf,
		Objectives:      objProgress,
		Closed:          closedProgress,
		ReopenedCount:   totalReopened,
		FormerHandles:   []domain.FormerHandle{},
		DAG:             dag,
		CriticalPath:    criticalPath,
		WaitChains:      waitChains,
		Evidence:        evidence,
	}
}

// nextMilestone picks the dossier that moves a KR next: running, else delivered (awaiting
// confirmation), else the first ready open one, else the first blocked or parked one.
// ds is ID-ordered, so ties resolve to the earliest. Nil when nothing remains.
func nextMilestone(ds []domain.Dossier, blockedBy map[domain.ID][]domain.ID) *domain.KRNext {
	rank := func(d domain.Dossier) (int, string) {
		switch {
		case d.State == domain.DossierRunning:
			return 0, "running"
		case d.State == domain.DossierDelivered:
			return 1, "delivered"
		case d.State == domain.DossierOpen && len(blockedBy[d.ID]) == 0:
			return 2, "open"
		case d.State == domain.DossierOpen || d.State == domain.DossierParked:
			return 3, "blocked"
		}
		return -1, ""
	}
	var best *domain.Dossier
	bestRank, bestWhy := 4, ""
	for i, d := range ds {
		if r, why := rank(d); r >= 0 && r < bestRank {
			best, bestRank, bestWhy = &ds[i], r, why
		}
	}
	if best == nil {
		return nil
	}
	return &domain.KRNext{
		DossierID: best.ID, Goal: best.Intent.Goal, State: best.State, Why: bestWhy,
		WaitingOn: best.WaitingOn, BlockedBy: blockedBy[best.ID],
	}
}

// objectiveStatus computes an open Objective's display status (SPEC §2.6, §5.2 item 3): done when
// it holds at least one Key Result and every one is achieved (closed by a human); in_progress when
// any of its Key Results has a dossier open, running, or delivered; idle when nothing is in flight
// but at least one non-cancelled dossier exists (work landed, no KR closed yet); next when nothing
// is in flight and no non-cancelled dossier exists, including Key Results with zero dossiers. A
// closed Objective is archived regardless of its Key Results.
func objectiveStatus(obj domain.Objective, krs []domain.KeyResult, dossiersByKR map[domain.ID][]domain.Dossier) domain.ObjectiveStatus {
	if obj.Closed {
		return domain.ObjectiveArchived
	}
	if len(krs) > 0 {
		allAchieved := true
		for _, kr := range krs {
			if !kr.Closed {
				allAchieved = false
				break
			}
		}
		if allAchieved {
			return domain.ObjectiveDone
		}
	}
	hasNonCancelled := false
	for _, kr := range krs {
		for _, d := range dossiersByKR[kr.ID] {
			if d.State == domain.DossierOpen || d.State == domain.DossierRunning || d.State == domain.DossierDelivered {
				return domain.ObjectiveInProgress
			}
			if d.State != domain.DossierCancelled {
				hasNonCancelled = true
			}
		}
	}
	if hasNonCancelled {
		return domain.ObjectiveIdle
	}
	return domain.ObjectiveNext
}

func betterPath(a, b []domain.ID) bool {
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return slices.Compare(a, b) < 0
}

// computeCriticalPath returns the longest unconfirmed dependency chain (upstream -> downstream).
func computeCriticalPath(dossiers []domain.Dossier, byID map[domain.ID]domain.Dossier) []domain.ID {
	memo := make(map[domain.ID][]domain.ID, len(dossiers))
	visiting := make(map[domain.ID]bool)
	var longestEndingAt func(id domain.ID) []domain.ID
	longestEndingAt = func(id domain.ID) []domain.ID {
		if path, ok := memo[id]; ok {
			return path
		}
		if visiting[id] {
			return nil
		}
		visiting[id] = true
		var bestPrefix []domain.ID
		for _, depID := range domain.OrderedIDs(byID[id].DependsOn) {
			if dep, ok := byID[depID]; !ok || domain.TerminalState(dep.State) {
				continue
			}
			cand := longestEndingAt(depID)
			if len(cand) > 0 && (len(bestPrefix) == 0 || betterPath(cand, bestPrefix)) {
				bestPrefix = cand
			}
		}
		delete(visiting, id)
		path := append(slices.Clone(bestPrefix), id)
		memo[id] = path
		return path
	}

	var best []domain.ID
	for _, d := range dossiers {
		if domain.TerminalState(d.State) {
			continue
		}
		cand := longestEndingAt(d.ID)
		if len(best) == 0 || betterPath(cand, best) {
			best = cand
		}
	}
	return domain.NonNilSlice(best)
}

// buildWaitChains traces every waiting non-terminal dossier along its deepest blocking dependency chain.
func buildWaitChains(dossiers []domain.Dossier, byID map[domain.ID]domain.Dossier, blockedBy map[domain.ID][]domain.ID) []domain.WaitChain {
	chains := []domain.WaitChain{}
	for _, d := range dossiers {
		if domain.TerminalState(d.State) || (d.WaitingOn == domain.WaitNone && d.State != domain.DossierParked) {
			continue
		}
		trace := deepestBlockerChain(d.ID, blockedBy, map[domain.ID]bool{})
		rootID := trace[len(trace)-1]
		rootState := "missing"
		rootWait := domain.WaitNone
		if root, ok := byID[rootID]; ok {
			rootState = string(root.State)
			rootWait = root.WaitingOn
		}
		chains = append(chains, domain.WaitChain{
			DossierID:   d.ID,
			Chain:       trace,
			RootBlocker: rootID,
			RootState:   rootState,
			RootWait:    rootWait,
		})
	}
	return chains
}

func deepestBlockerChain(id domain.ID, blockedBy map[domain.ID][]domain.ID, seen map[domain.ID]bool) []domain.ID {
	seen[id] = true
	defer delete(seen, id)
	var bestTail []domain.ID
	for _, blockerID := range blockedBy[id] {
		if seen[blockerID] {
			continue
		}
		cand := deepestBlockerChain(blockerID, blockedBy, seen)
		if len(bestTail) == 0 || betterPath(cand, bestTail) {
			bestTail = cand
		}
	}
	return append([]domain.ID{id}, bestTail...)
}
