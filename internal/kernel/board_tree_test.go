package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var treeAsOf = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestBoardDisplayOrderAndCounts(t *testing.T) {
	o := laneObjective("o", 1, 1)
	closed := laneObjective("closed", 2, 1)
	closed.Closed = true
	krs := []domain.KeyResult{{ID: "kr-o", ObjectiveID: o.ID}, {ID: "kr-closed", ObjectiveID: closed.ID}}
	var ds []domain.Dossier
	facts := map[domain.ID]*dossierFacts{}
	var runs []domain.Run
	add := func(id domain.ID, state domain.DossierState, minutes int) {
		d := laneDossier("o", "O1.KR1."+string(id), state)
		d.ID = id
		f := &dossierFacts{}
		if minutes > 0 {
			f.changedAt = treeAsOf.Add(-time.Duration(minutes) * time.Minute)
		}
		if state == domain.DossierRunning {
			leased := f.changedAt.Add(-time.Hour)
			run := domain.Run{ID: "run-" + id, DossierID: &d.ID, Role: domain.RunWorker, LeaseEpoch: 1,
				LeasedAt: &leased, NodeID: "node", Model: ptr("alpha")}
			runs = append(runs, run)
			f.runs = []domain.Run{run}
		}
		facts[id] = f
		ds = append(ds, d)
	}
	add("W1", domain.DossierConfirmed, 1)
	add("W2", domain.DossierRunning, 40)
	add("W3", domain.DossierParked, 2)
	add("W4", domain.DossierOpen, 1)
	ds[3].DependsOn = []domain.ID{"W5"}
	add("W5", domain.DossierDelivered, 8)
	ds[4].WaitingOn = domain.WaitHuman
	add("W6", domain.DossierCancelled, 1)
	add("W7", domain.DossierRunning, 10)
	add("W8", domain.DossierOpen, 0)
	add("W9", domain.DossierOpen, 2)
	add("W10", domain.DossierOpen, 1)
	ds = append(ds, laneDossier("closed", "O2.KR1.W1", domain.DossierConfirmed))
	board := buildBoardView(goalsOf([]domain.Objective{o, closed}, krs, ds, nil, treeAsOf), runs, facts)
	kr := board.Lanes[0].KeyResults[0]
	want := domain.BoardCounts{Running: 2, Person: 1, Blocked: 1, Queued: 4, Landed: 1}
	equal(t, "KR counts", kr.Counts, want)
	equal(t, "objective counts", board.Lanes[0].Counts, want)
	equal(t, "board counts", board.Counts, want)
	equal(t, "closed objective", board.Lanes[1].Counts.Landed, 1)
	equal(t, "latest", kr.LatestRunning, "W7")
	equal(t, "worker", kr.Rows[6].Worker.NodeID, "node")
	equal(t, "model", *kr.Rows[6].Worker.Model, "alpha")
	equal(t, "lease", kr.Rows[6].RunningSince.Value.Equal(*runs[1].LeasedAt), true)
	equal(t, "parked word", kr.Rows[2].Headline.Kind, "parked")
	equal(t, "standing seconds", *board.Holds[0].StandingSeconds.Value, 480)
	equal(t, "waiting for person", kr.Rows[4].DisplayState, "person")
	equal(t, "held by dependency", kr.Rows[3].DisplayState, "blocked")
	equal(t, "cancelled", kr.Rows[5].DisplayState, "")
	equal(t, "cancelled rank", kr.Rows[5].DisplayRank, 0)
	order := []domain.ID{"W7", "W2", "W5", "W4", "W10", "W3", "W9", "W8", "W1"}
	for i, row := range kr.Rows {
		equal(t, "handle order", row.DossierID, ds[i].ID)
		equal(t, string(row.DossierID), row.DisplayRank, slices.Index(order, row.DossierID)+1)
		equal(t, "first "+string(row.DossierID), row.First, row.DisplayRank > 0 && row.DisplayRank <= 8)
	}
}

func treeBoard(objs []domain.Objective, ds []domain.Dossier) domain.BoardView {
	var krs []domain.KeyResult
	for _, o := range objs {
		krs = append(krs, domain.KeyResult{ID: domain.ID("kr-" + string(o.ID)), ObjectiveID: o.ID})
	}
	facts := make(map[domain.ID]*dossierFacts, len(ds))
	for _, d := range ds {
		if d.State == domain.DossierRunning {
			id := d.ID
			facts[d.ID] = &dossierFacts{runs: []domain.Run{{
				ID: "run-" + d.ID, DossierID: &id, Role: domain.RunWorker,
				IntentRev: 1, QueuedAt: treeAsOf, LeasedAt: &treeAsOf, LeaseEpoch: 1,
			}}}
		}
	}
	return buildBoardView(goalsOf(objs, krs, ds, nil, treeAsOf), nil, facts)
}

func TestBoardTreeProgressExcludesCancelledAndRollsUp(t *testing.T) {
	objs := []domain.Objective{laneObjective("o", 1, 1)}
	var ds []domain.Dossier
	add := func(n int, st domain.DossierState, wait domain.WaitingOn) {
		for range n {
			d := laneDossier("o", "O1.KR1.W"+string(rune('A'+len(ds))), st)
			d.WaitingOn = wait
			ds = append(ds, d)
		}
	}
	add(25, domain.DossierConfirmed, domain.WaitNone)
	add(5, domain.DossierCancelled, domain.WaitNone)
	b := treeBoard(objs, ds)
	tp := b.Lanes[0].KeyResults[0].Tree
	if tp.Scope != 25 || tp.Landed != 25 || tp.Cancelled != 5 || tp.Ratio.Value == nil || *tp.Ratio.Value != 1.0 {
		t.Fatalf("tree = %+v", tp)
	}

	add(2, domain.DossierRunning, domain.WaitNone)
	add(1, domain.DossierDelivered, domain.WaitHuman)
	add(3, domain.DossierOpen, domain.WaitDeps)
	add(1, domain.DossierParked, domain.WaitHuman)
	b = treeBoard(append(objs, laneObjective("p", 2, 1)), append(ds, laneDossier("p", "O2.KR1.W1", domain.DossierOpen)))
	var sum domain.TreeProgress
	for _, l := range b.Lanes {
		sum = domain.TreeProgress{}
		for _, kr := range l.KeyResults {
			p := kr.Tree
			if p.Landed+p.Running+p.NeedsHuman+p.Waiting+p.Parked != p.Scope {
				t.Fatalf("%s parts do not sum to scope: %+v", l.Objective.ID, p)
			}
			sum = addProgress(sum, p)
		}
		sum.Ratio = l.Progress.Ratio
		if sum != l.Progress {
			t.Fatalf("lane %+v != sum of KRs %+v", l.Progress, sum)
		}
	}
	got := b.Lanes[0].Progress
	if got.Scope != 32 || got.Running != 2 || got.NeedsHuman != 1 || got.Waiting != 3 || got.Parked != 1 {
		t.Fatalf("lane = %+v", got)
	}
	if empty := treeBoard([]domain.Objective{laneObjective("e", 1, 1)}, nil).Lanes[0].Progress; empty.Ratio.Value != nil || empty.Ratio.Unavailable == "" {
		t.Fatalf("empty scope ratio = %+v", empty.Ratio)
	}
}

func TestBoardCellHeadlineAndDistinctTitles(t *testing.T) {
	objs := []domain.Objective{laneObjective("o", 1, 1)}
	long := "Goal: " + strings.Repeat("shared prefix ", 8)
	a := laneDossier("o", "O1.KR1.W1", domain.DossierDelivered)
	a.WaitingOn = domain.WaitHuman
	a.Intent.Goal = long + "alpha change"
	b := laneDossier("o", "O1.KR1.W2", domain.DossierOpen)
	b.Intent.Goal = long + "beta change"
	c := laneDossier("o", "O1.KR1.W3", domain.DossierOpen)
	c.Intent.Goal = "Add a thing. Then more."
	rows := treeBoard(objs, []domain.Dossier{a, b, c}).Lanes[0].KeyResults[0].Rows
	if rows[0].Title == rows[1].Title {
		t.Fatalf("titles collide: %q", rows[0].Title)
	}
	for _, r := range rows {
		if n := len([]rune(r.Title)); n == 0 || n > 72 || strings.HasPrefix(r.Title, "Goal:") {
			t.Fatalf("bad title %q", r.Title)
		}
	}
	if rows[2].Title != "Add a thing" {
		t.Fatalf("title = %q", rows[2].Title)
	}
	h := rows[0].Headline
	if h.Stage != domain.StageConfirm || h.Status != domain.PipelineWaitingHuman || !rows[0].NeedsHuman || rows[1].NeedsHuman {
		t.Fatalf("headline = %+v needs=%v", h, rows[0].NeedsHuman)
	}
}
