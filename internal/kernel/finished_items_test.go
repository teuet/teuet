package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// rowCountStore counts the rows of each list of history that a view reads.
type rowCountStore struct {
	store.Store
	rows map[string]int
}

func (s *rowCountStore) reset() { s.rows = map[string]int{} }

func (s *rowCountStore) View(ctx context.Context, fn func(store.Reader) error) error {
	return s.Store.View(ctx, func(r store.Reader) error { return fn(rowCountReader{r, s}) })
}

type rowCountReader struct {
	store.Reader
	s *rowCountStore
}

func counted[T any](s *rowCountStore, list string) func([]T, error) ([]T, error) {
	return func(rows []T, err error) ([]T, error) {
		s.rows[list] += len(rows)
		return rows, err
	}
}

func (r rowCountReader) GoalDossiers(ctx context.Context, limit int) ([]domain.Dossier, error) {
	return counted[domain.Dossier](r.s, "GoalDossiers")(r.Reader.GoalDossiers(ctx, limit))
}
func (r rowCountReader) EvidenceIDs(ctx context.Context, f store.AuditFilter) ([]domain.ID, error) {
	return counted[domain.ID](r.s, "EvidenceIDs")(r.Reader.EvidenceIDs(ctx, f))
}
func (r rowCountReader) ClosedProgress(ctx context.Context) (map[domain.ID]domain.KRProgress, error) {
	progress, err := r.Reader.ClosedProgress(ctx)
	r.s.rows["ClosedProgress"] += len(progress)
	return progress, err
}
func (r rowCountReader) ProfileDossiers(ctx context.Context) (map[domain.ID]domain.Dossier, error) {
	items, err := r.Reader.ProfileDossiers(ctx)
	r.s.rows["ProfileDossiers"] += len(items)
	return items, err
}
func (r rowCountReader) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	return counted[domain.Dossier](r.s, "Dossiers")(r.Reader.Dossiers(ctx))
}
func (r rowCountReader) ActiveDossiers(ctx context.Context) ([]domain.Dossier, error) {
	return counted[domain.Dossier](r.s, "ActiveDossiers")(r.Reader.ActiveDossiers(ctx))
}
func (r rowCountReader) DossiersByID(ctx context.Context, ids []domain.ID) ([]domain.Dossier, error) {
	return counted[domain.Dossier](r.s, "DossiersByID")(r.Reader.DossiersByID(ctx, ids))
}
func (r rowCountReader) ActiveRuns(ctx context.Context) ([]domain.Run, error) {
	return counted[domain.Run](r.s, "ActiveRuns")(r.Reader.ActiveRuns(ctx))
}
func (r rowCountReader) TeamDossiers(ctx context.Context, ids []domain.ID, window domain.TimeRange) ([]domain.Dossier, error) {
	return counted[domain.Dossier](r.s, "TeamDossiers")(r.Reader.TeamDossiers(ctx, ids, window))
}
func (r rowCountReader) TeamVerdicts(ctx context.Context) ([]domain.Verdict, error) {
	return counted[domain.Verdict](r.s, "TeamVerdicts")(r.Reader.TeamVerdicts(ctx))
}
func (r rowCountReader) TeamAudit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	return counted[domain.AuditRow](r.s, "TeamAudit")(r.Reader.TeamAudit(ctx, filter))
}
func (r rowCountReader) PoolProfiles(ctx context.Context, pools []domain.PoolSnapshot) ([]store.PoolProfile, error) {
	return counted[store.PoolProfile](r.s, "PoolProfiles")(r.Reader.PoolProfiles(ctx, pools))
}
func (r rowCountReader) DerivedTitlePeers(ctx context.Context, kr domain.ID) ([]domain.DAGNode, error) {
	return counted[domain.DAGNode](r.s, "DerivedTitlePeers")(r.Reader.DerivedTitlePeers(ctx, kr))
}
func (r rowCountReader) Run(ctx context.Context, id domain.ID) (domain.Run, error) {
	r.s.rows["Run"]++
	return r.Reader.Run(ctx, id)
}
func (r rowCountReader) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	r.s.rows["Dossier"]++
	return r.Reader.Dossier(ctx, id)
}
func (r rowCountReader) Runs(ctx context.Context, item *domain.ID) ([]domain.Run, error) {
	return counted[domain.Run](r.s, "Runs")(r.Reader.Runs(ctx, item))
}
func (r rowCountReader) RunsOf(ctx context.Context, items []domain.ID, since time.Time) ([]domain.Run, error) {
	return counted[domain.Run](r.s, "RunsOf")(r.Reader.RunsOf(ctx, items, since))
}
func (r rowCountReader) PipelineEvents(ctx context.Context, ids []domain.ID) ([]domain.AuditRow, error) {
	return counted[domain.AuditRow](r.s, "PipelineEvents")(r.Reader.PipelineEvents(ctx, ids))
}
func (r rowCountReader) PipelineRuns(ctx context.Context, scopes []store.PipelineScope) ([]store.PipelineRun, error) {
	return counted[store.PipelineRun](r.s, "PipelineRuns")(r.Reader.PipelineRuns(ctx, scopes))
}
func (r rowCountReader) WorkingSeconds(ctx context.Context, at time.Time) (map[domain.ID]float64, error) {
	totals, err := r.Reader.WorkingSeconds(ctx, at)
	r.s.rows["WorkingSeconds"] += len(totals)
	return totals, err
}
func (r rowCountReader) Audit(ctx context.Context, f store.AuditFilter) ([]domain.AuditRow, error) {
	return counted[domain.AuditRow](r.s, "Audit")(r.Reader.Audit(ctx, f))
}
func (r rowCountReader) SideEffects(ctx context.Context, f store.SideEffectFilter) ([]domain.SideEffect, error) {
	return counted[domain.SideEffect](r.s, "SideEffects")(r.Reader.SideEffects(ctx, f))
}
func (r rowCountReader) NotesOf(ctx context.Context, items []domain.ID) ([]store.Note, error) {
	return counted[store.Note](r.s, "NotesOf")(r.Reader.NotesOf(ctx, items))
}
func (r rowCountReader) ArtifactLinks(ctx context.Context, item domain.ID) ([]domain.ArtifactLink, error) {
	return counted[domain.ArtifactLink](r.s, "ArtifactLinks")(r.Reader.ArtifactLinks(ctx, item))
}
func (r rowCountReader) Artifacts(ctx context.Context) ([]domain.Artifact, error) {
	return counted[domain.Artifact](r.s, "Artifacts")(r.Reader.Artifacts(ctx))
}
func (r rowCountReader) ProbeResultsOf(ctx context.Context, items []domain.ID) ([]domain.ProbeResult, error) {
	return counted[domain.ProbeResult](r.s, "ProbeResultsOf")(r.Reader.ProbeResultsOf(ctx, items))
}
func (r rowCountReader) VerdictsOf(ctx context.Context, items []domain.ID) ([]domain.Verdict, error) {
	return counted[domain.Verdict](r.s, "VerdictsOf")(r.Reader.VerdictsOf(ctx, items))
}
func (r rowCountReader) RecentRelayedVerdicts(ctx context.Context, item *domain.ID, limit, offset int) ([]domain.Verdict, error) {
	return counted[domain.Verdict](r.s, "RecentRelayedVerdicts")(r.Reader.RecentRelayedVerdicts(ctx, item, limit, offset))
}
func (r rowCountReader) Asks(ctx context.Context, item *domain.ID) ([]domain.Ask, error) {
	return counted[domain.Ask](r.s, "Asks")(r.Reader.Asks(ctx, item))
}
func (r rowCountReader) PendingAsks(ctx context.Context) ([]domain.Ask, error) {
	return counted[domain.Ask](r.s, "PendingAsks")(r.Reader.PendingAsks(ctx))
}
func (r rowCountReader) AuditFindings(ctx context.Context, item *domain.ID) ([]domain.AuditFinding, error) {
	return counted[domain.AuditFinding](r.s, "AuditFindings")(r.Reader.AuditFindings(ctx, item))
}
func (r rowCountReader) AuditFindingsOf(ctx context.Context, items []domain.ID) ([]domain.AuditFinding, error) {
	return counted[domain.AuditFinding](r.s, "AuditFindingsOf")(r.Reader.AuditFindingsOf(ctx, items))
}
func (r rowCountReader) PendingFindings(ctx context.Context) ([]domain.AuditFinding, error) {
	return counted[domain.AuditFinding](r.s, "PendingFindings")(r.Reader.PendingFindings(ctx))
}

func TestFleetHistoryReads(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	db := &rowCountStore{Store: l.db}
	measure := func() map[string]map[string]int {
		svc := l.service(db)
		db.reset()
		now := unwrap(svc.Now(t.Context(), "alice"))(t)
		if len(now.PoolProfiles) == 0 {
			t.Fatal("missing pool history")
		}
		status := db.rows
		out := map[string]map[string]int{"now": status}
		for name, filter := range map[string]TeamFilter{
			"team":        {},
			"recent team": {Window: domain.TimeRange{From: l.clock.at.Add(-24 * time.Hour)}},
		} {
			db.reset()
			team := unwrap(l.service(db).TeamView(t.Context(), filter))(t)
			if team.Decisions.Total == 0 {
				t.Fatal("missing decisions")
			}
			out[name] = db.rows
		}
		return out
	}
	before := measure()
	at := l.clock.at
	l.clock.at = at.Add(-60 * 24 * time.Hour)
	l.finish(100, 0)
	l.clock.at = at
	after := measure()
	// Both views need the new earliest item for the cost window. Unfiltered
	// Decisions also groups every landing and reports the exact total.
	equal(t, "additional team items", after["team"]["TeamDossiers"]-before["team"]["TeamDossiers"], 91)
	equal(t, "additional recent team items", after["recent team"]["TeamDossiers"]-before["recent team"]["TeamDossiers"], 1)
	for _, name := range []string{"team", "recent team"} {
		delete(before[name], "TeamDossiers")
		delete(after[name], "TeamDossiers")
	}
	// The fixture has no explicit titles. The shared title resolver needs the
	// goals of its peers to disambiguate a collision, including closed items.
	equal(t, "additional title peers", after["now"]["DerivedTitlePeers"]-before["now"]["DerivedTitlePeers"], 100)
	delete(before["now"], "DerivedTitlePeers")
	delete(after["now"], "DerivedTitlePeers")
	for name, rows := range before {
		if !maps.Equal(rows, after[name]) {
			t.Errorf("%s reads more with old history:\n%v\n%v", name, rows, after[name])
		}
	}
}

func TestDecisionHistoryReads(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	db := &rowCountStore{Store: l.db}
	svc := l.service(db)
	ctx, l3 := t.Context(), domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	views := map[string]func() error{
		"attention": func() error { _, err := svc.AttentionView(ctx, alicePerson, "alice"); return err },
		"wait":      func() error { _, err := svc.WaitInbox(ctx, l3, WaitInboxRequest{Cursor: 60}); return err },
		"goals":     func() error { _, err := svc.GoalsView(ctx); return err },
		"brief": func() error {
			return db.View(ctx, func(r store.Reader) error {
				_, err := svc.buildBrief(ctx, r, "alice", l.clock.at, l3BriefTopLimit)
				return err
			})
		},
	}
	// The outbox has the same news for the waiting call in both measurements.
	measure := func() map[string]map[string]int {
		// Keep the cost comparison's lifetime reads visible, including the
		// first read and the audit tail after items finish.
		db.reset()
		check(t, db.View(ctx, func(r store.Reader) error { _, _, err := svc.runHistory.read(ctx, r); return err }))
		out := map[string]map[string]int{"history": db.rows}
		for name, view := range views {
			db.reset()
			check(t, view())
			out[name] = db.rows
		}
		return out
	}
	before := measure()
	const finished = 100
	l.finish(finished, 0)
	after := measure()
	equal(t, "runs read from the audit tail", after["history"]["Run"]-before["history"]["Run"], 730)
	equal(t, "full runs on a repeat read", after["history"]["Runs"], 0)
	for name := range views {
		if name == "wait" {
			equal(t, "wait dependency reloads", before[name]["DossiersByID"], 0)
			equal(t, "additional wait items", after[name]["Dossiers"]-before[name]["Dossiers"], finished)
			delete(before[name], "Dossiers")
			delete(after[name], "Dossiers")
		}
		// The fixture puts all untitled items in one KR. A derived title
		// can change when a new peer has the same first clause.
		if name == "attention" || name == "brief" {
			equal(t, "additional title peers", after[name]["DerivedTitlePeers"]-before[name]["DerivedTitlePeers"], finished)
			delete(before[name], "DerivedTitlePeers")
			delete(after[name], "DerivedTitlePeers")
		}
		if name == "goals" {
			equal(t, "additional goal items", after[name]["GoalDossiers"]-before[name]["GoalDossiers"], finished)
			equal(t, "additional tier samples", after[name]["WorkingSeconds"]-before[name]["WorkingSeconds"], 90)
			equal(t, "additional evidence IDs", after[name]["EvidenceIDs"]-before[name]["EvidenceIDs"], 470)
			for _, key := range []string{"GoalDossiers", "WorkingSeconds", "EvidenceIDs"} {
				delete(before[name], key)
				delete(after[name], key)
			}
		}
		if name == "attention" {
			equal(t, "additional cost inputs", after[name]["ProfileDossiers"]-before[name]["ProfileDossiers"], 90)
			delete(before[name], "ProfileDossiers")
			delete(after[name], "ProfileDossiers")
		}
		if !maps.Equal(before[name], after[name]) {
			t.Errorf("%s reads more with %d more finished items:\n%v\n%v", name, finished, before[name], after[name])
		}
	}

	// The live path has to keep the same lines for pending questions and
	// findings on closed items, as well as the counts in the brief.
	var full workFacts
	check(t, l.db.View(ctx, func(r store.Reader) error {
		full = unwrap(svc.readLiveWork(ctx, r, l.clock.at, unwrap(r.Dossiers(ctx))(t)))(t)
		full.goals = unwrap(loadGoals(ctx, r, full.dossiers, full.open, nil, full.asOf))(t)
		full.titles = dagTitles(full.goals.DAG)
		brief := unwrap(svc.buildBrief(ctx, r, "alice", l.clock.at, l3BriefTopLimit))(t)
		want := briefObjective(full.goals.Objectives[0], l3BriefTopLimit)
		equal(t, "brief progress", string(unwrap(json.Marshal(brief.Objectives[0]))(t)), string(unwrap(json.Marshal(want))(t)))
		return nil
	}))
	for _, member := range []domain.ID{"alice", "bob"} {
		attention := unwrap(svc.AttentionView(ctx, alicePerson, member))(t)
		want := buildAttentionView(full, member)
		svc.explain(ctx, want.Owner)
		svc.explain(ctx, want.L3)
		equal(t, "owner decisions", string(unwrap(json.Marshal(attention.Owner))(t)), string(unwrap(json.Marshal(want.Owner))(t)))
		equal(t, "supervisor decisions", string(unwrap(json.Marshal(attention.L3))(t)), string(unwrap(json.Marshal(want.L3))(t)))
	}
}

func TestBoardFinishedHistory(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	db := &rowCountStore{Store: l.db}
	svc := l.service(db)
	l.finish(30, 0)
	read := func() string {
		db.reset()
		board := unwrap(svc.BoardView(t.Context(), "alice"))(t)
		// Compare every stage with the full-history path, including the
		// distinction between no receipts and an unverified delivery.
		check(t, l.db.View(t.Context(), func(r store.Reader) error {
			w := fullHistory(t, svc, r, l.clock.at)
			want := buildBoardView(w.goals, w.runs, w.facts)
			for i, lane := range board.Lanes {
				for j, kr := range lane.KeyResults {
					for k, cell := range kr.Rows {
						full := want.Lanes[i].KeyResults[j].Rows[k]
						if !slices.Equal(unwrap(json.Marshal(cell))(t), unwrap(json.Marshal(full))(t)) {
							t.Errorf("cell %s differs from full history", cell.DossierID)
						}
					}
				}
			}
			return nil
		}))
		return string(unwrap(json.Marshal(board))(t))
	}
	before := read()
	rows := db.rows
	equal(t, "board dependency reloads", rows["DossiersByID"], 0)
	l.write(func() {
		for i := range 30 {
			id := domain.ID(fmt.Sprintf("past-%05d", i))
			for range 10 {
				check(t, l.tx.AppendEvent(t.Context(), l.event(domain.EventDossierTouched, domain.EntityDossier, id, id, l.clock.at)))
			}
		}
	})
	if got := read(); got != before {
		t.Error("unrelated activity changed the board")
	}
	if !maps.Equal(rows, db.rows) {
		t.Errorf("finished history increased reads from %v to %v", rows, db.rows)
	}

	// Retries in the present round change the count, but not the last worker.
	l.write(func() {
		d := unwrap(l.tx.Dossier(t.Context(), "past-00000"))(t)
		for i := range 20 {
			l.run(domain.ID(fmt.Sprintf("retry-%d", i)), d, domain.RunWorker, domain.RunFailed, "fake", d.CreatedAt.Add(21*time.Minute))
		}
	})
	board := read()
	if !maps.Equal(rows, db.rows) {
		t.Errorf("retries increased reads from %v to %v", rows, db.rows)
	}
	if !strings.Contains(board, `"attempts":21`) || !strings.Contains(board, "past-00000-work-2") {
		t.Error("board lost the retry count or the last worker")
	}
}

// fullHistory is the reference for the scoped readers. Keep the same ledger
// snapshot but include every item's runs, effects and events in the projection.
func fullHistory(t *testing.T, svc *service, r store.Reader, at time.Time) workFacts {
	t.Helper()
	ctx := t.Context()
	w := workFacts{asOf: at}
	w.dossiers = unwrap(r.Dossiers(ctx))(t)
	w.byID = indexDossiers(w.dossiers)
	w.ids = dossierIDs(w.dossiers)
	w.asks = unwrap(r.PendingAsks(ctx))(t)
	check(t, routeAsks(ctx, r, w.asks, at))
	w.krs = unwrap(r.KeyResults(ctx))(t)
	w.open = unwrap(openDependencies(ctx, r, w.dossiers, w.byID))(t)
	w.goals = unwrap(loadGoals(ctx, r, w.dossiers, w.open, nil, at))(t)
	w.titles = dagTitles(w.goals.DAG)
	w.runs = unwrap(r.Runs(ctx, nil))(t)
	w.effects = unwrap(r.SideEffects(ctx, store.SideEffectFilter{}))(t)
	kinds := slices.Concat(statusAuditKinds, pipelineAuditKinds, []domain.EventKind{domain.EventProbeRecorded})
	rows := unwrap(r.Audit(ctx, store.AuditFilter{Kinds: kinds}))(t)
	for _, row := range rows {
		if slices.Contains(statusAuditKinds, row.Kind) {
			w.rows = append(w.rows, row)
		}
	}
	check(t, w.collectFacts(ctx, r, rows))
	check(t, svc.loadStatusWaits(ctx, r, &w))
	w.requesters = unwrap(workRequesters(ctx, r, w.asks))(t)
	w.members = unwrap(r.TeamMembers(ctx))(t)
	w.groups = unwrap(svc.cfg.Inbox.Aggregate(ctx, routedAsks{r, w.asks}, at))(t)
	return w
}

// TestUnfinishedHistoryGivesTheSameWork compares the work read with the history of every item and
// with that of the unfinished ones, on a ledger with an item in each stage.
func TestUnfinishedHistoryGivesTheSameWork(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	l.finish(30, 0)
	svc := l.service(l.db)
	read := func(all bool) (out []string) {
		check(t, l.db.View(t.Context(), func(r store.Reader) error {
			var w workFacts
			if all {
				w = fullHistory(t, svc, r, l.clock.at)
			} else {
				w = unwrap(svc.readLiveWork(t.Context(), r, l.clock.at, unwrap(r.Dossiers(t.Context()))(t)))(t)
			}
			w.goals = unwrap(loadGoals(t.Context(), r, w.dossiers, w.open, nil, w.asOf))(t)
			w.titles = dagTitles(w.goals.DAG)
			for _, part := range []any{w.waits, w.goals, peopleLines(w), statusLines(w, "alice"), statusLines(w, "bob"), statusLines(w, "")} {
				out = append(out, string(unwrap(json.MarshalIndent(part, "", " "))(t)))
			}
			return nil
		}))
		return out
	}
	all, unfinished := read(true), read(false)
	for i, part := range []string{"waits", "goals", "people", "alice's lines", "bob's lines", "all lines"} {
		if all[i] != unfinished[i] {
			t.Errorf("%s differ:\nevery item: %s\nunfinished: %s", part, all[i], unfinished[i])
		}
	}
	// What a view shows of finished items is there without their history.
	for _, want := range []string{"finding-passed-late", "changed-below", "asked-still", "unmerged-first", "needed"} {
		if !strings.Contains(strings.Join(unfinished, "\n"), want) {
			t.Errorf("the ledger no longer shows %s", want)
		}
	}
}

// TestStatusCountsShortcutsOfItemsConfirmedSince holds that status counts the failed shortcuts of the
// last day over all items, also those confirmed since, and none from before that day.
func TestStatusCountsShortcutsOfItemsConfirmedSince(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	l.write(func() {
		for item, age := range map[domain.ID]time.Duration{"just-now": recentRuns - time.Minute, "found": recentRuns + time.Minute} {
			equal(t, "state of "+string(item), unwrap(l.tx.Dossier(t.Context(), item))(t).State, domain.DossierConfirmed)
			ev := l.event(domain.EventRunCompleted, domain.EntityRun, item+"-work-1", item, l.clock.at.Add(-age))
			ev.Detail.Changes = []domain.FieldChange{{Field: domain.ReceiptShortcutsField, After: json.RawMessage(`{"resume":"unknown session"}`)}}
			check(t, l.tx.AppendEvent(t.Context(), ev))
		}
	})
	want := map[domain.Shortcut]domain.ShortcutCount{domain.ShortcutResume: {Failed: 1, Tried: 1}}
	if got := unwrap(l.service(l.db).Now(t.Context(), "alice"))(t).Shortcuts; !maps.Equal(got, want) {
		t.Errorf("shortcuts = %v, want %v", got, want)
	}
}

// TestRunHistoryFollowsTheLedger reads the kept history after each kind of change and compares it
// with one read from the start.
func TestRunHistoryFollowsTheLedger(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	kept := &runHistory{}
	same := func(step string) {
		t.Helper()
		check(t, l.db.View(t.Context(), func(r store.Reader) error {
			runs, delivered, err := kept.read(t.Context(), r)
			check(t, err)
			wantRuns, wantDelivered, err := new(runHistory).read(t.Context(), r)
			check(t, err)
			got, want := fmt.Sprint(string(unwrap(json.Marshal(runs))(t)), delivered), fmt.Sprint(string(unwrap(json.Marshal(wantRuns))(t)), wantDelivered)
			if got != want {
				t.Fatalf("after %s:\n got %s\nwant %s", step, got, want)
			}
			return nil
		}))
	}
	same("the first read")
	l.finish(3, 0)
	same("more finished items")
	l.write(func() {
		run := unwrap(l.tx.Run(t.Context(), "running-work"))(t)
		run.EndedAt, run.Outcome = &l.clock.at, new(domain.RunSucceeded)
		check(t, l.tx.UpdateRun(t.Context(), run.LeaseEpoch, run, l.event(domain.EventRunCompleted, domain.EntityRun, run.ID, "running", l.clock.at)))
		l.deliver(unwrap(l.tx.Dossier(t.Context(), "running"))(t), run.ID, l.clock.at)
	})
	same("a delivery")
}
