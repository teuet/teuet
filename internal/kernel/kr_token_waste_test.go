package kernel

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type krWasteFixture struct {
	t     *testing.T
	db    store.Store
	svc   Service
	clock *manualClock
	ids   *sequentialIDs
	kr    domain.KeyResult
	item  domain.Dossier
}

func newKRWasteFixture(t *testing.T, target string) *krWasteFixture {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, nil, nil)
	objective := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, objective.ID, "Result", domain.GoalFields{
		TargetValue: &target, CurrentValue: new("0 units"),
	}))(t)
	item := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Work"},
	}))(t)
	return &krWasteFixture{t, db, svc, clock, ids, kr, item}
}

func (f *krWasteFixture) report(value string, tokens int64) {
	t := f.t
	t.Helper()
	f.clock.at = f.clock.at.Add(time.Hour)
	if tokens > 0 {
		at := f.clock.at.Add(-time.Minute)
		r := domain.Run{ID: f.ids.NewID(), DossierID: &f.item.ID, Role: domain.RunWorker,
			Runtime: "fake", Cause: domain.RunCauseFirst, IntentRev: 1, NodeID: "node", LeaseEpoch: 1,
			QueuedAt: at, LeasedAt: &at, EndedAt: &at, Outcome: new(domain.RunSucceeded), Tokens: &tokens}
		check(t, f.db.Update(t.Context(), func(tx store.Tx) error {
			return tx.InsertRun(t.Context(), r, processorEvent(f.ids, domain.EventRunQueued, domain.EntityRun, r.ID, r.DossierID, at))
		}))
	}
	check(t, f.svc.EditKeyResult(t.Context(), owner, f.kr.ID, "", domain.GoalFields{CurrentValue: &value}))
}

func (f *krWasteFixture) sweep() []domain.Alert {
	t := f.t
	t.Helper()
	check(t, f.svc.Sweep(t.Context()))
	open := unwrap(read(t.Context(), f.db, func(r store.Reader) ([]domain.Alert, error) {
		return r.Alerts(t.Context(), new(domain.AlertOpen))
	}))(t)
	return slices.DeleteFunc(open, func(a domain.Alert) bool {
		return a.Kind != domain.AlertTokenWaste || !strings.HasPrefix(a.RootCauseKey, "token_waste:kr:")
	})
}

func (f *krWasteFixture) price() {
	f.t.Helper()
	// Distances fall by two each time. The median paid cost is 100 tokens per unit.
	for i, tokens := range []int64{20, 2000, 200, 180, 400} {
		f.report(fmt.Sprintf("%d units", 2*(i+1)), tokens)
	}
}

func TestKRTokenWasteAsksOnceAndResetsAfterProgress(t *testing.T) {
	f := newKRWasteFixture(t, "20 units")
	f.price()
	since := f.clock.at
	f.report("10 units", 200)
	equal(t, "one unchanged report", len(f.sweep()), 0)
	f.report("10 units", 100)
	equal(t, "exactly three times the price", len(f.sweep()), 0)
	f.report("10 units", 100)
	// Consume earlier work news so only the question can wake the supervisor.
	cursor := unwrap(read(t.Context(), f.db, func(r store.Reader) (int64, error) { return r.LatestOutboxCursor(t.Context()) }))(t)
	first := f.sweep()
	equal(t, "one stall alert", len(first), 1)
	equal(t, "falls back to item owner", first[0].Addressee, owner.ID)
	for _, evidence := range []string{`"10 units"`, `"20 units"`, since.Format(time.RFC3339), "400 tokens", "100 tokens per unit"} {
		if !strings.Contains(first[0].Message, evidence) {
			t.Fatalf("alert missing %q: %s", evidence, first[0].Message)
		}
	}
	wake := waitCheckNow(t, f.svc, owner.ID, cursor)
	equal(t, "one wake", wake.Count, 1)
	f.report("9 units", 300)
	equal(t, "still the same question", f.sweep()[0].ID, first[0].ID)
	equal(t, "no second wake", waitCheckNow(t, f.svc, owner.ID, wake.Cursor).Count, 0)
	unwrap(f.svc.AnswerAlert(t.Context(), owner, AlertAnswerRequest{
		AlertID: first[0].ID, Option: "accepted", Reason: "The experiment is worth finishing.",
	}))(t)
	f.report("10 units", 99)
	equal(t, "return to best is still no progress, below double", len(f.sweep()), 0)
	f.report("10 units", 1)
	second := f.sweep()
	equal(t, "ask again at twice the spend at opening", len(second), 1)
	if second[0].ID == first[0].ID {
		t.Fatal("second question reused the answered alert")
	}
	unwrap(f.svc.AnswerAlert(t.Context(), owner, AlertAnswerRequest{
		AlertID: second[0].ID, Option: "changed", Reason: "Try a different approach.", ChangeItem: f.item.ID,
	}))(t)
	f.report("12 units", 0)
	equal(t, "progress clears the stall", len(f.sweep()), 0)
	f.report("12 units", 250)
	f.report("12 units", 250)
	equal(t, "progress resets the spend floor", len(f.sweep()), 1)
	equal(t, "work stays open", unwrap(f.svc.Dossier(t.Context(), f.item.ID))(t).State, domain.DossierOpen)
}

func TestKRTokenWasteIgnoresDipsAndNormalProgress(t *testing.T) {
	f := newKRWasteFixture(t, "20 units")
	f.price()
	for _, pair := range [][2]string{{"9 units", "10 units"}, {"9 units", "11 units"}, {"11 units", "12 units"}} {
		f.report(pair[0], 50)
		equal(t, "short dip", len(f.sweep()), 0)
		f.report(pair[1], 50)
		equal(t, "ongoing value reports", len(f.sweep()), 0)
	}
}

func TestKRTokenWasteFreeImprovementsHaveNoPrice(t *testing.T) {
	f := newKRWasteFixture(t, "20 units")
	ctx := t.Context()
	source := unwrap(f.svc.CreateKeyResult(ctx, owner, f.kr.ObjectiveID, "Source"))(t)
	f.item = unwrap(f.svc.MoveDossier(ctx, owner, f.item.ID, f.item.Rev, source.ID))(t)
	f.price()
	f.item = unwrap(f.svc.MoveDossier(ctx, owner, f.item.ID, f.item.Rev, f.kr.ID))(t)
	f.report("10 units", 500)
	f.report("10 units", 500)
	equal(t, "old spending belongs to the source", len(f.sweep()), 0)
	for i := 11; i < 16; i++ {
		f.report(fmt.Sprint(i), 100)
	}
	f.report("15", 100)
	f.report("15", 150)
	equal(t, "free steps do not lower the paid median", len(f.sweep()), 0)
	bob := domain.ID("bob")
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bob}))(t)
	check(t, f.svc.EditKeyResult(ctx, owner, f.kr.ID, "", domain.GoalFields{Owner: &bob}))
	f.report("15", 51)
	alerts := f.sweep()
	equal(t, "five paid improvements set a price", len(alerts), 1)
	equal(t, "the key result owner takes priority over item owners", alerts[0].Addressee, bob)
}

func TestKRTokenWasteRequiresFreshNumericValues(t *testing.T) {
	for _, tc := range []struct {
		name, target, current, status string
		age                           time.Duration
	}{
		{"text value", "20 units", "about ten", "non-numeric", 0},
		{"text target", "at least 20", "10 units", "non-numeric", 0},
		{"stale value", "20 units", "10 units", "stale", 8 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKRWasteFixture(t, tc.target)
			f.price()
			f.report(tc.current, 250)
			f.report(tc.current, 250)
			f.clock.at = f.clock.at.Add(tc.age)
			equal(t, "no stall question", len(f.sweep()), 0)
			view := unwrap(f.svc.GoalsView(t.Context()))(t)
			wire := unwrap(json.Marshal(view))(t)
			if !strings.Contains(string(wire), `"current_value_status":"`+tc.status+`"`) {
				t.Fatalf("value status missing from goal: %s", wire)
			}
		})
	}
}
