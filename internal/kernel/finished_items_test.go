package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// rowCountStore counts the rows of each list of history that a view reads, and those it reads again.
type rowCountStore struct {
	store.Store
	rows map[string]int
	seen map[string]bool
}

func (s *rowCountStore) reset() { s.rows, s.seen = map[string]int{}, map[string]bool{} }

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
		for _, row := range rows {
			raw, _ := json.Marshal(row)
			key := fmt.Sprintf("%T %s", row, raw)
			if s.seen[key] {
				s.rows["again"]++
			}
			s.seen[key] = true
		}
		return rows, err
	}
}

func countedOne[T any](s *rowCountStore, list string) func(T, error) (T, error) {
	return func(row T, err error) (T, error) {
		if err == nil {
			_, _ = counted[T](s, list)([]T{row}, nil)
		}
		return row, err
	}
}

func (r rowCountReader) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	return counted[domain.Dossier](r.s, "Dossiers")(r.Reader.Dossiers(ctx))
}
func (r rowCountReader) Run(ctx context.Context, id domain.ID) (domain.Run, error) {
	return countedOne[domain.Run](r.s, "Run")(r.Reader.Run(ctx, id))
}
func (r rowCountReader) Dossier(ctx context.Context, id domain.ID) (domain.Dossier, error) {
	return countedOne[domain.Dossier](r.s, "Dossier")(r.Reader.Dossier(ctx, id))
}
func (r rowCountReader) Runs(ctx context.Context, item *domain.ID) ([]domain.Run, error) {
	return counted[domain.Run](r.s, "Runs")(r.Reader.Runs(ctx, item))
}
func (r rowCountReader) RunsOf(ctx context.Context, items []domain.ID, since time.Time) ([]domain.Run, error) {
	return counted[domain.Run](r.s, "RunsOf")(r.Reader.RunsOf(ctx, items, since))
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
func (r rowCountReader) ProbeResults(ctx context.Context, item domain.ID) ([]domain.ProbeResult, error) {
	return counted[domain.ProbeResult](r.s, "ProbeResults")(r.Reader.ProbeResults(ctx, item))
}
func (r rowCountReader) Verdicts(ctx context.Context, item domain.ID) ([]domain.Verdict, error) {
	return counted[domain.Verdict](r.s, "Verdicts")(r.Reader.Verdicts(ctx, item))
}
func (r rowCountReader) SideEffect(ctx context.Context, op domain.Hash) (domain.SideEffect, error) {
	return countedOne[domain.SideEffect](r.s, "SideEffect")(r.Reader.SideEffect(ctx, op))
}
func (r rowCountReader) Ask(ctx context.Context, id domain.ID) (domain.Ask, error) {
	return countedOne[domain.Ask](r.s, "Ask")(r.Reader.Ask(ctx, id))
}
func (r rowCountReader) VerdictsOf(ctx context.Context, items []domain.ID) ([]domain.Verdict, error) {
	return counted[domain.Verdict](r.s, "VerdictsOf")(r.Reader.VerdictsOf(ctx, items))
}
func (r rowCountReader) RecentRelayedVerdicts(ctx context.Context, item *domain.ID, limit, offset int) ([]domain.Verdict, error) {
	return counted[domain.Verdict](r.s, "RecentRelayedVerdicts")(r.Reader.RecentRelayedVerdicts(ctx, item, limit, offset))
}
func (r rowCountReader) RelayedVerdictsSince(ctx context.Context, since time.Time, except []domain.ID) ([]domain.Verdict, error) {
	return counted[domain.Verdict](r.s, "RelayedVerdictsSince")(r.Reader.RelayedVerdictsSince(ctx, since, except))
}
func (r rowCountReader) ActiveRuns(ctx context.Context) ([]domain.Run, error) {
	return counted[domain.Run](r.s, "ActiveRuns")(r.Reader.ActiveRuns(ctx))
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
func (r rowCountReader) AuditFindingsOf(ctx context.Context, items, except []domain.ID) ([]domain.AuditFinding, error) {
	return counted[domain.AuditFinding](r.s, "AuditFindingsOf")(r.Reader.AuditFindingsOf(ctx, items, except))
}
func (r rowCountReader) PendingFindings(ctx context.Context, except []domain.ID) ([]domain.AuditFinding, error) {
	return counted[domain.AuditFinding](r.s, "PendingFindings")(r.Reader.PendingFindings(ctx, except))
}

// TestFinishedItemsAddOnlyTheirOwnRow holds what status, attention, brief and the waiting call read
// against the number of finished items, and that no view, nor the board, reads their history twice.
func TestFinishedItemsAddOnlyTheirOwnRow(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	db := &rowCountStore{Store: l.db}
	svc := l.service(db)
	ctx := t.Context()
	views := l.answers(svc)
	// The outbox has the same news for the waiting call in both measurements.
	measure := func() map[string]map[string]int {
		db.reset()
		check(t, db.View(ctx, func(r store.Reader) error { _, _, err := svc.runHistory.read(ctx, r); return err }))
		out := map[string]map[string]int{}
		for name, view := range views {
			db.reset()
			unwrap(view())(t)
			out[name] = db.rows
		}
		return out
	}
	measure() // the first brief also records that the rules were read
	before := measure()
	const finished = 100
	l.finish(finished, 0)
	after := measure()
	for name := range views {
		if after[name]["Dossiers"] != before[name]["Dossiers"]+finished {
			t.Errorf("%s lists %d items after %d, want each once", name, after[name]["Dossiers"], before[name]["Dossiers"])
		}
		delete(before[name], "Dossiers")
		delete(after[name], "Dossiers")
		if n := after[name]["again"]; n != 0 {
			t.Errorf("%s reads %d rows of history again: %v", name, n, after[name])
		}
		if name == "board" { // shows the pipelines of the finished ones
			continue
		}
		if !maps.Equal(before[name], after[name]) {
			t.Errorf("%s reads more with %d more finished items:\n%v\n%v", name, finished, before[name], after[name])
		}
	}
}

// TestUnfinishedHistoryGivesTheSameWork compares the work read with the history of every item and
// with that of the unfinished ones, on a ledger with an item in each stage.
func TestUnfinishedHistoryGivesTheSameWork(t *testing.T) {
	l := newPastLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	l.finish(30, 0)
	svc := l.service(l.db)
	read := func(finished bool) (out []string) {
		check(t, l.db.View(t.Context(), func(r store.Reader) error {
			w := unwrap(svc.readWork(t.Context(), r, l.clock.at, finished))(t)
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
