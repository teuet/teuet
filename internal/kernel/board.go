package kernel

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/dispatch"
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
		if slices.ContainsFunc(w.members, func(m domain.TeamMember) bool { return m.ID == member }) {
			board.ReaderHasItems = new(slices.ContainsFunc(dossiers, func(d domain.Dossier) bool {
				return d.Owner == member && !isJoinTrial(d)
			}))
		}
		accountForItemNumbers(&board, w.dossiers)
		board.Status = statusLines(w, member)
		markSupervised(&board)
		board.People = peopleLines(w)
		attachOverviewRisk(&board)
		retired, err := dispatch.RetiredNodes(ctx, r)
		if err != nil {
			return domain.BoardView{}, err
		}
		pools, err := s.poolReadings(ctx, r, w.asOf)
		if err != nil {
			return domain.BoardView{}, err
		}
		quota, err := quotaRunwayLines(ctx, r, dispatch.ActivePools(pools, retired), w.runs, w.asOf)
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

// byCreation is the one order of objectives on the board: as created, whatever their state,
// so no objective moves when work starts, lands or is closed.
func byCreation(a, b domain.BoardLane) int {
	return cmp.Or(a.Objective.CreatedAt.Compare(b.Objective.CreatedAt), cmp.Compare(a.Objective.Ordinal, b.Objective.Ordinal), cmp.Compare(a.Objective.ID, b.Objective.ID))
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

// The headline speaks for the item, including when several holds compete.
func displayState(h domain.CellHeadline) string {
	switch h.Kind {
	case "cancelled":
		return ""
	case "landed":
		return "landed"
	case "parked":
		return "queued"
	case "needs":
		return "person"
	case "running":
		return "running"
	}
	if h.WaitingOn == domain.WaitDeps || h.Kind == "waitingOn" {
		return "blocked"
	}
	return "queued"
}

func addCounts(a, b domain.BoardCounts) domain.BoardCounts {
	return domain.BoardCounts{
		Running: a.Running + b.Running, Person: a.Person + b.Person,
		Blocked: a.Blocked + b.Blocked, Queued: a.Queued + b.Queued, Landed: a.Landed + b.Landed,
	}
}

// firstRows is the minimum number shown when the scope allows it.
const firstRows = 8

func displayOrder(kr *domain.BoardKR) {
	// Rows already break ties by natural handle and ID. Sort pointers to keep that contract.
	rows := make([]*domain.BoardCell, 0, kr.Tree.Scope)
	for i := range kr.Rows {
		c := &kr.Rows[i]
		switch c.DisplayState {
		case "running":
			kr.Counts.Running++
		case "person":
			kr.Counts.Person++
		case "blocked":
			kr.Counts.Blocked++
		case "queued":
			kr.Counts.Queued++
		case "landed":
			kr.Counts.Landed++
		default:
			continue
		}
		rows = append(rows, c)
	}
	order := []string{"running", "person", "blocked", "queued", "landed"}
	changed := func(c *domain.BoardCell) time.Time {
		if c.ChangedAt == nil {
			return time.Time{}
		}
		return *c.ChangedAt
	}
	slices.SortStableFunc(rows, func(a, b *domain.BoardCell) int {
		if a.DisplayState != b.DisplayState {
			return cmp.Compare(slices.Index(order, a.DisplayState), slices.Index(order, b.DisplayState))
		}
		return changed(b).Compare(changed(a))
	})
	first := max(firstRows, kr.Counts.Running)
	for i, c := range rows {
		c.First = i < first
		c.DisplayRank = i + 1
	}
	if kr.Counts.Running > 0 && rows[0].ChangedAt == nil {
		kr.LatestRunningUnavailable = "changed_at_missing"
	} else if kr.Counts.Running > 0 {
		kr.LatestRunning = rows[0].DossierID
	}
}

func boardWorker(run domain.Run) *domain.BoardWorker {
	return &domain.BoardWorker{
		NodeID: run.NodeID, Runtime: run.Runtime, Model: run.Model, ModelTier: run.ModelTier, Effort: run.Effort, Role: run.Role,
	}
}

// The worker and lease must belong to the stage named by the headline.
func runningDetails(c *domain.BoardCell, f *dossierFacts) {
	c.RunningSince = &domain.Reading[time.Time]{Unavailable: "lease_time_missing"}
	run, ok := primaryActiveRun(f.present().runs)
	if !ok || runStage(run.Role) != c.Headline.Stage {
		c.Worker = nil
		c.WorkerUnavailable = "active_run_missing"
		c.ModelUnavailable = c.WorkerUnavailable
		return
	}
	c.Worker = boardWorker(run)
	if run.NodeID == "" {
		c.WorkerUnavailable = "node_missing"
	}
	if run.Model == nil || *run.Model == "" {
		c.ModelUnavailable = "model_missing"
	}
	if run.LeasedAt != nil && !run.LeasedAt.IsZero() {
		c.RunningSince = &domain.Reading[time.Time]{Value: run.LeasedAt}
	}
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
		workers[*run.DossierID] = boardWorker(run)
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
			cell.DisplayState = displayState(cell.Headline)
			if cell.DisplayState == "running" {
				runningDetails(&cell, f)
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
			displayOrder(&kr)
			kr.DifferenceUnavailable = differenceReason(prog.KeyResult.Plan)
			lane.Counts = addCounts(lane.Counts, kr.Counts)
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
		lane.DifferenceUnavailable = differenceReason(obj.Objective.Plan)
		return lane
	}
	fleet := make([]domain.BoardStageCount, len(boardStages))
	for i, st := range boardStages {
		fleet[i].State = st
	}
	// Lanes hold every Objective, closed ones included, which count in no total. A closed Objective
	// with no dossier under any Key Result is an empty planning shell (SPEC §2.6): `teuet okr prune`
	// is the real fix, and the board leaves it out meanwhile.
	lanes := make([]domain.BoardLane, 0, len(goals.Objectives)+len(goals.Closed))
	for _, obj := range slices.Concat(goals.Objectives, goals.Closed) {
		lane := buildLane(obj)
		if !obj.Objective.Closed {
			for i := range fleet {
				fleet[i].Count += lane.Stages[i].Count
			}
		} else if !laneHasDossiers(lane) {
			continue
		}
		lanes = append(lanes, lane)
	}
	slices.SortFunc(lanes, byCreation)
	board := domain.BoardView{
		ContractVersion: domain.ReadContractVersion, AsOf: goals.AsOf, Stages: fleet, Lanes: lanes,
		ClosedObjectives: len(goals.Closed), Archived: []domain.BoardLane{},
	}
	if rows := rowsKR[domain.UnfiledKR]; len(rows) > 0 {
		board.Unfiled = new(buildLane(domain.ObjectiveProgress{
			Objective:  domain.Objective{ID: unfiledObjective, Title: "Unfiled"},
			KeyResults: []domain.KRProgress{{KeyResult: domain.KeyResult{ID: domain.UnfiledKR, Title: "Unfiled"}}},
		}))
	}
	boardPlan(&board)
	board.Holds = boardHolds(goals, facts)
	board.Overview = buildBoardOverview(board.Lanes, board.Unfiled)
	return board
}

func differenceReason(plan *domain.GoalPlan) string {
	if plan == nil {
		return "plan_missing"
	}
	if plan.Difference != nil {
		return ""
	}
	return cmp.Or(plan.Expected.Unavailable, plan.Reached.Unavailable, "difference_missing")
}

// Only objectives share a unit (closed KRs). Each included objective has
// equal weight in the elapsed share, even when its target differs.
func boardPlan(board *domain.BoardView) {
	var reached, target, expected, deficit float64
	var timed, covered []domain.Reading[float64]
	current := true
	for _, lane := range board.Lanes {
		if lane.Objective.Closed {
			continue
		}
		board.Counts = addCounts(board.Counts, lane.Counts)
		p := lane.Objective.Plan
		if p == nil {
			timed = append(timed, unknown("plan_missing"))
			continue
		}
		timed = append(timed, p.TimeShare)
		if p.Expected.Value == nil {
			continue
		}
		covered = append(covered, p.TimeShare)
		current = current && p.Behind != nil
		expected += *p.Expected.Value
		if p.Reached.Value == nil {
			board.Plan.Reached = p.Reached
		} else {
			reached += *p.Reached.Value
		}
		if p.Target.Value == nil {
			board.Plan.Target = p.Target
		} else {
			target += *p.Target.Value
		}
		if p.Behind != nil && *p.Behind && p.Difference != nil && *p.Difference < deficit {
			deficit = *p.Difference
			board.FurthestBehind = lane.Objective.ID
		}
	}
	if board.Unfiled != nil {
		board.Counts = addCounts(board.Counts, board.Unfiled.Counts)
	}
	p := &board.Plan
	board.ExpectedObjectives = len(covered)
	if len(covered) == 0 {
		missing := unknown("no_expected_objectives")
		p.Reached, p.Target, p.Expected = missing, missing, missing
		p.TimeShare = elapsedShare(timed)
	} else {
		p.Expected = known(expected)
		if p.Reached.Unavailable == "" {
			p.Reached = known(reached)
			p.Difference = new(reached - expected)
			if current {
				p.Behind = new(reached < expected)
			}
		}
		if p.Target.Unavailable == "" {
			p.Target = known(target)
		}
		p.TimeShare = elapsedShare(covered)
	}
	board.DifferenceUnavailable = differenceReason(p)
}

func elapsedShare(shares []domain.Reading[float64]) domain.Reading[float64] {
	if len(shares) == 0 {
		return unknown("no_open_objectives")
	}
	var sum float64
	for _, share := range shares {
		if share.Value == nil {
			return share
		}
		sum += *share.Value
	}
	return known(sum / float64(len(shares)))
}

// BlockedBy already excludes dependencies that have released the item. Use IDs
// so an unfiled handle or a missing source cannot link to a different item.
func boardHolds(goals domain.GoalsView, facts map[domain.ID]*dossierFacts) []domain.BoardHold {
	closed := map[domain.ID]bool{}
	for _, obj := range goals.Closed {
		closed[obj.Objective.ID] = true
	}
	items := make(map[domain.ID]domain.BoardItem, len(goals.DAG))
	for _, n := range goals.DAG {
		items[n.DossierID] = domain.BoardItem{DossierID: n.DossierID, KRID: n.KRID}
	}
	holds := []domain.BoardHold{}
	index := map[domain.ID]int{}
	for _, n := range goals.DAG {
		if closed[n.ObjectiveID] || domain.TerminalState(n.State) || n.State == domain.DossierParked {
			continue
		}
		for _, id := range n.BlockedBy {
			i, ok := index[id]
			if !ok {
				i = len(holds)
				index[id] = i
				from, found := items[id]
				if !found {
					from = domain.BoardItem{DossierID: id, KRUnavailable: "item_missing"}
				}
				age := unknown("changed_at_missing")
				if f := facts[id]; f != nil && !f.changedAt.IsZero() {
					if f.changedAt.After(goals.AsOf) {
						age = unknown("changed_at_in_future")
					} else {
						age = known(goals.AsOf.Sub(f.changedAt).Seconds())
					}
				}
				holds = append(holds, domain.BoardHold{From: from, StandingSeconds: age})
			}
			h := &holds[i]
			h.To = append(h.To, items[n.DossierID])
			h.Count++
		}
	}
	return holds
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

func buildBoardOverview(lanes []domain.BoardLane, unfiled *domain.BoardLane) *domain.BoardOverview {
	allStages := make(map[domain.PipelineStage]int, len(overviewStages))
	for _, st := range overviewStages {
		allStages[st] = 0
	}
	var totalReached, totalTarget float64
	behindCount := 0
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
		if lane.Objective.Closed {
			continue
		}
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
			if lane.Objective.Plan.Behind != nil && *lane.Objective.Plan.Behind {
				behindCount++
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
	if len(objectives) == 0 && topBlocker == nil {
		return nil
	}
	return &domain.BoardOverview{
		All: domain.OverviewRow{
			Reached: totalReached,
			Target:  totalTarget,
			Stages:  allStages,
			Peak:    peakOverviewStage(allStages),
		},
		Objectives:  objectives,
		BehindCount: behindCount,
		TopBlocker:  topBlocker,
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
	for _, lane := range board.Lanes {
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
