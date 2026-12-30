package kernel

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// markSupervised repeats on the cells which waiting items the reader's supervisor settles.
func markSupervised(board *domain.BoardView) {
	supervised := map[domain.ID]bool{}
	for _, line := range board.Status {
		supervised[line.DossierID] = line.Group == domain.StatusSupervisor
	}
	for _, lane := range board.Lanes {
		for _, kr := range lane.KeyResults {
			for i := range kr.Rows {
				kr.Rows[i].Headline.WithSupervisor = kr.Rows[i].NeedsHuman && supervised[kr.Rows[i].DossierID]
			}
		}
	}
}

// BoardView projects the Goals tree onto the real dossier lifecycle: per objective and KR, each dossier is a cell in
// its state stage, grouped by what it waits on, and a dossier with an active run carries the worker executing it (K4).
func (s *service) BoardView(ctx context.Context, member domain.ID) (domain.BoardView, error) {
	board, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.BoardView, error) {
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return domain.BoardView{}, err
		}
		w, err := s.readLiveWork(ctx, r, utc(s.clock.Now()), dossiers)
		if err != nil {
			return domain.BoardView{}, err
		}
		w.goals, err = loadGoals(ctx, r, dossiers, w.open, nil, w.asOf)
		if err != nil {
			return domain.BoardView{}, err
		}
		w.titles = dagTitles(w.goals.DAG)
		if err := w.finishedPipelines(ctx, r); err != nil {
			return domain.BoardView{}, err
		}
		if err := loadKROutlook(ctx, r, &w.goals, w.dossiers); err != nil {
			return domain.BoardView{}, err
		}
		board := buildBoardView(w.goals, w.runs, w.facts)
		accountForItemNumbers(&board, w.dossiers)
		board.Status = statusLines(w, member)
		markSupervised(&board)
		board.People = peopleLines(w)
		attachOverviewRisk(&board)
		retired, err := retiredNodes(ctx, r)
		if err != nil {
			return domain.BoardView{}, err
		}
		pools, err := s.poolReadings(ctx, r, w.asOf)
		if err != nil {
			return domain.BoardView{}, err
		}
		quota, err := quotaRunwayLines(ctx, r, activeNodePools(pools, retired), w.runs, w.asOf)
		if err != nil {
			return domain.BoardView{}, err
		}
		board.Status = append(board.Status, quota...)
		known, err := loadKnownPage(ctx, r)
		if err != nil {
			return domain.BoardView{}, err
		}
		if len(known.Entries) > 0 {
			board.Known = &known
		}
		return board, nil
	})
	s.explain(ctx, board.Status)
	return board, err
}

// boardStages is the board axis: the lifecycle states that hold cells, in order. Cancelled holds none (KRProgress counts it).
// A stage is a state a dossier is in, never a kind of work: a new column needs a new dossier state.
var boardStages = []domain.DossierState{domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered, domain.DossierConfirmed, domain.DossierParked}

// waitRank orders the groups of a stage: waits on people first, then unblocked, then waits on infrastructure.
func waitRank(w domain.WaitingOn) int {
	switch w {
	case domain.WaitHuman:
		return 0
	case domain.WaitL3:
		return 1
	case domain.WaitL2:
		return 2
	case domain.WaitNone:
		return 3
	case domain.WaitDeps:
		return 4
	case domain.WaitNode:
		return 5
	case domain.WaitQuota:
		return 6
	case domain.WaitBudget:
		return 7
	}
	return 8
}

// naturalCompare orders handles so W2 sorts before W10; an empty handle sorts last.
func naturalCompare(a, b string) int {
	if a == "" || b == "" {
		return cmp.Compare(len(b), len(a)) // empty last
	}
	for a != "" && b != "" {
		da, db := unicode.IsDigit(rune(a[0])), unicode.IsDigit(rune(b[0]))
		if da != db {
			return cmp.Compare(a[0], b[0])
		}
		na := strings.IndexFunc(a, func(r rune) bool { return unicode.IsDigit(r) != da })
		nb := strings.IndexFunc(b, func(r rune) bool { return unicode.IsDigit(r) != db })
		if na < 0 {
			na = len(a)
		}
		if nb < 0 {
			nb = len(b)
		}
		ra, rb := a[:na], b[:nb]
		if da {
			ra, rb = strings.TrimLeft(ra, "0"), strings.TrimLeft(rb, "0")
			if c := cmp.Compare(len(ra), len(rb)); c != 0 {
				return c
			}
		}
		if c := strings.Compare(ra, rb); c != 0 {
			return c
		}
		a, b = a[na:], b[nb:]
	}
	return cmp.Compare(len(a), len(b))
}

// cellOrder puts critical-path cells first, then handle order; the dossier id breaks ties so the order is total (K2).
func cellOrder(a, b domain.BoardCell) int {
	if a.OnCriticalPath != b.OnCriticalPath {
		if a.OnCriticalPath {
			return -1
		}
		return 1
	}
	return cmp.Or(naturalCompare(a.Handle, b.Handle), cmp.Compare(a.DossierID, b.DossierID))
}

// boardStage partitions one stage's cells into waiting_on groups, in group then cell order.
func boardStage(state domain.DossierState, cells []domain.BoardCell) domain.BoardStage {
	slices.SortFunc(cells, func(a, b domain.BoardCell) int {
		return cmp.Or(cmp.Compare(waitRank(a.WaitingOn), waitRank(b.WaitingOn)), cmp.Compare(a.WaitingOn, b.WaitingOn), cellOrder(a, b))
	})
	stage := domain.BoardStage{State: state, Count: len(cells), Groups: []domain.BoardGroup{}}
	for _, c := range cells {
		if n := len(stage.Groups); n == 0 || stage.Groups[n-1].WaitingOn != c.WaitingOn {
			stage.Groups = append(stage.Groups, domain.BoardGroup{WaitingOn: c.WaitingOn, Cells: []domain.BoardCell{}})
		}
		g := &stage.Groups[len(stage.Groups)-1]
		g.Cells = append(g.Cells, c)
		g.Count++
	}
	return stage
}

// statusRank orders Board lanes the same way Goals groups them: in progress, idle, next, done
// (SPEC §5.2 item 3). Archived objectives never reach a lane (goals.Objectives excludes them);
// they go to BoardView.Archived.
func statusRank(s domain.ObjectiveStatus) int {
	switch s {
	case domain.ObjectiveInProgress:
		return 0
	case domain.ObjectiveIdle:
		return 1
	case domain.ObjectiveNext:
		return 2
	default:
		return 3
	}
}

// laneHasDossiers reports whether any Key Result in lane has ever held a dossier, cancelled
// included (KRProgress.TotalDossiers), so an empty planning shell never counts as having one.
func laneHasDossiers(lane domain.BoardLane) bool {
	for _, kr := range lane.KeyResults {
		if kr.Progress.TotalDossiers > 0 {
			return true
		}
	}
	return false
}

// krState derives a Key Result's display state (SPEC §2.6, §5.2 item 1). First match wins.
func krState(kr domain.KeyResult, tree domain.TreeProgress) domain.KRState {
	switch {
	case kr.Closed:
		return domain.KRAchieved
	case kr.Paused:
		return domain.KRPaused
	case tree.Scope == 0:
		return domain.KRNoWork
	case tree.Landed == tree.Scope:
		return domain.KRLandedOpen
	default:
		return domain.KRInProgress
	}
}

// addOutcome tallies one KR's state into its lane's Outcome (SPEC §5.2 item 2).
func addOutcome(o domain.TreeOutcome, state domain.KRState) domain.TreeOutcome {
	o.KRs++
	switch state {
	case domain.KRAchieved:
		o.Achieved++
	case domain.KRPaused:
		o.Paused++
	case domain.KRNoWork:
		o.NoWork++
	case domain.KRLandedOpen:
		o.LandedOpen++
	case domain.KRInProgress:
		o.InProgress++
	}
	return o
}

func buildBoardView(goals domain.GoalsView, runs []domain.Run, facts map[domain.ID]*dossierFacts) domain.BoardView {
	// The earliest-started active run speaks for a dossier; shadow runs execute nothing.
	active := activeRuns(runs)
	slices.SortFunc(active, func(a, b domain.Run) int {
		return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID))
	})
	workers := make(map[domain.ID]*domain.BoardWorker, len(active))
	for _, run := range active {
		if run.DossierID == nil || run.Kind == domain.KindShadow || workers[*run.DossierID] != nil {
			continue
		}
		workers[*run.DossierID] = &domain.BoardWorker{
			NodeID: run.NodeID, Runtime: run.Runtime, Model: run.Model, ModelTier: run.ModelTier, Effort: run.Effort, Role: run.Role,
		}
	}

	handles := make(map[domain.ID]string, len(goals.DAG))
	nodesKR := make(map[domain.ID][]domain.DAGNode)
	for _, n := range goals.DAG {
		handles[n.DossierID] = n.Handle
		nodesKR[n.KRID] = append(nodesKR[n.KRID], n)
	}
	byKR := make(map[domain.ID]map[domain.DossierState][]domain.BoardCell)
	rowsKR := make(map[domain.ID][]domain.BoardCell)
	titles := dagTitles(goals.DAG)
	for krID, nodes := range nodesKR {
		for _, n := range nodes {
			cell := domain.BoardCell{
				DossierID: n.DossierID, Handle: n.Handle, Label: n.Handle[strings.LastIndex(n.Handle, ".")+1:],
				Goal: n.Goal, State: n.State, WaitingOn: n.WaitingOn, ComplexityTier: n.ComplexityTier, OnCriticalPath: n.OnCriticalPath,
				Title: titles[n.DossierID], Deadline: n.Deadline,
			}
			f := facts[n.DossierID]
			wait := n.WaitingOn
			if f != nil && f.wait != nil && f.wait.WaitingOn != "" {
				wait = f.wait.WaitingOn
			}
			var ret *domain.RoundReturn
			if f != nil {
				ret = f.openReturn()
			}
			cell.Pipeline = pipeline(n.State, wait, f)
			cell.NeedsHuman = needsHuman(n.State, wait)
			cell.Headline = headline(n.State, cell.Pipeline, wait, n.BlockedBy, handles, f)
			if cell.NeedsHuman && f != nil && f.wait != nil {
				cell.Headline.WaitingFor = f.wait.For
			}
			if f != nil {
				cell.Outcome = f.outcome
				if !f.changedAt.IsZero() {
					cell.ChangedAt = &f.changedAt
				}
				if mw := f.mergeWait; mw != nil {
					id := mw.Detail.Ref
					cell.Headline = domain.CellHeadline{
						Stage: domain.StageMerge, Status: domain.PipelinePending, Kind: "waiting", Since: mw.Since,
						WaitingOn: mw.WaitingOn, BlockedBy: []string{}, MergeWait: new(cmp.Or(titles[id], string(id))),
						Return: ret,
					}
				}
			}
			if cell.Label == "" {
				cell.Label = string(n.DossierID)
			}
			if n.State == domain.DossierRunning || n.State == domain.DossierDelivered {
				cell.Worker = workers[n.DossierID]
			}
			if byKR[krID] == nil {
				byKR[krID] = make(map[domain.DossierState][]domain.BoardCell)
			}
			byKR[krID][n.State] = append(byKR[krID][n.State], cell)
			rowsKR[krID] = append(rowsKR[krID], cell)
		}
	}
	for _, rows := range rowsKR {
		slices.SortFunc(rows, func(a, b domain.BoardCell) int { // a KR lists its work items W1, W2, … however they run
			return cmp.Or(naturalCompare(a.Handle, b.Handle), cmp.Compare(a.DossierID, b.DossierID))
		})
	}

	buildLane := func(obj domain.ObjectiveProgress) domain.BoardLane {
		lane := domain.BoardLane{Objective: obj.Objective, Status: obj.Status, Stages: make([]domain.BoardStageCount, len(boardStages)), KeyResults: make([]domain.BoardKR, 0, len(obj.KeyResults))}
		for i, st := range boardStages {
			lane.Stages[i].State = st
		}
		for _, prog := range obj.KeyResults {
			kr := domain.BoardKR{Progress: prog, Stages: make([]domain.BoardStage, len(boardStages)), Rows: append([]domain.BoardCell{}, rowsKR[prog.KeyResult.ID]...)}
			kr.Tree = treeProgress(kr.Rows, goals.AsOf)
			kr.State = krState(prog.KeyResult, kr.Tree)
			lane.Progress = addProgress(lane.Progress, kr.Tree)
			lane.Outcome = addOutcome(lane.Outcome, kr.State)
			for i, st := range boardStages {
				kr.Stages[i] = boardStage(st, byKR[prog.KeyResult.ID][st])
				lane.Stages[i].Count += kr.Stages[i].Count
			}
			lane.KeyResults = append(lane.KeyResults, kr)
		}
		lane.Progress.Ratio = progressRatio(lane.Progress, goals.AsOf)
		return lane
	}
	fleet := make([]domain.BoardStageCount, len(boardStages))
	for i, st := range boardStages {
		fleet[i].State = st
	}
	lanes := make([]domain.BoardLane, 0, len(goals.Objectives))
	for _, obj := range goals.Objectives {
		lane := buildLane(obj)
		for i := range fleet {
			fleet[i].Count += lane.Stages[i].Count
		}
		lanes = append(lanes, lane)
	}
	// A closed Objective with no dossier under any of its Key Results is an empty planning shell
	// (SPEC §2.6): `teuet okr prune` is the real fix, but the Archived scope never shows one
	// either way, defensively, so a forgotten shell never clutters it while it waits to be pruned.
	archived := make([]domain.BoardLane, 0, len(goals.Closed))
	for _, obj := range goals.Closed {
		lane := buildLane(obj)
		if laneHasDossiers(lane) {
			archived = append(archived, lane)
		}
	}
	// Lanes keep a stable order — status, then priority, then handle number — however work moves.
	slices.SortStableFunc(lanes, func(a, b domain.BoardLane) int {
		return cmp.Or(cmp.Compare(statusRank(a.Status), statusRank(b.Status)), cmp.Compare(a.Objective.Priority, b.Objective.Priority), cmp.Compare(a.Objective.Ordinal, b.Objective.Ordinal))
	})
	board := domain.BoardView{
		ContractVersion: domain.ReadContractVersion, AsOf: goals.AsOf, Stages: fleet, Lanes: lanes, Archived: archived,
	}
	if rows := rowsKR[domain.UnfiledKR]; len(rows) > 0 {
		board.Unfiled = new(buildLane(domain.ObjectiveProgress{
			Objective:  domain.Objective{ID: unfiledObjective, Title: "Unfiled"},
			KeyResults: []domain.KRProgress{{KeyResult: domain.KeyResult{ID: domain.UnfiledKR, Title: "Unfiled"}}},
		}))
	}
	board.Overview = buildBoardOverview(board.Lanes, board.Unfiled, nil)
	return board
}

var overviewStages = []domain.PipelineStage{
	domain.StageWork, domain.StageVerify, domain.StageReview,
	domain.StageAudit, domain.StageMerge, domain.StageConfirm,
}

func peakOverviewStage(counts map[domain.PipelineStage]int) *domain.OverviewStage {
	var best *domain.OverviewStage
	for _, st := range overviewStages {
		if n := counts[st]; n > 0 && (best == nil || n > best.Count) {
			best = &domain.OverviewStage{Stage: st, Count: n}
		}
	}
	return best
}

func buildBoardOverview(lanes []domain.BoardLane, unfiled *domain.BoardLane, people []domain.PersonStatus) *domain.BoardOverview {
	allStages := make(map[domain.PipelineStage]int, len(overviewStages))
	for _, st := range overviewStages {
		allStages[st] = 0
	}
	var totalReached, totalTarget float64
	objectives := make([]domain.OverviewRow, 0, len(lanes))
	blockers := map[string]int{}
	countBlockers := func(lane domain.BoardLane) {
		for _, kr := range lane.KeyResults {
			for _, c := range kr.Rows {
				if c.State == domain.DossierConfirmed || c.State == domain.DossierCancelled {
					continue
				}
				for _, h := range c.Headline.BlockedBy {
					blockers[h]++
				}
			}
		}
	}
	for _, lane := range lanes {
		stages := make(map[domain.PipelineStage]int, len(overviewStages))
		for _, st := range overviewStages {
			stages[st] = 0
		}
		for _, kr := range lane.KeyResults {
			for _, c := range kr.Rows {
				if c.State == domain.DossierConfirmed || c.State == domain.DossierCancelled || c.State == domain.DossierParked {
					continue
				}
				if _, ok := stages[c.Headline.Stage]; ok {
					stages[c.Headline.Stage]++
				}
			}
		}
		for _, st := range overviewStages {
			allStages[st] += stages[st]
		}
		reached := float64(lane.Outcome.Achieved)
		target := float64(lane.Outcome.KRs)
		if lane.Objective.Plan != nil {
			if lane.Objective.Plan.Reached.Value != nil {
				reached = *lane.Objective.Plan.Reached.Value
			}
			if lane.Objective.Plan.Target.Value != nil {
				target = *lane.Objective.Plan.Target.Value
			}
		}
		totalReached += reached
		totalTarget += target
		objectives = append(objectives, domain.OverviewRow{
			ObjectiveID: lane.Objective.ID,
			Reached:     reached,
			Target:      target,
			Stages:      stages,
			Peak:        peakOverviewStage(stages),
		})
		countBlockers(lane)
	}
	if unfiled != nil {
		countBlockers(*unfiled)
	}
	var topBlocker *domain.OverviewBlocker
	for handle, n := range blockers {
		if topBlocker == nil || n > topBlocker.Count || (n == topBlocker.Count && handle < topBlocker.Handle) {
			topBlocker = &domain.OverviewBlocker{Handle: handle, Count: n}
		}
	}
	var atRisk []string
	for _, p := range people {
		if p.AtRisk {
			atRisk = append(atRisk, string(p.Member))
		}
	}
	if len(objectives) == 0 && topBlocker == nil && len(atRisk) == 0 {
		return nil
	}
	return &domain.BoardOverview{
		All: domain.OverviewRow{
			Reached: totalReached,
			Target:  totalTarget,
			Stages:  allStages,
			Peak:    peakOverviewStage(allStages),
		},
		Objectives: objectives,
		TopBlocker: topBlocker,
		AtRisk:     atRisk,
	}
}

func attachOverviewRisk(board *domain.BoardView) {
	var atRisk []string
	for _, p := range board.People {
		if p.AtRisk {
			atRisk = append(atRisk, string(p.Member))
		}
	}
	if len(atRisk) == 0 {
		return
	}
	if board.Overview == nil {
		board.Overview = &domain.BoardOverview{}
	}
	board.Overview.AtRisk = atRisk
}

// Folded dossiers keep their numbers even though their attempts appear under another row.
func accountForItemNumbers(board *domain.BoardView, dossiers []domain.Dossier) {
	type numbers struct {
		used    map[int]bool
		highest int
		folded  []string
	}
	byKR := map[domain.ID]*numbers{}
	for _, d := range dossiers {
		if d.Ordinal <= 0 {
			continue
		}
		n := byKR[d.KRID]
		if n == nil {
			n = &numbers{used: map[int]bool{}}
			byKR[d.KRID] = n
		}
		n.used[d.Ordinal] = true
		n.highest = max(n.highest, d.Ordinal)
		if d.FoldedInto != nil {
			n.folded = append(n.folded, "W"+strconv.Itoa(d.Ordinal))
		}
	}
	for _, lanes := range [][]domain.BoardLane{board.Lanes, board.Archived} {
		for _, lane := range lanes {
			for i := range lane.KeyResults {
				kr := &lane.KeyResults[i]
				if n := byKR[kr.Progress.KeyResult.ID]; n != nil {
					slices.SortFunc(n.folded, naturalCompare)
					kr.FoldedHandles = n.folded
					kr.MissingNumbers = n.highest - len(n.used)
				}
			}
		}
	}
}
