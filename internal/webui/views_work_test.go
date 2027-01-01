package webui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/cdp"
	"github.com/teuet/teuet/internal/webui"
)

// ---- shared board fixture (also used by views_actions_test.go) ----------------------------------------------

var boardStates = []domain.DossierState{domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered, domain.DossierConfirmed, domain.DossierParked}

// krSpec is one Key Result: cell counts per board state, in axis order.
type krSpec struct {
	id, title string
	counts    [5]int
}

// boardFixture builds what the kernel emits: ordered stage axis, objective rollups, every KR carrying every stage,
// cells partitioned by waiting_on (human first, then none, then infra).
func boardFixture(objectives [][]krSpec) domain.BoardView {
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	tier := domain.ComplexityM
	model := "opus"
	fleet := make([]domain.BoardStageCount, len(boardStates))
	for i, s := range boardStates {
		fleet[i].State = s
	}
	view := domain.BoardView{ContractVersion: domain.ReadContractVersion, AsOf: at, Stages: fleet}
	for oi, krs := range objectives {
		lane := domain.BoardLane{Objective: domain.Objective{ID: domain.ID(fmt.Sprintf("o%d", oi+1)), Title: fmt.Sprintf("Objective %d", oi+1), Priority: oi + 1}, Stages: make([]domain.BoardStageCount, len(boardStates))}
		for i, s := range boardStates {
			lane.Stages[i].State = s
		}
		for ki, spec := range krs {
			prog := domain.KRProgress{KeyResult: domain.KeyResult{ID: domain.ID(spec.id), ObjectiveID: lane.Objective.ID, Title: spec.title}}
			kr := domain.BoardKR{Progress: prog}
			n := 0
			for si, state := range boardStates {
				stage := domain.BoardStage{State: state, Count: spec.counts[si], Groups: []domain.BoardGroup{}}
				byWait := map[domain.WaitingOn]*domain.BoardGroup{}
				for _, w := range []domain.WaitingOn{domain.WaitHuman, domain.WaitL2, domain.WaitNone, domain.WaitDeps} {
					byWait[w] = &domain.BoardGroup{WaitingOn: w, Cells: []domain.BoardCell{}}
				}
				for i := 0; i < spec.counts[si]; i++ {
					n++
					handle := fmt.Sprintf("O%d.KR%d.W%d", oi+1, ki+1, n)
					wait := domain.WaitNone
					switch {
					case state == domain.DossierDelivered && i == 0:
						wait = domain.WaitHuman
					case state == domain.DossierDelivered && i == 1:
						wait = domain.WaitL2
					case state == domain.DossierOpen && i == 1:
						wait = domain.WaitDeps
					}
					c := domain.BoardCell{DossierID: domain.ID(fmt.Sprintf("d-%s-%d", spec.id, n)), Handle: handle, Label: fmt.Sprintf("W%d", n),
						Goal: "GOALTEXT of " + handle, State: state, WaitingOn: wait, OnCriticalPath: i == 0 && state == domain.DossierRunning}
					c.ChangedAt = new(at.Add(-time.Duration(n*n) * 7919 * time.Millisecond))
					if i == 0 {
						c.ComplexityTier = &tier
					}
					if state == domain.DossierRunning && i < 2 {
						c.Worker = &domain.BoardWorker{NodeID: "node-1", Runtime: "claude", Model: &model, Role: domain.RunWorker}
					}
					if state == domain.DossierDelivered && wait == domain.WaitL2 {
						c.Worker = &domain.BoardWorker{NodeID: "node-2", Runtime: "codex", Role: domain.RunReviewer}
					}
					c.Pipeline = fixturePipeline(c, i)
					kr.Rows = append(kr.Rows, c)
					g := byWait[wait]
					g.Cells = append(g.Cells, c)
					g.Count++
				}
				for _, w := range []domain.WaitingOn{domain.WaitHuman, domain.WaitL2, domain.WaitNone, domain.WaitDeps} {
					if byWait[w].Count > 0 {
						stage.Groups = append(stage.Groups, *byWait[w])
					}
				}
				kr.Stages = append(kr.Stages, stage)
				lane.Stages[si].Count += stage.Count
				fleet[si].Count += stage.Count
			}
			if ki == 0 && oi == 0 { // a cancelled work item sits in Rows only
				kr.Rows = append(kr.Rows, domain.BoardCell{DossierID: "d-cancelled", Handle: "O1.KR1.W99", Label: "W99", Goal: "GOALTEXT cancelled", State: domain.DossierCancelled, WaitingOn: domain.WaitNone, Pipeline: fixturePipeline(domain.BoardCell{State: domain.DossierCancelled}, 0)})
			}
			p := &kr.Progress
			p.OpenCount, p.RunningCount, p.DeliveredCount, p.ConfirmedCount, p.ParkedCount = spec.counts[0], spec.counts[1], spec.counts[2], spec.counts[3], spec.counts[4]
			p.TotalDossiers = n
			p.Remaining = n - p.ConfirmedCount
			if n == 0 {
				p.ConfirmedRatio = domain.Unavailable[float64]("no_dossiers", at)
			} else {
				p.ConfirmedRatio = domain.Measured(float64(p.ConfirmedCount)/float64(n), at)
			}
			if p.Remaining > 0 {
				first := kr.Stages[1].Groups
				if len(first) > 0 {
					p.Next = &domain.KRNext{DossierID: first[0].Cells[0].DossierID, Goal: first[0].Cells[0].Goal, State: domain.DossierRunning, Why: "running"}
				}
			}
			lane.KeyResults = append(lane.KeyResults, kr)
		}
		view.Lanes = append(view.Lanes, lane)
	}
	return view
}

// fixturePipeline is the six steps the kernel would emit for a cell of this state (the first confirmed cell retried verify).
func fixturePipeline(c domain.BoardCell, i int) []domain.PipelineStep {
	steps := make([]domain.PipelineStep, 0, 6)
	for _, st := range []domain.PipelineStage{domain.StageWork, domain.StageVerify, domain.StageReview, domain.StageAudit, domain.StageMerge, domain.StageConfirm} {
		status, attempts := domain.PipelinePending, 0
		switch c.State {
		case domain.DossierRunning:
			if st == domain.StageWork {
				status, attempts = domain.PipelineRunning, 1
			}
		case domain.DossierDelivered:
			if st == domain.StageWork {
				status, attempts = domain.PipelinePassed, 1
			}
			if st == domain.StageConfirm && c.WaitingOn == domain.WaitHuman {
				status = domain.PipelineWaitingHuman
			}
		case domain.DossierConfirmed:
			status, attempts = domain.PipelinePassed, 1
			if st == domain.StageMerge {
				status, attempts = domain.PipelineSkipped, 0
			}
			if st == domain.StageVerify && i == 0 {
				attempts = 2
			}
		case domain.DossierCancelled:
			status = domain.PipelineSkipped
		}
		steps = append(steps, domain.PipelineStep{Stage: st, Status: status, Attempts: attempts})
	}
	return steps
}

func boardDossier(id string) map[string]any {
	d := map[string]any{"id": id, "handle": "x", "state": "delivered", "waiting_on": "none", "rev": 1, "intent": map[string]any{"goal": "g"}}
	view := map[string]any{"contract_version": domain.ReadContractVersion, "as_of": "2026-12-11T09:00:00Z", "dossier": d,
		"intent_history": []any{}, "attempts": []any{}, "artifact_links": []any{}, "probe_results": []any{}, "verdicts": []any{}, "side_effects": []any{},
		"decisions": []any{}, "asks": []any{}, "conflicts": []any{}, "findings": []any{}, "runs": []any{}, "artifacts": []any{}}
	view["allowed_actions"] = deliveryActions
	if id == "d-kr-a-8" { // a delivered dossier with output
		d["delivery"] = map[string]any{"artifact_sha256": strings.Repeat("ab", 32), "intent_rev": 1, "delivered_at": "2026-12-11T08:00:00Z"}
		view["artifacts"] = []any{map[string]any{"sha256": strings.Repeat("cd", 32), "type": "report", "size": 4321, "secret_scan": "clean"}}
		view["runs"] = []any{map[string]any{"id": "run-1", "role": "worker", "runtime": "claude", "model": "opus", "node_id": "node-1", "outcome": "succeeded", "queued_at": "2026-12-11T07:00:00Z", "ended_at": "2026-12-11T07:30:00Z"}}
	}
	return view
}

// ---- the Work tree fixture ----------------------------------------------------------------------------------

// wItem is one work item of a Work fixture. n overrides its ordinal in the KR (0 = next in line).
type wItem struct {
	state  domain.DossierState
	needs  bool                  // delivered and waiting on a person
	verify domain.PipelineStatus // overrides the Verify cell
	merge  domain.PipelineStatus // overrides the Merge cell
	wait   domain.WaitingOn      // overrides WaitingOn (default none, or human when needs is set)
	title  string
	n      int
	ago    time.Duration // since its last change, 0 when unknown
}

type wKR struct {
	title     string
	items     []wItem
	cancelled int
	closed    bool // the KR is achieved (kr close); State and the achieved chip follow from this, not a later mutation
	paused    bool
}

type wObj struct {
	title string
	krs   []wKR
}

func landed(n int) []wItem {
	items := make([]wItem, n)
	for i := range items {
		items[i] = wItem{state: domain.DossierConfirmed}
	}
	return items
}

func headlineOf(state domain.DossierState, needs bool, steps []domain.PipelineStep, wait domain.WaitingOn) domain.CellHeadline {
	at := len(steps) - 1
	for _, status := range []domain.PipelineStatus{domain.PipelineWaitingHuman, domain.PipelineRunning, domain.PipelineFailed, domain.PipelinePending} {
		for i, s := range steps {
			if s.Status == status {
				at = i
				goto found
			}
		}
	}
found:
	h := domain.CellHeadline{Stage: steps[at].Stage, Status: steps[at].Status, Working: steps[at].Status == domain.PipelineRunning, WaitingOn: wait, BlockedBy: []string{}}
	switch {
	case state == domain.DossierConfirmed:
		h.Kind = "landed"
	case state == domain.DossierCancelled:
		h.Kind = "cancelled"
	case state == domain.DossierParked:
		h.Kind = "parked"
	case needs:
		h.Kind = "needs"
	case h.Status == domain.PipelineRunning:
		h.Kind = "running"
	case h.Status == domain.PipelineFailed:
		h.Kind = "failed"
	case steps[at].OtherVendorThan != "":
		h.Kind = "waitingVendor"
	case wait == domain.WaitQuota:
		h.Kind = "waitingQuota"
	case wait == domain.WaitNode:
		h.Kind = "waitingNode"
	default:
		h.Kind = "waiting"
	}
	return h
}

func addTree(a, b domain.TreeProgress) domain.TreeProgress {
	return domain.TreeProgress{Scope: a.Scope + b.Scope, Landed: a.Landed + b.Landed, Running: a.Running + b.Running, NeedsHuman: a.NeedsHuman + b.NeedsHuman,
		Waiting: a.Waiting + b.Waiting, Parked: a.Parked + b.Parked, Cancelled: a.Cancelled + b.Cancelled, Changed: a.Changed + b.Changed}
}

func withRatio(p domain.TreeProgress, at time.Time) domain.TreeProgress {
	if p.Scope == 0 {
		p.Ratio = domain.Unavailable[float64]("no_scope", at)
	} else {
		p.Ratio = domain.Measured(float64(p.Landed)/float64(p.Scope), at)
	}
	return p
}

// workBoard builds what L0 emits for the Work tree: lanes, KRs, rows in order, the one progress definition and a headline per row.
func addBoardCounts(a, b domain.BoardCounts) domain.BoardCounts {
	return domain.BoardCounts{
		Running: a.Running + b.Running, Person: a.Person + b.Person, Blocked: a.Blocked + b.Blocked,
		Queued: a.Queued + b.Queued, Landed: a.Landed + b.Landed,
	}
}

func workBoard(objs []wObj) domain.BoardView {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	view := domain.BoardView{ContractVersion: domain.ReadContractVersion, AsOf: at}
	for oi, o := range objs {
		oh := fmt.Sprintf("O%d", oi+1)
		lane := domain.BoardLane{
			Objective: domain.Objective{ID: domain.ID(fmt.Sprintf("o%d", oi+1)), Title: o.title, Priority: oi + 1, Handle: domain.Handle{Ordinal: oi + 1, Handle: oh}}}
		for ki, k := range o.krs {
			kh := fmt.Sprintf("%s.KR%d", oh, ki+1)
			kr := domain.BoardKR{Progress: domain.KRProgress{KeyResult: domain.KeyResult{ID: domain.ID(fmt.Sprintf("kr-%d-%d", oi+1, ki+1)), ObjectiveID: lane.Objective.ID, Title: k.title, Paused: k.paused, Closed: k.closed, Handle: domain.Handle{Ordinal: ki + 1, Handle: kh}}}}
			if k.closed {
				closedAt := at.Add(-18 * time.Hour)
				kr.Progress.KeyResult.ClosedAt = &closedAt
			}
			var p domain.TreeProgress
			next := 0
			for i, it := range k.items {
				next++
				if it.n > 0 {
					next = it.n
				}
				handle := fmt.Sprintf("%s.W%d", kh, next)
				wait := domain.WaitNone
				if it.needs {
					wait = domain.WaitHuman
				}
				if it.wait != "" {
					wait = it.wait
				}
				c := domain.BoardCell{DossierID: domain.ID("d-" + handle), Handle: handle, Label: fmt.Sprintf("W%d", next), Title: it.title, Goal: "goal of " + handle, State: it.state, WaitingOn: wait, NeedsHuman: it.needs}
				if c.Title == "" {
					c.Title = "Item " + c.Label
				}
				c.Pipeline = fixturePipeline(c, i)
				if it.state == domain.DossierRunning && it.verify != "" {
					c.Pipeline[0] = domain.PipelineStep{Stage: domain.StageWork, Status: domain.PipelinePassed, Attempts: 1}
				}
				if it.merge != "" {
					c.Pipeline[4] = domain.PipelineStep{Stage: domain.StageMerge, Status: it.merge, Attempts: 1}
				}
				if it.verify != "" {
					c.Pipeline[1] = domain.PipelineStep{Stage: domain.StageVerify, Status: it.verify, Attempts: 1}
				}
				c.Headline = headlineOf(c.State, c.NeedsHuman, c.Pipeline, wait)
				if c.NeedsHuman {
					c.Headline.WaitingFor = "alice"
				}
				if it.ago > 0 {
					c.ChangedAt = new(at.Add(-it.ago))
					if it.ago < 24*time.Hour {
						p.Changed++
					}
				}
				switch {
				case it.state == domain.DossierConfirmed:
					p.Landed++
				case it.state == domain.DossierParked:
					p.Parked++
				case it.needs:
					p.NeedsHuman++
				case it.state == domain.DossierOpen:
					p.Waiting++
				default:
					p.Running++
				}
				if c.Headline.Status == domain.PipelineFailed {
					p.Failed++
				}
				p.Scope++
				switch {
				case c.State == domain.DossierConfirmed:
					c.DisplayState = "landed"
					kr.Counts.Landed++
				case c.NeedsHuman:
					c.DisplayState = "person"
					kr.Counts.Person++
				case wait == domain.WaitDeps:
					c.DisplayState = "blocked"
					kr.Counts.Blocked++
				case c.Headline.Kind == "running":
					c.DisplayState = "running"
					kr.Counts.Running++
					if c.ChangedAt != nil && kr.LatestRunning == "" {
						kr.LatestRunning = c.DossierID
					}
				default:
					c.DisplayState = "queued"
					kr.Counts.Queued++
				}
				c.DisplayRank = p.Scope
				kr.Rows = append(kr.Rows, c)
			}
			for i := 0; i < k.cancelled; i++ {
				h := fmt.Sprintf("%s.W%d", kh, 90+i)
				c := domain.BoardCell{DossierID: domain.ID("d-" + h), Handle: h, Label: fmt.Sprintf("W%d", 90+i), Title: "Cancelled " + h, State: domain.DossierCancelled, WaitingOn: domain.WaitNone}
				c.Pipeline = fixturePipeline(c, 0)
				c.Headline = headlineOf(c.State, c.NeedsHuman, c.Pipeline, domain.WaitNone)
				kr.Rows = append(kr.Rows, c)
				p.Cancelled++
			}
			kr.Tree = withRatio(p, at)
			kr.State = krState(k.closed, k.paused, kr.Tree)
			lane.Counts = addBoardCounts(lane.Counts, kr.Counts)
			lane.Progress = addTree(lane.Progress, kr.Tree)
			lane.Outcome.KRs++
			switch kr.State {
			case domain.KRAchieved:
				lane.Outcome.Achieved++
			case domain.KRLandedOpen:
				lane.Outcome.LandedOpen++
			case domain.KRInProgress:
				lane.Outcome.InProgress++
			case domain.KRNoWork:
				lane.Outcome.NoWork++
			case domain.KRPaused:
				lane.Outcome.Paused++
			}
			lane.KeyResults = append(lane.KeyResults, kr)
		}
		lane.Progress = withRatio(lane.Progress, at)
		lane.Status = objectiveStatus(lane.Outcome, lane.Progress)
		view.Counts = addBoardCounts(view.Counts, lane.Counts)
		view.Lanes = append(view.Lanes, lane)
	}
	view.Status = statusOf(view.Lanes)
	fillOverview(&view)
	return view
}

var overviewStages = []domain.PipelineStage{
	domain.StageWork, domain.StageVerify, domain.StageReview,
	domain.StageAudit, domain.StageMerge, domain.StageConfirm,
}

func fillOverview(view *domain.BoardView) {
	peakOf := func(m map[domain.PipelineStage]int) *domain.OverviewStage {
		var best *domain.OverviewStage
		for _, st := range overviewStages {
			if n := m[st]; n > 0 && (best == nil || n > best.Count) {
				best = &domain.OverviewStage{Stage: st, Count: n}
			}
		}
		return best
	}
	allStages := make(map[domain.PipelineStage]int, len(overviewStages))
	for _, st := range overviewStages {
		allStages[st] = 0
	}
	var totalReached, totalTarget float64
	behindCount := 0
	objectives := make([]domain.OverviewRow, 0, len(view.Lanes))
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
	for _, lane := range view.Lanes {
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
			ObjectiveID: lane.Objective.ID, Reached: reached, Target: target, Stages: stages, Peak: peakOf(stages),
		})
		countBlockers(lane)
	}
	if view.Unfiled != nil {
		countBlockers(*view.Unfiled)
	}
	var top *domain.OverviewBlocker
	for h, n := range blockers {
		if top == nil || n > top.Count || (n == top.Count && h < top.Handle) {
			top = &domain.OverviewBlocker{Handle: h, Count: n}
		}
	}
	var atRisk []string
	for _, p := range view.People {
		if p.AtRisk {
			atRisk = append(atRisk, string(p.Member))
		}
	}
	if len(objectives) == 0 && top == nil && len(atRisk) == 0 {
		view.Overview = nil
		return
	}
	view.Overview = &domain.BoardOverview{
		All:         domain.OverviewRow{Reached: totalReached, Target: totalTarget, Stages: allStages, Peak: peakOf(allStages)},
		Objectives:  objectives,
		BehindCount: behindCount,
		TopBlocker:  top,
		AtRisk:      atRisk,
	}
}

// krState mirrors domain.KRState's doc comment: Closed -> achieved; Paused -> paused; Scope == 0 -> no_work;
// Landed == Scope -> landed_open; else in_progress (SPEC §2.6, §5.2 item 1).
func krState(closed, paused bool, tree domain.TreeProgress) domain.KRState {
	switch {
	case closed:
		return domain.KRAchieved
	case paused:
		return domain.KRPaused
	case tree.Scope == 0:
		return domain.KRNoWork
	case tree.Landed == tree.Scope:
		return domain.KRLandedOpen
	default:
		return domain.KRInProgress
	}
}

// objectiveStatus mirrors domain.ObjectiveStatus's doc comment for an open (non-archived) lane built by workBoard.
func objectiveStatus(outcome domain.TreeOutcome, progress domain.TreeProgress) domain.ObjectiveStatus {
	switch {
	case outcome.KRs > 0 && outcome.Achieved == outcome.KRs:
		return domain.ObjectiveDone
	case progress.Running+progress.NeedsHuman+progress.Waiting > 0:
		return domain.ObjectiveInProgress
	case progress.Scope > 0:
		return domain.ObjectiveIdle
	default:
		return domain.ObjectiveNext
	}
}

// closeObjective closes the lane at index i where it stands, as L0 does: same place, status archived.
func closeObjective(view domain.BoardView, i int) domain.BoardView {
	view.Lanes[i].Objective.Closed = true
	view.Lanes[i].Status = domain.ObjectiveArchived
	return view
}

// statusOf gives each live cell a status line, by group and then in tree order.
func statusOf(lanes []domain.BoardLane) []domain.StatusLine {
	var lines []domain.StatusLine
	for _, lane := range lanes {
		for _, kr := range lane.KeyResults {
			for _, c := range kr.Rows {
				if domain.TerminalState(c.State) {
					continue
				}
				line := domain.StatusLine{Group: domain.StatusRunning, Why: "running", DossierID: c.DossierID, Handle: c.Handle, Title: c.Title, Stage: c.Headline.Stage, Since: c.Headline.Since}
				switch {
				case c.NeedsHuman:
					line.Group, line.Why, line.Stage = domain.StatusNeedsYou, "decision", ""
				case c.State == domain.DossierParked:
					line.Group, line.Why = domain.StatusSupervisor, "parked"
				case c.Headline.Status == domain.PipelineFailed:
					line.Group, line.Why = domain.StatusSupervisor, "failed"
				case c.State == domain.DossierOpen:
					line.Group, line.Why = domain.StatusWaiting, "waiting"
				}
				lines = append(lines, line)
			}
		}
	}
	slices.SortStableFunc(lines, func(a, b domain.StatusLine) int {
		return slices.Index(domain.StatusGroups, a.Group) - slices.Index(domain.StatusGroups, b.Group)
	})
	return lines
}

// ---- the Work shell -----------------------------------------------------------------------------------------

// The sibling modules (item panel, optimistic actions) are stubbed so these tests pin the tree alone: they record what the tree asks of them.
const workDetailStub = `
export function openItem(ctx, handle, stage) { (window.__opened ||= []).push([handle, stage || ""]); }
export function closeItem() {}
const seen = new Map();
export function prefetchItem(ctx, handle) {
  if (!seen.has(handle)) seen.set(handle, fetch("/api/v1/views/dossiers/" + encodeURIComponent(handle)).then((r) => r.json()));
  return seen.get(handle);
}
export function stageSummary(view, stage) { return document.createTextNode("summary " + stage); }
`

const workActStub = `
export async function act(ctx, item, name, opts) { (window.__acts ||= []).push([name, item.handle, (opts && opts.reason) || ""]); return "sent"; }
`

// workHarness serves the real shell over a Work board. hold blocks the board request; push sends one SSE event.
type workHarness struct {
	board    atomic.Pointer[domain.BoardView]
	hold     atomic.Pointer[chan struct{}]
	boards   atomic.Int32
	items    atomic.Int32
	eventsMu sync.Mutex
	subs     map[chan string]struct{}
	pending  []string
	srv      *httptest.Server

	attention domain.AttentionView
}

func newWorkShell(t *testing.T, view domain.BoardView) *workHarness {
	return newWorkShellWith(t, view, true)
}

// newWorkShellWith is newWorkShell with a choice of whether to stub out lib/item-detail.js and lib/optimistic.js
// (true, the usual case: these tests pin the tree alone) or serve the real modules (false: a test that exercises
// the item panel's own behavior through a real click on the tree, e.g. whether opening an item refetches the board).
func newWorkShellWith(t *testing.T, view domain.BoardView, stubDetail bool, wrap ...func(http.Handler) http.Handler) *workHarness {
	t.Helper()
	h := &workHarness{subs: map[chan string]struct{}{}}
	h.board.Store(&view)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "team", "is_leader": true, "contract_version": domain.ReadContractVersion, "as_of": "2026-12-15T09:00:00Z", "build": "x"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"principal": map[string]any{"id": "alice", "kind": "human"}, "owner": "alice", "token_id": "t", "scope": map[string]any{}}})
	})
	mux.HandleFunc("/api/v1/views/board", func(w http.ResponseWriter, r *http.Request) {
		h.boards.Add(1)
		if hold := h.hold.Load(); hold != nil {
			select {
			case <-*hold:
			case <-r.Context().Done():
				return
			}
		}
		writeTestJSON(w, http.StatusOK, h.board.Load())
	})
	mux.HandleFunc("/api/v1/views/attention", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, h.attention)
	})
	mux.HandleFunc("/api/v1/views/team", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, domain.TeamView{ContractVersion: domain.ReadContractVersion, AsOf: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)})
	})
	mux.HandleFunc("/api/v1/views/dossiers/", func(w http.ResponseWriter, r *http.Request) {
		h.items.Add(1)
		writeTestJSON(w, http.StatusOK, boardDossier(strings.TrimPrefix(r.URL.Path, "/api/v1/views/dossiers/")))
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		ch := make(chan string, 8)
		h.eventsMu.Lock()
		h.subs[ch] = struct{}{}
		for _, id := range h.pending {
			select {
			case ch <- id:
			default:
			}
		}
		h.pending = nil
		h.eventsMu.Unlock()
		defer func() {
			h.eventsMu.Lock()
			delete(h.subs, ch)
			h.eventsMu.Unlock()
		}()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		for n := 1; ; n++ {
			select {
			case id := <-ch:
				fmt.Fprintf(w, "id: %d\nevent: dossier.steered\ndata: {\"cursor\":%d,\"event\":{\"event_id\":\"ev-%d\",\"dossier_id\":%q}}\n\n", n, n, n, id)
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	if stubDetail {
		for path, src := range map[string]string{"/lib/item-detail.js": workDetailStub, "/lib/optimistic.js": workActStub} {
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/javascript")
				fmt.Fprint(w, src)
			})
		}
	}
	mux.Handle("/", webui.Handler())
	var handler http.Handler = mux
	for _, middleware := range wrap {
		handler = middleware(handler)
	}
	h.srv = httptest.NewServer(handler)
	t.Cleanup(h.srv.Close)
	return h
}

// serve swaps the board the next request sees; push tells every live SSE stream something changed.
func (h *workHarness) serve(view domain.BoardView) { h.board.Store(&view) }
func (h *workHarness) push()                       { h.pushItem("") }
func (h *workHarness) pushItem(id string) {
	h.eventsMu.Lock()
	defer h.eventsMu.Unlock()
	if len(h.subs) == 0 {
		h.pending = append(h.pending, id)
		return
	}
	for ch := range h.subs {
		select {
		case ch <- id:
		default:
		}
	}
}
func (h *workHarness) holdBoard() func() {
	c := make(chan struct{})
	h.hold.Store(&c)
	return func() { h.hold.Store(nil); close(c) }
}

func workBrowser(t *testing.T) (*cdp.Page, context.CancelFunc) {
	t.Helper()
	chromeBin := cdp.RequireChromium(t)
	ctx, cancel := context.WithCancel(t.Context())
	return cdp.Start(t, ctx, chromeBin), cancel
}

// ---- levels, density, clicks --------------------------------------------------------------------------------

// portalFixture: O1 has a KR with 25 landed and 5 cancelled items, a KR with a delivered item waiting on a person and one with a running
// Verify; O2 follows. Titles avoid the words the page must never print ("more", "show all").
func portalFixture() domain.BoardView {
	return workBoard([]wObj{
		{title: "The portal reads as a polished product where each view answers one question", krs: []wKR{
			{title: "All views share one calm instrument panel", items: landed(25), cancelled: 5},
			{title: "The Board shows every work item", items: append(landed(7), wItem{state: domain.DossierDelivered, needs: true, title: "Board: everything expanded by default", n: 8})},
			{title: "Each view answers its one question", items: append(landed(3), wItem{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Activity feed caps bulk entries"})},
		}},
		{title: "teuet develops itself through teuet", krs: []wKR{
			{title: "Self review", items: append(landed(2), wItem{state: domain.DossierOpen, title: "Queued follow-up"})},
		}},
	})
}

func TestWorkTreeLevelsAreVisuallyOrderedAndExpanded(t *testing.T) {
	t.Parallel()
	view := portalFixture()
	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1440, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-view="work"] .w-row`)
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.AssertClean(t)

	// Size, thickness and containment tell the three levels apart.
	if got := js(`const px = (s, p) => parseFloat(getComputedStyle(document.querySelector(s))[p]);
		return [px(".o-title", "fontSize"), px(".kr-title", "fontSize"), px(".w-title", "fontSize"), px(".o-meter-row .meter", "height"), px(".kr-bar", "height"),
			document.querySelector(".kr-band").getBoundingClientRect().bottom === document.querySelector(".kr-bar").getBoundingClientRect().bottom &&
			document.querySelector(".kr-band").getBoundingClientRect().width === document.querySelector(".kr-bar").getBoundingClientRect().width].join()`); got != "18,13.5,13,8,3,true" {
		t.Errorf("sizes = %s, want 18,13.5,13,8,3,true", got)
	}
	if got := js(`const bad = [];
		for (const n of document.querySelectorAll(".kr-band, .w-row")) if (!n.closest(".o-block")) bad.push("orphan " + n.className);
		const obj = document.querySelector(".o-block");
		if (getComputedStyle(obj).borderTopWidth !== "0px") bad.push("objective border " + getComputedStyle(obj).borderTopWidth);
		const kr = document.querySelector(".kr.blk");
		if (getComputedStyle(kr).borderTopWidth !== "0px") bad.push("KR border " + getComputedStyle(kr).borderTopWidth);
		if (getComputedStyle(kr).boxShadow === "none") bad.push("KR missing ambient shadow");
		const left = (s) => document.querySelector(s).getBoundingClientRect().left;
		if (!(left(".o-title") < left(".kr-title"))) bad.push("objective title not left of KR title");
		if (!(left(".w-title") >= left(".kr-title"))) bad.push("item title left of KR title");
		return bad.join("; ")`); got != "" {
		t.Errorf("containment: %s", got)
	}

	// L0's numbers, printed as they come: 25/25 and never 25/30; the Objective figure is KRs achieved, not an item share.
	if got := js(`const k = document.querySelector('[data-key="kr:kr-1-1"] .kr-figure').textContent;
		return [k, document.querySelector('[data-key="o:o1"] .o-num').textContent, /25\/30/.test(document.body.innerText)].join("|")`); got != "25/25|0/3|false" {
		t.Errorf("numbers = %s, want 25/25|0/3|false", got)
	}
	// The Objective header never advertises a cancelled count (SPEC §2.6): history, not progress.
	if got := js(`return document.querySelector('[data-key="o:o1"] .o-suffix').textContent`); got != "" {
		t.Errorf("Objective suffix = %q, want empty", got)
	}
	for _, name := range []string{"views/work.js", "lib/tree.js"} {
		if src := staticSource(t, name); strings.Contains(src, "reduce(") || strings.Contains(src, "Loading") {
			t.Errorf("%s computes counts with reduce( or prints Loading", name)
		}
	}

	// Everything is expanded without a click; only the cancelled are absent.
	if got := js(`return [/show all|more/i.test(document.body.innerText), document.querySelectorAll('.w-row[data-state="cancelled"]').length, document.querySelectorAll(".o-block").length].join()`); got != "false,0,2" {
		t.Errorf("expanded = %s, want false,0,2", got)
	}
	if got := js(`return [...document.querySelectorAll(".w-handle")].every((n) => /^W\d+$/.test(n.textContent)) && !/O1\.KR/.test(document.querySelector(".w-row").textContent)`); got != "true" {
		t.Error("an item row prints more than its last handle segment")
	}

	// Landed rows are one short line; a live row carries its phrase.
	if got := js(`const tall = [...document.querySelectorAll('.w-row[data-landed="true"]')].filter((r) => r.getBoundingClientRect().height > 34).length;
		const live = document.querySelector('.w-row[data-needs="true"]');
		return [tall, live.textContent.includes("Needs you · Confirm"), live.getBoundingClientRect().height].join()`); got != "0,true,52" {
		t.Errorf("density = %s, want 0,true,52", got)
	}

	// The rail repeats every Objective's own KRs-achieved figure, one entry per Objective (not per Key Result).
	if got := js(`const bad = [];
		const rail = [...document.querySelectorAll(".work-rail [data-target]")];
		if (rail.length !== 2) bad.push("rail entries " + rail.length);
		for (const e of rail) {
			const g = document.querySelector('.work-tree [data-key="' + e.dataset.target + '"]');
			const want = g.querySelector(".o-num").textContent;
			if (e.querySelector(".rail-num").textContent !== want) bad.push(e.dataset.target + " " + e.querySelector(".rail-num").textContent + " vs " + want);
		}
		return bad.join("; ")`); got != "" {
		t.Errorf("rail: %s", got)
	}

	// One click on a title, then one on a stage cell: the first pushes a history entry, the second replaces it; both open the panel.
	before := browser.EvalInt(t, `history.length`)
	browser.Eval(t, `document.querySelector('.w-row[data-needs="true"] .w-title').click()`)
	browser.Wait(t, `location.hash === "#/work/O1.KR2.W8"`)
	if got := browser.EvalInt(t, `history.length`) - before; got != 1 {
		t.Errorf("first selection grew history by %d, want 1", got)
	}
	browser.Eval(t, `document.querySelector('.w-row[data-needs="true"] .cell[data-stage="verify"]').click()`)
	browser.Wait(t, `location.hash === "#/work/O1.KR2.W8?stage=verify"`)
	if got := browser.EvalInt(t, `history.length`) - before; got != 1 {
		t.Errorf("second selection grew history by %d in total, want 1", got)
	}
	browser.Wait(t, `JSON.stringify(window.__opened) === '[["O1.KR2.W8",""],["O1.KR2.W8","verify"]]'`)
	if got := js(`return document.querySelector('.w-row[aria-current="true"]').dataset.key`); got != "w:d-O1.KR2.W8" {
		t.Errorf("selected row = %s", got)
	}

	// Clicking a rail entry brings its Objective into view; clicking a KR's own meter segment brings that KR into view.
	browser.Eval(t, `window.scrollTo(0, 0)`)
	browser.Eval(t, `document.querySelector('.work-rail [data-target="o:o2"]').click()`)
	browser.Wait(t, `(() => { const r = document.querySelector('.work-tree [data-key="o:o2"]').getBoundingClientRect(); return r.top >= 0 && r.top < innerHeight; })()`)
	browser.Eval(t, `window.scrollTo(0, 0)`)
	browser.Eval(t, `document.querySelector('[data-key="o:o1"] .o-meter-row .meter-seg:nth-child(2)').click()`)
	browser.Wait(t, `(() => { const r = document.querySelector('[data-key="kr:kr-1-2"] .kr-band').getBoundingClientRect(); return r.top > 0 && r.bottom < innerHeight; })()`)

	// Activity never reorders: a board where the second Objective is busy keeps lane order.
	busy := portalFixture()
	busy.Lanes[1].KeyResults[0].Rows[2] = workBoard([]wObj{{title: "x", krs: []wKR{{title: "y", items: []wItem{{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Queued follow-up"}}}}}}).Lanes[0].KeyResults[0].Rows[0]
	h.serve(busy)
	h.push()
	browser.Wait(t, `document.querySelector('.w-row[data-key="w:d-O1.KR1.W1"]') && document.querySelector('[data-key="o:o2"] .w-row[data-state="running"]')`)
	if got := js(`return [...document.querySelectorAll(".o-title")].map((n) => n.title.slice(0, 12)).join("|")`); got != "The portal r|teuet develo" {
		t.Errorf("lane order after update = %s", got)
	}
	browser.AssertClean(t)
}

func TestWorkTreePhoneDensity(t *testing.T) {
	t.Parallel()
	h := newWorkShell(t, portalFixture())
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 390, 800, true)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)
	browser.AssertClean(t)
	got := browser.EvalString(t, `String((() => {
		const out = [];
		if (document.documentElement.scrollWidth > 390) out.push("horizontal overflow " + document.documentElement.scrollWidth);
		for (const r of document.querySelectorAll('.w-row[data-landed="true"]')) {
			const h = r.getBoundingClientRect().height;
			if (h < 44 || h > 48) { out.push("landed row " + h); break; }
		}
		const tiles = [...document.querySelectorAll('.w-row[data-landed="false"] .cell')];
		if (tiles.length < 6) out.push("live tiles " + tiles.length);
		for (const c of tiles) { const b = c.getBoundingClientRect(); if (b.width < 44 || b.height < 44) { out.push("tile " + b.width + "x" + b.height); break; } }
		if (getComputedStyle(document.querySelector(".o-head")).position === "sticky") out.push("objective header still pinned");
		return out.join("; ");
	})())`)
	if got != "" {
		t.Errorf("phone: %s", got)
	}
}

// ---- Work tree: Requirement/Design before the six, Feedback after it, only when L0 has evidence --------------

// TestWorkTrackShowsEarlyMarksOnlyWhenPresent pins SPEC §14.1's Work track read: a plain row renders exactly the
// six stage cells; a row whose pipeline carries a Requirement, a Design and a Feedback step grows an early mark
// per note and a feedback flag without moving the six, and tapping a mark opens the panel at that section.
func TestWorkTrackShowsEarlyMarksOnlyWhenPresent(t *testing.T) {
	t.Parallel()
	view := workBoard([]wObj{
		{title: "Early marks", krs: []wKR{{title: "KR", items: append(landed(1), wItem{state: domain.DossierRunning, verify: domain.PipelineRunning, title: "Needs a design note"})}}},
	})
	live := &view.Lanes[0].KeyResults[0].Rows[1]
	live.Pipeline = append([]domain.PipelineStep{
		{Stage: domain.StageRequirement, Status: domain.PipelinePassed, Attempts: 1, Artifacts: []domain.Hash{"aa11"}},
		{Stage: domain.StageDesign, Status: domain.PipelinePassed, Attempts: 1, Artifacts: []domain.Hash{"bb22"}},
	}, live.Pipeline...)
	live.Pipeline = append(live.Pipeline, domain.PipelineStep{Stage: domain.StageFeedback, Status: domain.PipelineFailed, Attempts: 1})

	h := newWorkShell(t, view)
	browser, cancel := workBrowser(t)
	defer cancel()
	js := func(expr string) string { return browser.EvalString(t, `String((() => { `+expr+` })())`) }
	setViewport(t, browser, 1440, 900, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	browser.AssertClean(t)

	// A row with only the six steps renders exactly six cells and no early or feedback mark.
	if got := js(`const r = document.querySelector('[data-key="w:d-O1.KR1.W1"]');
		return [r.querySelectorAll(".cell").length, r.querySelectorAll(".w-mark").length].join()`); got != "6,0" {
		t.Errorf("plain row = %s, want 6,0", got)
	}

	// A row with a Requirement and a Design note shows R and D before the six, and the flag after it.
	if got := js(`const r = document.querySelector('[data-key="w:d-O1.KR1.W2"]');
		return [r.querySelectorAll(".cell").length, [...r.querySelectorAll(".w-early .w-mark")].map((m) => m.textContent).join(""), !!r.querySelector(".w-flag .w-mark")].join()`); got != "6,RD,true" {
		t.Errorf("live row marks = %s, want 6,RD,true", got)
	}

	// The six column heads keep their positions whether or not a row carries early marks.
	if got := js(`const a = document.querySelector('[data-key="w:d-O1.KR1.W1"] .cell[data-stage="work"]').getBoundingClientRect().left;
		const b = document.querySelector('[data-key="w:d-O1.KR1.W2"] .cell[data-stage="work"]').getBoundingClientRect().left;
		return a === b`); got != "true" {
		t.Error("the six column heads shifted when a row grew early marks")
	}

	// Tapping the Design mark opens the panel at the DESIGN section.
	browser.Eval(t, `document.querySelector('[data-key="w:d-O1.KR1.W2"] .w-early [data-stage="design"]').click()`)
	browser.Wait(t, `JSON.stringify(window.__opened) === '[["O1.KR1.W2","design"]]'`)

	// At 390px a live row with two early tiles fits without horizontal scroll.
	setViewport(t, browser, 390, 900, true)
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 2`)
	if got := js(`return document.documentElement.scrollWidth <= 390`); got != "true" {
		t.Error("phone: a live row with early marks overflows horizontally")
	}
}

func TestWorkMapNamesMostRecentConfirmation(t *testing.T) {
	t.Parallel()
	items := landed(3)
	items[2].merge = domain.PipelinePassed
	view := workBoard([]wObj{{title: "Landed", krs: []wKR{{title: "K", items: items}}}})
	rows := view.Lanes[0].KeyResults[0].Rows
	// A human confirmation followed by two probe confirmations. RFC3339Nano
	// omits the fraction on the earlier whole second, which sorts last as text.
	older := view.AsOf.Add(-14 * time.Hour)
	whole := view.AsOf.Add(-30 * time.Minute)
	latest := whole.Add(500 * time.Millisecond)
	for i, at := range []*time.Time{&older, &whole, &latest} {
		rows[i].Pipeline[5].EndedAt = at
	}
	browser, cancel := workBrowser(t)
	defer cancel()
	for _, tc := range []struct {
		outcome domain.Outcome
		want    string
	}{
		{domain.Outcome{Kind: domain.OutcomeMerged}, "last confirmed O1.KR1.W3 29m ago"},
		{domain.Outcome{Kind: domain.OutcomeReviewed}, "last O1.KR1.W3 29m ago · done after review, no outside target"},
	} {
		rows[2].Outcome = &tc.outcome
		h := newWorkShell(t, view)
		browser.Navigate(t, h.srv.URL+"/#/work")
		browser.Wait(t, `document.querySelectorAll(".w-row").length === 3`)
		if got := browser.EvalString(t, `document.querySelector(".map-last").textContent`); !strings.Contains(got, tc.want) {
			t.Errorf("goal map = %q, want %q", got, tc.want)
		}
		if got := browser.EvalString(t, `document.querySelector(".map-summary").innerText`); !strings.Contains(got, "Nothing in flight") {
			t.Errorf("idle summary after confirmation = %q, want Nothing in flight", got)
		}
	}
}

// TestItemClickDoesNotRefetchBoard: tapping a work item opens the detail panel from the board the tree already
// holds. It must never ask the server for the board again, or patch the tree again, just to open an item that is
// already on screen — that refetch-and-reflow is what made the phone-profile timeline take ~9.8s (owner report).
// This runs the real lib/item-detail.js (newWorkShellWith(..., false)), not the tree-only stub the other Work
// tests use, since the refetch lived in that module's own openItem/loadEntry path.
func TestItemClickDoesNotRefetchBoard(t *testing.T) {
	t.Parallel()
	h := newWorkShellWith(t, portalFixture(), false)
	browser, cancel := workBrowser(t)
	defer cancel()
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.WaitSelector(t, `[data-view="work"] .w-row`)
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 40`)

	boards, trees := h.boards.Load(), browser.EvalInt(t, `document.querySelectorAll(".w-row").length`)
	// A synthetic click skips any pointerdown/hover prefetch, so this exercises the worst case: an item never
	// warmed before the tap.
	browser.Eval(t, `document.querySelector('.w-row[data-needs="true"] .w-title').click()`)
	browser.Wait(t, `location.hash.startsWith("#/work/") && document.querySelector("[data-item-panel] .ip-goal-text")`)
	if got := h.boards.Load(); got != boards {
		t.Errorf("opening an item asked for the board: %d requests before the click, %d after", boards, got)
	}
	if got := browser.EvalInt(t, `document.querySelectorAll(".w-row").length`); got != trees {
		t.Errorf("opening an item re-rendered the tree: %d rows before the click, %d after", trees, got)
	}
	browser.Eval(t, `history.back()`)
	browser.Wait(t, `location.hash === "#/work" && !document.querySelector("[data-item-panel], .w-row[aria-current=true], .work[data-updating]")`)
	if b, i := h.boards.Load(), h.items.Load(); b != boards || i != 1 {
		t.Errorf("Back to the tree: board=%d item=%d, want %d and 1", b, i, boards)
	}
}

// TestBoardPayloadStaysSmall mirrors the board.go contract directly: a live ledger's board view, JSON-encoded as
// the API sends it, stays well under the payload that made the phone-profile timeline slow (owner report: 2.5MB
// raw for ~280 rows, because the tree's own rows and every item's full goal text were sent twice — once in each
// KR's Rows, once more inside its Stages/Groups, which the web UI never reads).
func TestBoardPayloadStaysSmall(t *testing.T) {
	const rows = 280
	goal := strings.Repeat("Deliver the thing without breaking the other thing. ", 60) // ~3KB, a realistic task prompt
	lane := domain.BoardLane{Objective: domain.Objective{ID: "o1", Title: "A live Objective"}, Stages: make([]domain.BoardStageCount, len(boardStates))}
	kr := domain.BoardKR{Progress: domain.KRProgress{KeyResult: domain.KeyResult{ID: "kr1", ObjectiveID: "o1", Title: "A live Key Result"}}}
	group := domain.BoardGroup{WaitingOn: domain.WaitNone}
	for i := 0; i < rows; i++ {
		c := domain.BoardCell{
			DossierID: domain.ID(fmt.Sprintf("d-%d", i)), Handle: fmt.Sprintf("O1.KR1.W%d", i), Label: fmt.Sprintf("W%d", i),
			Title: fmt.Sprintf("Work item %d", i), Goal: goal, State: domain.DossierOpen, WaitingOn: domain.WaitNone,
			Pipeline: fixturePipeline(domain.BoardCell{State: domain.DossierOpen}, 0),
		}
		kr.Rows = append(kr.Rows, c)
		group.Cells = append(group.Cells, c)
		group.Count++
	}
	kr.Stages = append(kr.Stages, domain.BoardStage{State: domain.DossierOpen, Count: rows, Groups: []domain.BoardGroup{group}})
	lane.KeyResults = append(lane.KeyResults, kr)
	view := domain.BoardView{ContractVersion: domain.ReadContractVersion, Lanes: []domain.BoardLane{lane}}

	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if max := 500 * 1024; len(raw) >= max {
		t.Errorf("board payload for %d rows = %d bytes (%.0fKB), want < %dKB", rows, len(raw), float64(len(raw))/1024, max/1024)
	}
}

// ---- Owner report: an item's progress must show in the panel, and the tree must reveal its row, from every
// way a reader can land on it ----------------------------------------------------------------------------------

// entryPointFixture is a small, deliberately asymmetric board: two Objectives, a KR the reader will fold, and an
// item that moves in and out of the goal map, enough to exercise every entry point without a 40-row fixture's
// noise.
func entryPointFixture() domain.BoardView {
	return workBoard([]wObj{
		{title: "Objective One", krs: []wKR{
			{title: "KR One", items: []wItem{
				{state: domain.DossierOpen, title: "First item"},
				{state: domain.DossierRunning, title: "Second item"},
			}},
			{title: "KR Two", items: []wItem{
				{state: domain.DossierDelivered, needs: true, title: "Needs item"},
				{state: domain.DossierOpen, title: "Folded item"},
			}},
		}},
		{title: "Objective Two", krs: []wKR{
			{title: "KR Three", items: []wItem{{state: domain.DossierOpen, title: "Second objective item"}}},
		}},
	})
}

// assertRevealed polls until the panel is open on handle with its stage timeline actually painted (no leftover
// skeleton, a real goal line) and the Work tree has that row selected, its KR unfolded, and the row itself
// inside the viewport — the two halves of every numbered requirement below.
func assertRevealed(t *testing.T, browser *cdp.Page, handle string) {
	t.Helper()
	browser.Wait(t, fmt.Sprintf(`(() => {
		const row = document.querySelector('.w-row[aria-current="true"]');
		if (!row) return false;
		const kr = row.closest(".kr");
		if (!kr || kr.getAttribute("aria-expanded") !== "true") return false;
		const r = row.getBoundingClientRect();
		if (!(r.top >= 0 && r.bottom <= window.innerHeight)) return false;
		const panel = document.querySelector("[data-item-panel]");
		if (!panel || panel.dataset.handle !== %s) return false;
		if (document.querySelector("[data-item-panel] [data-skeleton]")) return false;
		const goal = document.querySelector("[data-item-panel] .ip-goal-text");
		return Boolean(goal && goal.textContent.length > 0);
	})()`, fmt.Sprintf("%q", handle)))
}

func TestWorkItemAddressRequests(t *testing.T) {
	for _, address := range []string{"id-first", "O1.KR1.W1"} {
		t.Run(address, func(t *testing.T) {
			board := entryPointFixture()
			board.Lanes[0].KeyResults[0].Rows[0].DossierID = "id-first"
			h := newWorkShellWith(t, board, false)
			browser, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, browser, 1280, 800, false)
			counts := func(step string, boards, items int32) {
				t.Helper()
				browser.Wait(t, `!document.querySelector(".work[data-updating]")`)
				if b, i := h.boards.Load(), h.items.Load(); b != boards || i != items {
					t.Errorf("%s: board=%d item=%d, want %d and %d", step, b, i, boards, items)
				}
			}
			browser.Navigate(t, h.srv.URL+"/#/work/"+address)
			assertRevealed(t, browser, "O1.KR1.W1")
			browser.Wait(t, fmt.Sprintf(`location.hash === "#/work/%s"`, address))
			counts("direct link", 1, 1)

			other := "id-first"
			if address == other {
				other = "O1.KR1.W1"
			}
			browser.Eval(t, fmt.Sprintf(`location.hash = "#/work/%s?full=1"`, other))
			browser.Wait(t, `document.querySelector("[data-item-panel]")?.dataset.full === "1"`)
			counts("same item", 1, 1)
			browser.Eval(t, `history.back()`)
			browser.Wait(t, fmt.Sprintf(`location.hash === "#/work/%s" && document.querySelector("[data-item-panel]")?.dataset.full === ""`, address))
			assertRevealed(t, browser, "O1.KR1.W1")
			counts("back", 1, 1)

			changed := entryPointFixture()
			rows := changed.Lanes[0].KeyResults[0].Rows
			rows[0].DossierID = "id-first"
			rows[1].Title = "Other item changed"
			h.serve(changed)
			h.pushItem(string(rows[1].DossierID))
			browser.Wait(t, `document.querySelector(".work-tree").textContent.includes("Other item changed")`)
			counts("other item changed", 2, 1)
			h.pushItem("id-first")
			waitUntil(t, "refresh of the open item", func() bool { return h.items.Load() >= 2 })
			counts("open item changed", 3, 2)

			// A new document can paint the cached board while its fresh read is in flight.
			browser.Navigate(t, h.srv.URL+"/?reload#/work/"+address)
			assertRevealed(t, browser, "O1.KR1.W1")
			counts("cached board", 4, 3)
			browser.AssertClean(t)
		})
	}
}

func TestWorkNewItemWithCachedBoard(t *testing.T) {
	board := entryPointFixture()
	var boardReqs atomic.Int32
	releaseBoard := make(chan struct{})
	h := newWorkShellWith(t, board, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/views/board" && boardReqs.Add(1) == 2 {
				select {
				case <-releaseBoard:
				case <-r.Context().Done():
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)

	// Visit Work once so the initial board is cached in sessionStorage.
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 5 && !document.querySelector(".work[data-updating]")`)

	// Add a new item on the server, then open it directly while the cached board is stale
	// and the fresh board read is still in flight.
	updated := entryPointFixture()
	added := updated.Lanes[0].KeyResults[0].Rows[0]
	added.DossierID = "id-new"
	added.Handle = "O1.KR1.W99"
	added.Title = "Newly created item"
	updated.Lanes[0].KeyResults[0].Rows = append(updated.Lanes[0].KeyResults[0].Rows, added)
	h.serve(updated)

	browser.Navigate(t, h.srv.URL+"/?reload#/work/O1.KR1.W99")
	browser.Wait(t, `Boolean(document.querySelector("[data-item-panel]"))`)
	close(releaseBoard)
	assertRevealed(t, browser, "O1.KR1.W99")
	browser.Wait(t, `!document.querySelector(".work[data-updating]")`)
	if b, i := h.boards.Load(), h.items.Load(); b != 2 || i != 1 {
		t.Errorf("new item with cached board: board=%d item=%d, want 2 and 1", b, i)
	}
	browser.AssertClean(t)
}

// TestWorkItemOpensFromEveryEntryPoint pins the owner report: selecting a work item sometimes left the panel
// showing no progress until the reader also clicked its Key Result, and could not be reproduced from a fresh
// load by clicking tree rows or deep links alone. This drives every other way a reader lands on an item —
// (a)-(h) below — and checks both halves every time: the panel paints that item's stage timeline at once, and
// the tree expands and scrolls to its row.
func TestWorkItemOpensFromEveryEntryPoint(t *testing.T) {
	t.Parallel()
	board := entryPointFixture()
	h := newWorkShellWith(t, board, false) // the real lib/item-detail.js and lib/optimistic.js: this pins their own wiring to the tree, not a stub of it
	browser, cancel := workBrowser(t)
	defer cancel()
	setViewport(t, browser, 1280, 800, false)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 5`)

	openPalette := func() {
		browser.Eval(t, `document.body.focus()`)
		browser.Eval(t, `document.activeElement.dispatchEvent(new KeyboardEvent("keydown", {key: "k", ctrlKey: true, bubbles: true, cancelable: true}))`)
		browser.WaitSelector(t, "#palette .palette-input")
	}
	typeQuery := func(q string) { browser.SetInput(t, "#palette .palette-input", q) }
	runOpen := func(contains string) {
		browser.Wait(t, `document.querySelectorAll("#palette .palette-item").length > 0`)
		browser.Eval(t, fmt.Sprintf(`[...document.querySelectorAll("#palette .palette-item")].find((n) => n.textContent.includes(%s)).click()`, fmt.Sprintf("%q", contains)))
	}

	// (a) a tree row click, in a KR that is already expanded.
	browser.Eval(t, `document.querySelector('.w-row[data-key="w:d-O1.KR1.W1"] .w-title').click()`)
	browser.Wait(t, `location.hash === "#/work/O1.KR1.W1"`)
	assertRevealed(t, browser, "O1.KR1.W1")

	// (b) a row inside a KR the reader folded earlier, a fold that survives a fresh load (localStorage), reached
	// here through search since a folded row has no clickable DOM of its own.
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-2"] .kr-band').click()`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-2"]').getAttribute("aria-expanded") === "false"`)
	browser.Navigate(t, h.srv.URL+"/#/work")
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 5`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-2"]').getAttribute("aria-expanded") === "false"`)
	openPalette()
	typeQuery("Needs item")
	runOpen("Needs item")
	browser.Wait(t, `location.hash === "#/work/O1.KR2.W1"`)
	assertRevealed(t, browser, "O1.KR2.W1")

	// (c) the goal map.
	browser.Eval(t, `document.querySelector('.map-item[data-item="d-O1.KR1.W2"]').click()`)
	browser.Wait(t, `document.activeElement.dataset.key === "w:d-O1.KR1.W2"`)
	browser.Eval(t, `document.activeElement.click()`)
	browser.Wait(t, `location.hash === "#/work/O1.KR1.W2"`)
	assertRevealed(t, browser, "O1.KR1.W2")

	// (d) Search by handle for a row in another Objective that arrives after the first slice.
	openPalette()
	typeQuery("O2.KR1.W1")
	release := h.holdBoard()
	runOpen("O2.KR1.W1")
	browser.Wait(t, `location.hash === "#/work/O2.KR1.W1"`)
	assertRevealed(t, browser, "O2.KR1.W1")
	release()

	// (e) an Activity link: a silent history push (so the SPA router never tears the page down, same as
	// activity.js's own gotoItem) followed by a direct openItem call with no known board lookup of its own,
	// exactly as the Activity feed and the attention queue call it.
	// Share the panel instance the bundled startup loads.
	itemDetailURL := bundledModuleURL(t, browser, "/lib/item-detail.js")
	activityHandle := board.Lanes[0].KeyResults[1].Rows[1].Handle
	activityRoute := "#/work/" + activityHandle
	browser.Eval(t, fmt.Sprintf(`(() => { history.pushState(null, "", %q); return import(%q).then((m) => m.openItem({}, %q)); })()`, activityRoute, itemDetailURL, activityHandle))
	browser.Wait(t, fmt.Sprintf(`document.querySelector("[data-item-panel]")?.dataset.handle === %q && !document.querySelector("[data-item-panel] [data-skeleton]")`, activityHandle))
	// The address bar already names this item (the push was silent, never tearing the page down): a reader who
	// later lands on the Work page at that address — the same way Back, a bookmark or a shared link would —
	// must find it selected, its KR open and its row on screen, not just the bare tree Work always opens to.
	browser.Navigate(t, h.srv.URL+"/"+activityRoute)
	browser.Wait(t, `document.querySelectorAll(".w-row").length === 5`)
	assertRevealed(t, browser, activityHandle)

	// (f) the detail panel's own prev/next stepping, then its KR breadcrumb after the reader folds that KR again.
	browser.Eval(t, `document.querySelector('[data-item-panel] [data-step="prev"]').click()`)
	browser.Wait(t, `location.hash === "#/work/O1.KR2.W1"`)
	assertRevealed(t, browser, "O1.KR2.W1")
	browser.Eval(t, `document.querySelector('[data-key="kr:kr-1-2"] .kr-band').click()`)
	browser.Wait(t, `document.querySelector('[data-key="kr:kr-1-2"]').getAttribute("aria-expanded") === "false"`)
	browser.Eval(t, `document.querySelector('[data-item-panel] [data-ctx="kr"]').click()`)
	assertRevealed(t, browser, "O1.KR2.W1")

	// (g) switching Objective in the left rail, then clicking an item there.
	browser.Eval(t, `document.querySelector('.work-rail [data-target="o:o1"]').click()`)
	browser.Wait(t, `(() => { const r = document.querySelector('[data-key="o:o1"]').getBoundingClientRect(); return r.top >= 0 && r.top < innerHeight; })()`)
	browser.Eval(t, `document.querySelector('.w-row[data-key="w:d-O1.KR1.W1"] .w-title').click()`)
	browser.Wait(t, `location.hash === "#/work/O1.KR1.W1"`)
	assertRevealed(t, browser, "O1.KR1.W1")

	// (h) a live refresh (SSE) repaints the tree while the panel is already open: the panel must pick up the
	// change, not keep showing what it painted when it first opened.
	renamed := entryPointFixture()
	renamed.Lanes[0].KeyResults[0].Rows[0].Title = "First item renamed"
	h.serve(renamed)
	h.push()
	browser.Wait(t, `document.querySelector('[data-item-panel] [data-item-title]')?.textContent === "First item renamed"`)
	assertRevealed(t, browser, "O1.KR1.W1")

	browser.AssertClean(t)
}
