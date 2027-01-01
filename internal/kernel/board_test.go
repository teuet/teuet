package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestBoardReaderHasItems(t *testing.T) {
	f := newWaitFixture(t)
	ctx := t.Context()
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, Timezone: "UTC"}))(t)
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bobHuman.ID, Timezone: "UTC"}))(t)
	hasItems := func(reader domain.ID) *bool {
		return unwrap(f.svc.BoardView(ctx, reader))(t).ReaderHasItems
	}
	equal(t, "nonmember", hasItems("guest"), (*bool)(nil))
	equal(t, "no items", *hasItems(owner.ID), false)
	f.online()
	unwrap(f.svc.JoinTrial(ctx, owner, JoinTrialRequest{NodeID: "node"}))(t)
	equal(t, "trial only", *hasItems(owner.ID), false)
	d := f.settle(f.deliver(f.create()))
	unwrap(f.svc.RecordVerdict(ctx, owner, verdict(d, "approve", domain.DecisionApprove)))(t)
	equal(t, "closed", f.dossier(d.ID).State, domain.DossierConfirmed)
	equal(t, "own closed item", *hasItems(owner.ID), true)
	equal(t, "another member's item", *hasItems(bobHuman.ID), false)
}

func boardFixture() domain.BoardView {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dos := func(id, kr, handle string, st domain.DossierState, wait domain.WaitingOn) domain.Dossier {
		d := domain.Dossier{ID: domain.ID(id), KRID: domain.ID(kr), State: st, WaitingOn: wait}
		d.Handle.Handle = handle
		d.Intent.Goal = "goal " + id
		return d
	}
	ds := []domain.Dossier{
		dos("d-open", "kr-a", "O1.KR1.W1", domain.DossierOpen, domain.WaitNone),
		dos("d-run", "kr-a", "O1.KR1.W2", domain.DossierRunning, domain.WaitNone),
		dos("d-l3", "kr-a", "O1.KR1.W3", domain.DossierDelivered, domain.WaitL3),
		dos("d-rev", "kr-a", "O1.KR1.W4", domain.DossierDelivered, domain.WaitL2),
		// Open cells in the same stage: infra wait, human wait, and handles that sort naturally (W2 < W10).
		dos("d-w10", "kr-a", "O1.KR1.W10", domain.DossierOpen, domain.WaitNone),
		dos("d-w9", "kr-a", "O1.KR1.W9", domain.DossierOpen, domain.WaitNone),
		dos("d-deps", "kr-a", "O1.KR1.W5", domain.DossierOpen, domain.WaitDeps),
		dos("d-human", "kr-a", "O1.KR1.W6", domain.DossierOpen, domain.WaitHuman),
		dos("d-done", "kr-b", "O2.KR1.W1", domain.DossierConfirmed, domain.WaitNone),
		dos("d-park", "kr-b", "O2.KR1.W2", domain.DossierParked, domain.WaitNone),
		dos("d-cancel", "kr-b", "O2.KR1.W3", domain.DossierCancelled, domain.WaitNone),
	}
	objs := []domain.Objective{{ID: "o2", Priority: 2}, {ID: "o1", Priority: 1}}
	krs := []domain.KeyResult{{ID: "kr-a", ObjectiveID: "o1"}, {ID: "kr-b", ObjectiveID: "o2"}, {ID: "kr-c", ObjectiveID: "o2"}}
	id := func(s string) *domain.ID { v := domain.ID(s); return &v }
	model, ended := "opus", at.Add(time.Hour)
	runs := []domain.Run{
		{ID: "r1", DossierID: id("d-run"), Role: domain.RunWorker, Runtime: "claude", Model: &model, NodeID: "node-1", LeaseEpoch: 1, QueuedAt: at},
		{ID: "r2", DossierID: id("d-rev"), Role: domain.RunReviewer, Runtime: "codex", NodeID: "node-2", LeaseEpoch: 1, QueuedAt: at},
		{ID: "r3", DossierID: id("d-open"), Role: domain.RunWorker, Runtime: "claude", NodeID: "node-1", QueuedAt: at}, // queued, never leased
		{ID: "r4", DossierID: id("d-done"), Role: domain.RunWorker, Runtime: "claude", NodeID: "node-1", LeaseEpoch: 1, QueuedAt: at, EndedAt: &ended},
	}
	return buildBoardView(goalsOf(objs, krs, ds, nil, at), runs, nil)
}

func stageOf(kr domain.BoardKR, st domain.DossierState) domain.BoardStage {
	i := slices.IndexFunc(kr.Stages, func(s domain.BoardStage) bool { return s.State == st })
	return kr.Stages[i]
}

func cellIDs(s domain.BoardStage) []domain.ID {
	out := []domain.ID{}
	for _, g := range s.Groups {
		for _, c := range g.Cells {
			out = append(out, c.DossierID)
		}
	}
	return out
}

// The axis is the lifecycle states that hold cells, in order: a pseudo-stage would need a real new dossier state.
func TestBoardStageAxisIsTheLifecycleStatesWithCells(t *testing.T) {
	board := boardFixture()
	want := []domain.DossierState{domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered, domain.DossierConfirmed, domain.DossierParked}
	axis := func(cs []domain.BoardStageCount) []domain.DossierState {
		out := []domain.DossierState{}
		for _, c := range cs {
			out = append(out, c.State)
		}
		return out
	}
	if got := axis(board.Stages); !slices.Equal(got, want) {
		t.Fatalf("fleet axis = %v, want %v", got, want)
	}
	for _, l := range board.Lanes {
		if got := axis(l.Stages); !slices.Equal(got, want) {
			t.Errorf("objective %s axis = %v", l.Objective.ID, got)
		}
		for _, kr := range l.KeyResults {
			var got []domain.DossierState
			for _, s := range kr.Stages {
				got = append(got, s.State)
			}
			if !slices.Equal(got, want) {
				t.Errorf("kr %s carries stages %v, want every stage %v", kr.Progress.KeyResult.ID, got, want)
			}
		}
	}
	// Every lifecycle state except cancelled is on the axis; cancelled has no cells.
	for _, st := range []domain.DossierState{domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered, domain.DossierConfirmed, domain.DossierParked} {
		if !slices.Contains(want, st) {
			t.Errorf("state %s missing from the axis", st)
		}
	}
	if slices.Contains(want, domain.DossierCancelled) {
		t.Error("cancelled must not be a stage")
	}
}

func TestBoardWaitingOnPartitionIsTotalDisjointAndOrdered(t *testing.T) {
	board := boardFixture()
	kra := board.Lanes[0].KeyResults[0]
	open := stageOf(kra, domain.DossierOpen)
	var waits []domain.WaitingOn
	for _, g := range open.Groups {
		waits = append(waits, g.WaitingOn)
		if g.Count != len(g.Cells) {
			t.Errorf("group %s count %d != %d cells", g.WaitingOn, g.Count, len(g.Cells))
		}
		for _, c := range g.Cells {
			if c.WaitingOn != g.WaitingOn || c.State != domain.DossierOpen {
				t.Errorf("cell %s in the wrong group %s", c.DossierID, g.WaitingOn)
			}
		}
	}
	if want := []domain.WaitingOn{domain.WaitHuman, domain.WaitNone, domain.WaitDeps}; !slices.Equal(waits, want) {
		t.Fatalf("group order = %v, want %v", waits, want)
	}
	if got, want := cellIDs(open), []domain.ID{"d-human", "d-open", "d-w9", "d-w10", "d-deps"}; !slices.Equal(got, want) {
		t.Errorf("open cells = %v, want %v (natural handle order inside a group)", got, want)
	}
	deliv := stageOf(kra, domain.DossierDelivered)
	if got, want := cellIDs(deliv), []domain.ID{"d-l3", "d-rev"}; !slices.Equal(got, want) {
		t.Errorf("delivered cells = %v, want %v (l3 before l2)", got, want)
	}
	for _, s := range kra.Stages {
		n := 0
		for _, g := range s.Groups {
			n += g.Count
		}
		if n != s.Count || len(cellIDs(s)) != s.Count {
			t.Errorf("stage %s: groups sum %d, count %d, cells %d", s.State, n, s.Count, len(cellIDs(s)))
		}
	}
}

func TestBoardCountsAgreeWithKRProgress(t *testing.T) {
	board := boardFixture()
	fleet := map[domain.DossierState]int{}
	for _, l := range board.Lanes {
		lane := map[domain.DossierState]int{}
		for _, kr := range l.KeyResults {
			p := kr.Progress
			by := map[domain.DossierState]int{domain.DossierOpen: p.OpenCount, domain.DossierRunning: p.RunningCount, domain.DossierDelivered: p.DeliveredCount, domain.DossierConfirmed: p.ConfirmedCount, domain.DossierParked: p.ParkedCount}
			for _, s := range kr.Stages {
				if s.Count != by[s.State] {
					t.Errorf("kr %s stage %s count %d != progress %d", p.KeyResult.ID, s.State, s.Count, by[s.State])
				}
				lane[s.State] += s.Count
				fleet[s.State] += s.Count
			}
		}
		for _, s := range l.Stages {
			if s.Count != lane[s.State] {
				t.Errorf("objective %s stage %s rollup %d != %d", l.Objective.ID, s.State, s.Count, lane[s.State])
			}
		}
	}
	for _, s := range board.Stages {
		if s.Count != fleet[s.State] {
			t.Errorf("fleet stage %s = %d, want %d", s.State, s.Count, fleet[s.State])
		}
	}
	if fleet[domain.DossierOpen] != 5 || fleet[domain.DossierDelivered] != 2 || fleet[domain.DossierConfirmed] != 1 {
		t.Errorf("fleet totals: %v", fleet)
	}
	// A KR with no dossiers still carries every stage, at zero.
	if b := board.Lanes[1].KeyResults; len(b) != 2 || b[1].Progress.KeyResult.ID != "kr-c" || stageOf(b[1], domain.DossierParked).Count != 0 {
		t.Errorf("empty KR: %+v", b)
	}
	// Cancelled dossiers appear in KRProgress only.
	if b := board.Lanes[1].KeyResults[0]; b.Progress.CancelledCount != 1 || len(cellIDs(stageOf(b, domain.DossierParked)))+len(cellIDs(stageOf(b, domain.DossierConfirmed))) != 2 {
		t.Errorf("kr-b: %+v", b.Progress)
	}
}

func TestBoardCellsCarryLabelAndWorkerOnlyWhileInFlight(t *testing.T) {
	board := boardFixture()
	kra := board.Lanes[0].KeyResults[0]
	run := stageOf(kra, domain.DossierRunning).Groups[0].Cells[0]
	if run.Label != "W2" || run.Handle != "O1.KR1.W2" || run.Goal != "goal d-run" || run.Worker == nil ||
		run.Worker.NodeID != "node-1" || run.Worker.Runtime != "claude" || *run.Worker.Model != "opus" || run.Worker.Role != domain.RunWorker {
		t.Errorf("running cell: %+v worker=%+v", run, run.Worker)
	}
	withWorker := []domain.ID{}
	for _, l := range board.Lanes {
		for _, kr := range l.KeyResults {
			for _, s := range kr.Stages {
				for _, g := range s.Groups {
					for _, c := range g.Cells {
						if c.Worker != nil {
							withWorker = append(withWorker, c.DossierID)
						}
					}
				}
			}
		}
	}
	slices.Sort(withWorker)
	if want := []domain.ID{"d-rev", "d-run"}; !slices.Equal(withWorker, want) {
		t.Errorf("worker on cells %v, want only in-flight %v", withWorker, want)
	}
	if w := stageOf(kra, domain.DossierDelivered).Groups[1].Cells[0].Worker; w == nil || w.Role != domain.RunReviewer {
		t.Errorf("delivered l2 cell should show the reviewer: %+v", w)
	}
}

func TestBoardOrderingIsDeterministic(t *testing.T) {
	first := boardFixture()
	for range 5 {
		if again := boardFixture(); !equalBoards(first, again) {
			t.Fatal("board projection is not deterministic")
		}
	}
	if l := first.Lanes; len(l) != 2 || l[0].Objective.ID != "o1" || l[1].Objective.ID != "o2" {
		t.Errorf("lanes are not priority-ordered objectives: %+v", l)
	}
	// Critical-path cells lead their group.
	g := domain.BoardGroup{Cells: []domain.BoardCell{{DossierID: "b", Handle: "O1.KR1.W1"}, {DossierID: "a", Handle: "O1.KR1.W2", OnCriticalPath: true}}}
	s := boardStage(domain.DossierOpen, g.Cells)
	if s.Groups[0].Cells[0].DossierID != "a" {
		t.Errorf("critical-path cell not first: %+v", s.Groups[0].Cells)
	}
}

func equalBoards(a, b domain.BoardView) bool {
	ids := func(v domain.BoardView) []domain.ID {
		var out []domain.ID
		for _, l := range v.Lanes {
			for _, kr := range l.KeyResults {
				for _, s := range kr.Stages {
					out = append(out, cellIDs(s)...)
				}
			}
		}
		return out
	}
	return slices.Equal(ids(a), ids(b))
}

// goalsOf builds the goals view of items whose dependencies hold until they are confirmed.
func goalsOf(objs []domain.Objective, krs []domain.KeyResult, ds []domain.Dossier, rows []domain.AuditRow, at time.Time) domain.GoalsView {
	open := map[domain.ID]map[domain.ID]domain.DossierState{}
	byID := indexDossiers(ds)
	for _, d := range ds {
		open[d.ID] = map[domain.ID]domain.DossierState{}
		for _, id := range d.DependsOn {
			if state := byID[id].State; state != domain.DossierConfirmed {
				open[d.ID][id] = state
			}
		}
	}
	return buildGoalsView(objs, krs, ds, rows, at, open)
}
