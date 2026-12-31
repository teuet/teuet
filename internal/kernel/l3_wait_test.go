package kernel

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// waitCursor is the current outbox head, so a test can ask WaitInbox to watch only events it
// causes itself, not whatever fixture setup already wrote.
func waitCursor(t *testing.T, f *fixture) int64 {
	t.Helper()
	rows := unwrap(f.svc.Outbox(f.t.Context(), 0, 10000))(t)
	if len(rows) == 0 {
		return 0
	}
	return rows[len(rows)-1].Cursor
}

func TestL3WaitReturnsOnAskAddressedToCaller(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	cursor := waitCursor(t, f)

	ask := unwrap(f.svc.OpenAsk(ctx, owner, askRequest(d)))(t)

	result, err := f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor})
	check(t, err)
	if result.TimedOut {
		t.Fatalf("WaitInbox timed out, want the Ask addressed to %s", owner.ID)
	}
	if !slices.ContainsFunc(result.Asks, func(a domain.Ask) bool { return a.ID == ask.ID }) {
		t.Fatalf("WaitInbox asks = %+v, want %s", result.Asks, ask.ID)
	}
	if result.Cursor <= cursor {
		t.Fatalf("WaitInbox cursor = %d, want > %d", result.Cursor, cursor)
	}
}

func TestL3WaitIgnoresOtherPrincipalsItems(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	cursor := waitCursor(t, f)

	other := domain.ID("someone-else")
	unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskFieldAcceptance, Addressee: other, DossierIDs: []domain.ID{d.ID},
		Question: "Does the fixture meet the criteria?", Options: []string{"yes", "no"},
	}))(t)

	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	result, err := f.svc.WaitInbox(waitCtx, owner, WaitInboxRequest{Cursor: cursor})
	check(t, err)
	if !result.TimedOut {
		t.Fatalf("WaitInbox = %+v, want TimedOut: the Ask is addressed to %s, not %s", result, other, owner.ID)
	}
	if len(result.Asks) != 0 {
		t.Fatalf("WaitInbox asks = %+v, want none", result.Asks)
	}
}

func TestL3WaitDossierStateFilter(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	cursor := waitCursor(t, f)

	delivered := f.deliver(d)
	equal(t, "dossier state", delivered.State, domain.DossierDelivered)

	result, err := f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor, DossierID: d.ID})
	check(t, err)
	if result.TimedOut {
		t.Fatalf("WaitInbox timed out, want dossier %s to have become delivered", d.ID)
	}
	if result.Dossier == nil || result.Dossier.ID != d.ID || result.Dossier.State != domain.DossierDelivered {
		t.Fatalf("WaitInbox dossier = %+v, want %s delivered", result.Dossier, d.ID)
	}
}

func waitNoWake(t *testing.T, svc Service, actor domain.Principal, cursor int64) domain.WaitInboxResult {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res, err := svc.WaitInbox(ctx, actor, WaitInboxRequest{Cursor: cursor})
	check(t, err)
	return res
}

func closeAsSystem(t *testing.T, f *fixture, d domain.Dossier) domain.Dossier {
	t.Helper()
	now := f.clock.Now().UTC()
	next := d
	next.State = domain.DossierConfirmed
	next.ConfirmedAt = &now
	next.Rev++
	next.LastEventAt = now
	ev := domain.AuditRow{
		EventID: f.ids.NewID(), At: now, Actor: l0, Kind: domain.EventDossierStateChanged,
		EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID,
		Detail: domain.EventDetail{
			ReasonCode: "confirmed",
			Changes:    []domain.FieldChange{{Field: "state", Before: []byte(`"` + string(d.State) + `"`), After: []byte(`"confirmed"`)}},
		},
	}
	check(t, f.db.Update(t.Context(), func(tx store.Tx) error {
		return tx.UpdateDossier(t.Context(), d.Rev, next, ev)
	}))
	return next
}

func TestL3WaitFiveWakeReasons(t *testing.T) {
	ctx := t.Context()

	t.Run("l2_transfer", func(t *testing.T) {
		f := newFixture(t)
		d := f.create()
		cursor := waitCursor(t, f)
		now := f.clock.Now().UTC()
		check(t, f.db.Update(ctx, func(tx store.Tx) error {
			return tx.AppendEvent(ctx, domain.AuditRow{
				EventID: f.ids.NewID(), At: now, Actor: l0, Kind: domain.EventL3Escalated,
				EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID,
				Detail: domain.EventDetail{ReasonCode: "l2_escalate_intent"},
			})
		}))
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || res.Count == 0 {
			t.Fatalf("expected immediate wake on L2 transfer, got %+v", res)
		}
	})

	t.Run("item_stopped", func(t *testing.T) {
		f := newFixture(t)
		d := f.create()
		cursor := waitCursor(t, f)
		f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "blocked on vendor"}})
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || res.Count == 0 {
			t.Fatalf("expected immediate wake when item stops, got %+v", res)
		}
	})

	t.Run("awaited_item", func(t *testing.T) {
		f := newFixture(t)
		_ = f.create() // keep KR open so ordinary closing would not wake
		d := f.create()
		unwrap(f.svc.AwaitDossier(ctx, owner, d.ID))(t)
		cursor := waitCursor(t, f)
		closeAsSystem(t, f, d)
		f.clock.at = f.clock.at.Add(gatherWindow)
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || res.Count == 0 {
			t.Fatalf("expected a wake within a minute for awaited item result, got %+v", res)
		}
	})

	t.Run("kr_all_closed", func(t *testing.T) {
		f := newFixture(t)
		d1 := f.create()
		d2 := f.create()
		cursor := waitCursor(t, f)
		closeAsSystem(t, f, d1)
		if res := waitNoWake(t, f.svc, owner, cursor); !res.TimedOut {
			t.Fatalf("closing 1 of 2 items should not wake, got %+v", res)
		}
		closeAsSystem(t, f, d2)
		f.clock.at = f.clock.at.Add(gatherWindow)
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || res.Count == 0 {
			t.Fatalf("closing last item of KR should wake, got %+v", res)
		}
	})

	t.Run("human_word", func(t *testing.T) {
		f := newFixture(t)
		d := f.create()
		cursor := waitCursor(t, f)
		now := f.clock.Now().UTC()
		check(t, f.db.Update(ctx, func(tx store.Tx) error {
			return tx.AppendEvent(ctx, domain.AuditRow{
				EventID: f.ids.NewID(), At: now, Actor: owner, Kind: domain.EventSteerApplied,
				EntityKind: domain.EntitySteer, EntityID: f.ids.NewID(), DossierID: &d.ID,
				Detail: domain.EventDetail{ReasonCode: string(domain.SteerInfo)},
			})
		}))
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || res.Count == 0 {
			t.Fatalf("expected immediate wake on word from person, got %+v", res)
		}
	})
}

func TestL3Wait100ClosingsNoWakeAndOneSummary(t *testing.T) {
	f := newFixture(t)
	_ = f.create() // one item stays open so the KR does not close
	items := make([]domain.Dossier, 100)
	for i := range items {
		items[i] = f.create()
	}
	cursor := waitCursor(t, f)

	for _, d := range items {
		closeAsSystem(t, f, d)
	}

	// Before 30 minutes: no wake, and cursor stays before the unreported closings.
	noWake := waitNoWake(t, f.svc, owner, cursor)
	if !noWake.TimedOut {
		t.Fatalf("100 ordinary closings should not wake, got %+v", noWake)
	}
	if noWake.Cursor != cursor {
		t.Fatalf("timed-out cursor = %d, want %d (must not lose pending summary events)", noWake.Cursor, cursor)
	}

	// After 30 minutes: one summary, capped at 40 lines, and cursor advances past all 100.
	f.clock.at = f.clock.at.Add(30 * time.Minute)
	res := unwrap(f.svc.WaitInbox(t.Context(), owner, WaitInboxRequest{Cursor: noWake.Cursor}))(t)
	if res.TimedOut {
		t.Fatalf("expected 30-minute summary, got TimedOut")
	}
	if len(res.Summary) == 0 || len(res.Summary) > summaryMaxLines {
		t.Fatalf("summary len = %d, want 1..%d", len(res.Summary), summaryMaxLines)
	}
	if !strings.Contains(res.Summary[len(res.Summary)-1], "more") {
		t.Fatalf("expected truncation line for 100 closings, got %q", res.Summary[len(res.Summary)-1])
	}
	if res.Cursor <= cursor {
		t.Fatalf("cursor did not advance: %d <= %d", res.Cursor, cursor)
	}

	// Subsequent wait from the advanced cursor sees nothing new.
	if after := waitNoWake(t, f.svc, owner, res.Cursor); !after.TimedOut {
		t.Fatalf("expected no second summary after cursor advanced, got %+v", after)
	}
}

func TestL3WaitSummaryContentsAndRestartCursor(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	openNeedsDecision := f.create()
	_ = openNeedsDecision
	dRule := f.create()
	dRoute := f.create()
	// Create an unfiled item owned by alice via the real CreateDossier path.
	unfiled := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
		Owner: owner.ID,
		Intent: domain.IntentDraft{
			Title: "Ad-hoc script", Goal: "Run ad-hoc script",
		},
		RepoTargets: []domain.RepoTarget{},
	}))(t)
	// Open an Ask on openNeedsDecision BEFORE cursor so it is still open and needs a decision.
	unwrap(f.svc.OpenAsk(ctx, owner, askRequest(openNeedsDecision)))(t)

	cursor := waitCursor(t, f)
	now := f.clock.Now().UTC()

	// 1) Rule settled (merge_conflict:replayed), 2) Paired L2 decision rows for coordination (must deduplicate to 1),
	// 3) Runtime change (L3 route), 4) Unfiled item closed.
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		for _, ev := range []domain.AuditRow{
			{
				EventID: f.ids.NewID(), At: now, Actor: l0, Kind: domain.EventRuleApplied,
				EntityKind: domain.EntityDossier, EntityID: dRule.ID, DossierID: &dRule.ID,
				Detail: domain.EventDetail{ReasonCode: "merge_conflict:replayed", RelatedIDs: []domain.ID{"run-1"}},
			},
			{
				EventID: f.ids.NewID(), At: now, Actor: domain.Principal{ID: "coord-1", Kind: domain.PrincipalRun}, Kind: domain.EventL2Decision,
				EntityKind: domain.EntityDossier, EntityID: dRule.ID, DossierID: &dRule.ID,
				Detail: domain.EventDetail{
					ReasonCode: string(domain.CoordPatch),
					RelatedIDs: []domain.ID{"coord-1"},
					Changes:    []domain.FieldChange{{Field: domain.L2CauseField, After: []byte(`"coordination"`)}},
				},
			},
			{
				EventID: f.ids.NewID(), At: now, Actor: domain.Principal{ID: "coord-1", Kind: domain.PrincipalRun}, Kind: domain.EventL2Decision,
				EntityKind: domain.EntityDossier, EntityID: dRule.ID, DossierID: &dRule.ID,
				Detail: domain.EventDetail{
					ReasonCode: string(domain.CoordPatch),
					RelatedIDs: []domain.ID{"coord-1"},
				},
			},
			{
				EventID: f.ids.NewID(), At: now, Actor: domain.Principal{ID: "bob", Kind: domain.PrincipalL3}, Kind: domain.EventDossierSteered,
				EntityKind: domain.EntityDossier, EntityID: dRoute.ID, DossierID: &dRoute.ID,
				Detail: domain.EventDetail{
					ReasonCode: "route",
					Changes:    []domain.FieldChange{{Field: "required_capabilities", Before: []byte(`[]`), After: []byte(`["codex"]`)}},
				},
			},
		} {
			if err := tx.AppendEvent(ctx, ev); err != nil {
				return err
			}
		}
		return nil
	}))
	closeAsSystem(t, f, unfiled)

	// Poll before 30 min -> TimedOut, cursor preserved.
	before := waitNoWake(t, f.svc, owner, cursor)
	if !before.TimedOut || before.Cursor != cursor {
		t.Fatalf("before 30m: got TimedOut=%v Cursor=%d, want true/%d", before.TimedOut, before.Cursor, cursor)
	}

	// Simulate L0 restart on the same database and clock.
	restarted := New(f.db, f.clock, f.ids, Config{}, testSteer{ids: f.ids}, nil)
	f.clock.at = f.clock.at.Add(30 * time.Minute)

	res := unwrap(restarted.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: before.Cursor}))(t)
	if res.TimedOut {
		t.Fatalf("expected summary after restart + 30m, got TimedOut")
	}
	joined := strings.Join(res.Summary, "\n")
	for _, want := range []string{"settled (merge_conflict (replayed)): 1", "settled (coordination (l2 patch)): 1", "runtime:", "closed: Ad-hoc script"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("summary missing %q:\n%s", want, joined)
		}
	}
	if !slices.ContainsFunc(res.Open, func(l domain.StatusLine) bool { return l.DossierID == openNeedsDecision.ID && l.Why == "ask" }) {
		t.Fatalf("the open question is missing: %+v", res.Open)
	}
}

func TestL3WaitL2OffWakesImmediately(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	_ = f.create() // keep KR open
	d := f.create()
	check(t, f.svc.SwitchL2(ctx, owner, f.kr.ID, false, domain.Setting{Reason: "steering myself"}))
	cursor := waitCursor(t, f)

	closeAsSystem(t, f, d)
	f.clock.at = f.clock.at.Add(gatherWindow)
	res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
	if res.TimedOut || res.Count == 0 {
		t.Fatalf("expected a wake within a minute when L2 is off for the goal, got %+v", res)
	}

	// Creating an item under an L2-off goal also wakes immediately.
	cursor2 := res.Cursor
	_ = f.create()
	res2 := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor2}))(t)
	if res2.TimedOut || res2.Count == 0 {
		t.Fatalf("expected immediate wake on dossier create under L2-off goal, got %+v", res2)
	}

	// Bob creating an item under alice's L2-off KR wakes alice immediately regardless of item owner.
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	cursor3 := res2.Cursor
	bobDraft := f.draft()
	bobDraft.Owner = bob.ID
	_ = unwrap(f.svc.CreateDossier(ctx, bob, bobDraft))(t)
	res3 := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor3}))(t)
	if res3.TimedOut || res3.Count == 0 {
		t.Fatalf("expected immediate wake when bob creates an item under alice's L2-off KR, got %+v", res3)
	}

	// A non-dossier goal event (priority change) on alice's L2-off objective wakes alice immediately.
	check(t, f.svc.SwitchL2(ctx, owner, f.kr.ObjectiveID, false, domain.Setting{Reason: "steering objective"}))
	cursor4 := waitCursor(t, f)
	check(t, f.svc.SetObjectivePriority(ctx, owner, f.kr.ObjectiveID, 5))
	res4 := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor4}))(t)
	if res4.TimedOut || res4.Count == 0 {
		t.Fatalf("expected immediate wake on priority change of alice's L2-off objective, got %+v", res4)
	}
	if !strings.Contains(strings.Join(res4.Summary, "\n"), "goal event (") {
		t.Fatalf("expected goal event line in summary, got %+v", res4.Summary)
	}

	// A priority change on bob's L2-off objective does not wake alice.
	bobObj := unwrap(f.svc.CreateObjective(ctx, bob, "Bob goal", 1))(t)
	check(t, f.svc.SwitchL2(ctx, bob, bobObj.ID, false, domain.Setting{Reason: "bob steering"}))
	cursor5 := waitCursor(t, f)
	check(t, f.svc.SetObjectivePriority(ctx, bob, bobObj.ID, 2))
	if noWake := waitNoWake(t, f.svc, owner, cursor5); !noWake.TimedOut {
		t.Fatalf("bob's L2-off objective event should not wake alice, got %+v", noWake)
	}
}

func TestL2OffOnUnfiledKeyResultWakesItsItemsOwnerOnly(t *testing.T) {
	f := newFixture(t)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	item := func(who domain.Principal, title string) domain.Dossier {
		return unwrap(f.svc.CreateDossier(t.Context(), who, domain.DossierDraft{
			Owner: who.ID, Intent: domain.IntentDraft{Title: title, Goal: title}, RepoTargets: []domain.RepoTarget{},
		}))(t)
	}
	mine, theirs := item(owner, "Mine"), item(bob, "Theirs")
	check(t, f.svc.SwitchL2(t.Context(), owner, domain.UnfiledKR, false, domain.Setting{Reason: "manual"}))
	cursor := waitCursor(t, f)
	closeAsSystem(t, f, theirs)
	if res := waitNoWake(t, f.svc, owner, cursor); !res.TimedOut {
		t.Fatalf("another member's unfiled item woke the caller: %+v", res)
	}
	closeAsSystem(t, f, mine)
	f.clock.at = f.clock.at.Add(gatherWindow)
	res := unwrap(f.svc.WaitInbox(t.Context(), owner, WaitInboxRequest{Cursor: cursor}))(t)
	if res.TimedOut || !strings.Contains(strings.Join(res.Summary, "\n"), "Mine") {
		t.Fatalf("L2 off on the unfiled key result did not wake the item's owner: %+v", res)
	}
}

func TestUnfiledSweepEnqueuesAndDetachedClosingGoesToSummary(t *testing.T) {
	ctx := t.Context()

	t.Run("sweep_enqueues_unfiled_dossier", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Vendor: "alice", Models: []string{"fake-model"}, OK: true,
		}))(t)
		unfiled := unwrap(ff.svc.CreateDossier(ctx, owner, domain.DossierDraft{
			Owner:       owner.ID,
			Intent:      domain.IntentDraft{Title: "Ad-hoc cleanup", Goal: "Run ad-hoc cleanup"},
			Tags:        []string{domain.TagDetached},
			RepoTargets: []domain.RepoTarget{},
		}))(t)
		if unfiled.KRID != domain.UnfiledKR {
			t.Fatalf("expected unfiled dossier, got kr_id=%q", unfiled.KRID)
		}
		if err := ff.svc.Sweep(ctx); err != nil {
			t.Fatalf("Sweep on unfiled dossier failed: %v", err)
		}
		var runs []domain.Run
		check(t, ff.db.View(ctx, func(r store.Reader) error {
			var err error
			runs, err = r.Runs(ctx, &unfiled.ID)
			return err
		}))
		if len(runs) == 0 || runs[0].Role != domain.RunWorker {
			t.Fatalf("expected Sweep to enqueue a worker run for unfiled dossier, got %+v", runs)
		}
	})

	t.Run("detached_unfiled_closing_goes_to_summary", func(t *testing.T) {
		f := newFixture(t)
		f.create() // Keep other work open.
		draft := f.draft()
		draft.KRID = ""
		draft.Intent.Title = "Detached task"
		draft.Tags = []string{domain.TagDetached}
		detached := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
		equal(t, "unfiled", detached.KRID, domain.UnfiledKR)
		cursor := waitCursor(t, f)

		closeAsSystem(t, f, detached)
		f.clock.at = f.clock.at.Add(gatherWindow)
		noWake := waitNoWake(t, f.svc, owner, cursor)
		if !noWake.TimedOut {
			t.Fatalf("closing the last unfiled item woke the supervisor after the gathering window: %+v", noWake)
		}
		if noWake.Cursor != cursor {
			t.Fatalf("timed-out cursor = %d, want %d", noWake.Cursor, cursor)
		}

		f.clock.at = f.clock.at.Add(summaryInterval - gatherWindow)
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: noWake.Cursor}))(t)
		if res.TimedOut {
			t.Fatalf("expected 30m summary with detached closing, got TimedOut")
		}
		joined := strings.Join(res.Summary, "\n")
		if !strings.Contains(joined, "closed: Detached task") || !strings.Contains(joined, "confirmed") {
			t.Fatalf("summary missing detached closing title/result:\n%s", joined)
		}
	})
}

func TestL3WaitKRCompletionOtherOwnerAndAwaited(t *testing.T) {
	ctx := t.Context()

	t.Run("other_owner_closes_last_item", func(t *testing.T) {
		f := newFixture(t)
		bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
		draft := f.draft()
		draft.Owner = bob.ID
		bobItem := unwrap(f.svc.CreateDossier(ctx, bob, draft))(t)
		cursor := waitCursor(t, f)

		closeAsSystem(t, f, bobItem)
		f.clock.at = f.clock.at.Add(gatherWindow)
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || res.Count == 0 {
			t.Fatalf("expected alice to wake when bob closed the last item in alice's KR, got %+v", res)
		}
		if !slices.ContainsFunc(res.Status, func(line domain.StatusLine) bool {
			return line.Ref == bobItem.KRID && line.Why == "kr_landed" && line.Next == "close"
		}) {
			t.Fatalf("wake missing the Key Result close row: status=%+v summary=%+v", res.Status, res.Summary)
		}
		if strings.Contains(strings.Join(res.Summary, "\n"), "key result closed:") {
			t.Fatalf("summary reports the Key Result as closed: %+v", res.Summary)
		}
	})

	t.Run("open_goal_before_its_date_is_not_reported_closed", func(t *testing.T) {
		f := newFixture(t)
		d := f.create()
		due := f.clock.at.AddDate(0, 0, 2).Format(time.DateOnly)
		check(t, f.svc.EditKeyResult(ctx, owner, f.kr.ID, f.kr.Title, domain.GoalFields{DueOn: &due}))
		cursor := waitCursor(t, f)

		closeAsSystem(t, f, d)
		f.clock.at = f.clock.at.Add(summaryInterval)
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if joined := strings.Join(res.Summary, "\n"); res.TimedOut || strings.Contains(joined, "key result closed:") {
			t.Fatalf("wake = %+v, want one that leaves the Key Result open", res)
		}
	})

	t.Run("awaited_last_item_offers_kr_close", func(t *testing.T) {
		f := newFixture(t)
		d := f.create()
		unwrap(f.svc.AwaitDossier(ctx, owner, d.ID))(t)
		cursor := waitCursor(t, f)

		closeAsSystem(t, f, d)
		f.clock.at = f.clock.at.Add(gatherWindow)
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || res.Count == 0 {
			t.Fatalf("expected wake when awaited final item closed, got %+v", res)
		}
		if !strings.Contains(strings.Join(res.Summary, "\n"), "awaited:") {
			t.Fatalf("summary missing the awaited item: %+v", res.Summary)
		}
		if !slices.ContainsFunc(res.Status, func(line domain.StatusLine) bool {
			return line.Ref == d.KRID && line.Why == "kr_landed" && line.Next == "close"
		}) {
			t.Fatalf("wake missing the Key Result close row: status=%+v summary=%+v", res.Status, res.Summary)
		}
	})
}

func TestL3WaitDossierWatchSeesAutoParkAndL2Decision(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		kind domain.EventKind
	}{
		{"auto_park", domain.EventDossierAutoParked},
		{"l2_decision_stop", domain.EventL2Decision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
			draft := f.draft()
			draft.Owner = bob.ID
			d := unwrap(f.svc.CreateDossier(ctx, bob, draft))(t)
			cursor := waitCursor(t, f)

			now := f.clock.Now().UTC()
			next := d
			next.State = domain.DossierParked
			next.ParkReason = &domain.ParkReason{Kind: domain.ParkInactivity, Text: "inactive"}
			next.Rev++
			next.LastEventAt = now
			ev := domain.AuditRow{
				EventID: f.ids.NewID(), At: now, Actor: l0, Kind: tc.kind,
				EntityKind: domain.EntityDossier, EntityID: d.ID, DossierID: &d.ID,
				Detail: domain.EventDetail{
					ReasonCode: string(domain.CoordStop),
					Changes:    []domain.FieldChange{{Field: "state", Before: []byte(`"open"`), After: []byte(`"parked"`)}},
				},
			}
			check(t, f.db.Update(ctx, func(tx store.Tx) error {
				return tx.UpdateDossier(ctx, d.Rev, next, ev)
			}))

			res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor, DossierID: d.ID}))(t)
			if res.TimedOut || res.Dossier == nil || res.Dossier.ID != d.ID || res.Dossier.State != domain.DossierParked {
				t.Fatalf("explicit dossier watch missed %s: got %+v", tc.name, res)
			}
		})
	}
}

func TestUnfiledFailedWorkerReceiptMultiObjective(t *testing.T) {
	f := newL3HoldFixture(t)
	ctx := f.ctx
	// Ensure the space has multiple objectives so shard resolution cannot rely on a single objective.
	unwrap(f.svc.CreateObjective(ctx, owner, "First objective", 1))(t)
	unwrap(f.svc.CreateObjective(ctx, owner, "Second objective", 2))(t)
	unfiled := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
		Owner:       owner.ID,
		Intent:      domain.IntentDraft{Title: "Ad-hoc repair", Goal: "Repair script"},
		Tags:        []string{domain.TagDetached},
		RepoTargets: []domain.RepoTarget{},
	}))(t)
	// First failed worker receipt is resumed by rule; second exhausts the rule and wakes L2 on the unfiled key result.
	shard := "KR:" + string(domain.UnfiledKR)
	for attempt := 0; attempt < 2; attempt++ {
		check(t, f.svc.Sweep(ctx))
		leased := unwrap(f.svc.PullLease(ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !leased.Leased || leased.Run == nil || leased.Run.DossierID == nil || *leased.Run.DossierID != unfiled.ID {
			t.Fatalf("attempt %d: expected worker lease for unfiled dossier, got %+v", attempt, leased)
		}
		_, err := f.svc.RecordReceipt(ctx, f.nodeActor, RunReceipt{
			RunID:      leased.Run.ID,
			LeaseEpoch: leased.Run.LeaseEpoch,
			Outcome:    domain.RunFailed,
		})
		check(t, err)
	}
	var triggers []domain.WakeTrigger
	f.write(t, func(c command) error {
		var err error
		triggers, err = c.tx.WakeTriggers(c.ctx, "", true)
		return err
	})
	if len(triggers) != 1 || triggers[0].DossierID != unfiled.ID || triggers[0].ShardKey != shard {
		t.Fatalf("pending wake triggers = %+v, want 1 trigger for %s on shard %s", triggers, unfiled.ID, shard)
	}
	// Closing the coalesce window queues and leases a coordinator run on the unfiled shard.
	clk := f.svc.(*service).clock.(*manualClock)
	clk.at = clk.at.Add(coord.CoalesceWindow)
	unwrap(f.svc.Heartbeat(ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(t)
	check(t, f.svc.Sweep(ctx))
	coordLease := unwrap(f.svc.PullLease(ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	if !coordLease.Leased || coordLease.Run == nil || coordLease.Run.Role != domain.RunCoordinator || coordLease.Run.ShardKey != shard {
		t.Fatalf("expected coordinator lease on %s, got %+v", shard, coordLease)
	}
}

func TestL3WaitL2OffRunLimitWakes(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	check(t, f.svc.SwitchL2(ctx, owner, f.kr.ID, false, domain.Setting{Reason: "steering myself"}))
	cursor := waitCursor(t, f)

	limit := 2
	check(t, f.svc.SetRunLimit(ctx, owner, f.kr.ID, &limit, domain.Setting{Reason: "cap concurrency"}))
	res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
	if res.TimedOut || res.Count == 0 {
		t.Fatalf("expected immediate wake on SetRunLimit under L2-off KR, got %+v", res)
	}
	if !strings.Contains(strings.Join(res.Summary, "\n"), "goal event (limit.set):") {
		t.Fatalf("summary missing limit.set goal event: %+v", res.Summary)
	}

	// A limit change on bob's L2-off KR does not wake alice.
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	bobObj := unwrap(f.svc.CreateObjective(ctx, bob, "Bob goal", 1))(t)
	bobKR := unwrap(f.svc.CreateKeyResult(ctx, bob, bobObj.ID, "Bob KR"))(t)
	check(t, f.svc.SwitchL2(ctx, bob, bobKR.ID, false, domain.Setting{Reason: "bob steering"}))
	cursor2 := waitCursor(t, f)
	check(t, f.svc.SetRunLimit(ctx, bob, bobKR.ID, &limit, domain.Setting{Reason: "bob cap"}))
	if noWake := waitNoWake(t, f.svc, owner, cursor2); !noWake.TimedOut {
		t.Fatalf("bob's L2-off limit change should not wake alice, got %+v", noWake)
	}
}

func TestL3WaitBusyPageUnrelatedInboxDoesNotDelayWake(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	_ = f.create() // keep KR open
	dSummary := f.create()
	dAsk := f.create()
	cursor := waitCursor(t, f)

	// Page 1: pending summary for alice + Ask addressed to bob + filler rows to push alice's Ask to page 2.
	closeAsSystem(t, f, dSummary)
	bob := domain.ID("bob")
	unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskFieldAcceptance, Addressee: bob, DossierIDs: []domain.ID{dAsk.ID},
		Question: "Bob question?", Options: []string{"yes", "no"},
	}))(t)
	now := f.clock.Now().UTC()
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		for i := 0; i < waitOutboxBatch; i++ {
			if err := tx.AppendEvent(ctx, domain.AuditRow{
				EventID: f.ids.NewID(), At: now, Actor: l0, Kind: domain.EventPoolProbeRecorded,
				EntityKind: domain.EntityPool, EntityID: "pool-filler",
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	// Page 2: Ask addressed to alice.
	aliceAsk := unwrap(f.svc.OpenAsk(ctx, owner, askRequest(dAsk)))(t)

	// Before 30m: WaitInbox must scan past page 1's unrelated inbox candidate and wake on alice's Ask.
	res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
	if res.TimedOut || !slices.ContainsFunc(res.Asks, func(a domain.Ask) bool { return a.ID == aliceAsk.ID }) {
		t.Fatalf("expected immediate wake on alice's Ask across busy page, got %+v", res)
	}
}

func TestL3WaitSummaryPreservesDetachedClosings(t *testing.T) {
	ctx := t.Context()

	t.Run("100_ordinary_plus_detached", func(t *testing.T) {
		f := newFixture(t)
		_ = f.create() // keep KR open
		ordinary := make([]domain.Dossier, 100)
		for i := range ordinary {
			ordinary[i] = f.create()
		}
		detached := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
			Owner:       owner.ID,
			Intent:      domain.IntentDraft{Title: "Detached deploy", Goal: "Run deploy"},
			Tags:        []string{domain.TagDetached},
			RepoTargets: []domain.RepoTarget{},
		}))(t)
		cursor := waitCursor(t, f)

		for _, d := range ordinary {
			closeAsSystem(t, f, d)
		}
		closeAsSystem(t, f, detached)

		f.clock.at = f.clock.at.Add(30 * time.Minute)
		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || len(res.Summary) > summaryMaxLines {
			t.Fatalf("unexpected summary result: TimedOut=%v len=%d", res.TimedOut, len(res.Summary))
		}
		joined := strings.Join(res.Summary, "\n")
		if !strings.Contains(joined, "closed: Detached deploy") || !strings.Contains(joined, "confirmed") {
			t.Fatalf("100 ordinary closings crowded out detached closing:\n%s", joined)
		}
	})

	t.Run("more_than_40_detached", func(t *testing.T) {
		f := newFixture(t)
		const total = 45
		detached := make([]domain.Dossier, total)
		for i := range detached {
			detached[i] = unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
				Owner:       owner.ID,
				Intent:      domain.IntentDraft{Title: fmt.Sprintf("Detached-%02d", i), Goal: "Ad-hoc"},
				Tags:        []string{domain.TagDetached},
				RepoTargets: []domain.RepoTarget{},
			}))(t)
		}
		cursor := waitCursor(t, f)
		for _, d := range detached {
			closeAsSystem(t, f, d)
		}

		f.clock.at = f.clock.at.Add(30 * time.Minute)
		var allLines []string
		for polls := 0; polls < 3; polls++ {
			res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
			if res.TimedOut {
				break
			}
			if len(res.Summary) > summaryMaxLines {
				t.Fatalf("poll %d summary len = %d, want <= %d", polls, len(res.Summary), summaryMaxLines)
			}
			allLines = append(allLines, res.Summary...)
			cursor = res.Cursor
			if !res.HasMore {
				break
			}
		}
		joined := strings.Join(allLines, "\n")
		for i := 0; i < total; i++ {
			want := fmt.Sprintf("closed: Detached-%02d", i)
			if !strings.Contains(joined, want) {
				t.Fatalf("missing %q across paginated summaries", want)
			}
		}
	})

	t.Run("detached_cancelled_plus_40_l2_off_wakes", func(t *testing.T) {
		f := newFixture(t)
		obj := unwrap(f.svc.CreateObjective(ctx, owner, "L2-off objective", 1))(t)
		krs := make([]domain.KeyResult, summaryMaxLines)
		for i := range krs {
			krs[i] = unwrap(f.svc.CreateKeyResult(ctx, owner, obj.ID, fmt.Sprintf("KR-%02d", i)))(t)
		}
		check(t, f.svc.SwitchL2(ctx, owner, obj.ID, false, domain.Setting{Reason: "manual"}))
		unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
			Owner: owner.ID, Principal: supervisor, TokenHash: domain.SHA256Hex([]byte("supervisor-tok")),
		}))(t)
		detached := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
			Owner:       owner.ID,
			Intent:      domain.IntentDraft{Title: "Detached cleanup", Goal: "Clean up"},
			Tags:        []string{domain.TagDetached},
			RepoTargets: []domain.RepoTarget{},
		}))(t)
		cursor := waitCursor(t, f)

		unwrap(f.svc.ApplySteer(ctx, supervisor, steer.Request{
			DossierID: detached.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
			BaseRev: &detached.Rev,
		}))(t)
		limit := 2
		for _, kr := range krs {
			check(t, f.svc.SetRunLimit(ctx, owner, kr.ID, &limit, domain.Setting{Reason: "cap"}))
		}

		res := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res.TimedOut || len(res.Summary) > summaryMaxLines {
			t.Fatalf("unexpected mixed wake summary: TimedOut=%v len=%d", res.TimedOut, len(res.Summary))
		}
		if res.Cursor <= cursor {
			t.Fatalf("cursor did not advance: start=%d got=%d", cursor, res.Cursor)
		}
		joined := strings.Join(res.Summary, "\n")
		if !strings.Contains(joined, "closed: Detached cleanup") || !strings.Contains(joined, "cancelled") {
			t.Fatalf("mixed wake summary omitted detached closing:\n%s", joined)
		}
		if next := waitNoWake(t, f.svc, owner, res.Cursor); !next.TimedOut {
			t.Fatalf("expected second poll at cursor %d to time out without replay, got %+v", res.Cursor, next)
		}
	})
}

func TestL3WaitSummaryDeduplicatesL2RouteDecision(t *testing.T) {
	t.Run("same_page", func(t *testing.T) {
		f := newL2Fixture(t)
		f.addPool("other", "other-model")
		rows := unwrap(f.svc.Outbox(f.ctx, 0, 10000))(t)
		var cursor int64
		if len(rows) > 0 {
			cursor = rows[len(rows)-1].Cursor
		}

		_, res := f.decide(domain.CoordinatorDecision{
			Decision: domain.CoordRoute,
			Runtime:  "other",
			Brief:    "primary runtime failing",
		})
		equal(t, "refused", res.Refused, "")

		clk := f.svc.(*service).clock.(*manualClock)
		clk.at = clk.at.Add(30 * time.Minute)
		waitRes := unwrap(f.svc.WaitInbox(f.ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if waitRes.TimedOut {
			t.Fatalf("expected 30m summary with L2 route decision, got TimedOut")
		}
		var runtimeLines []string
		for _, line := range waitRes.Summary {
			if strings.HasPrefix(line, "runtime:") {
				runtimeLines = append(runtimeLines, line)
			}
		}
		if len(runtimeLines) != 1 || !strings.Contains(runtimeLines[0], "L2 routed") {
			t.Fatalf("expected 1 deduplicated L2 route summary line, got %d: %+v", len(runtimeLines), runtimeLines)
		}
	})

	t.Run("cross_page_with_pressing_ask", func(t *testing.T) {
		f := newL2Fixture(t)
		f.addPool("other", "other-model")
		askDossier := f.createDossier(t)

		// Wake and lease the L2 coordinator before taking the cursor so ApplyCoordinatorDecision
		// appends EventL2Decision as its very first outbox row.
		f.event(domain.WakeCoordination)
		svc := f.svc.(*service)
		clk := svc.clock.(*manualClock)
		clk.at = clk.at.Add(coord.CoalesceWindow)
		unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(t)
		run := f.lease()
		equal(t, "role", run.Role, domain.RunCoordinator)

		rows := unwrap(f.svc.Outbox(f.ctx, 0, 10000))(t)
		cursor := rows[len(rows)-1].Cursor

		// Put a pressing Ask on page 1, then pad so EventL2Decision (route) is the last row of
		// page 1 and the resulting EventDossierSteered (route) lands on page 2.
		ask := unwrap(f.svc.OpenAsk(f.ctx, owner, askRequest(askDossier)))(t)
		afterAsk := unwrap(f.svc.Outbox(f.ctx, cursor, 10000))(t)
		fillers := waitOutboxBatch - len(afterAsk) - 1
		if fillers < 0 {
			t.Fatalf("unexpected rows after ask: %d", len(afterAsk))
		}
		now := clk.Now().UTC()
		f.write(t, func(c command) error {
			for i := 0; i < fillers; i++ {
				if err := c.tx.AppendEvent(f.ctx, domain.AuditRow{
					EventID: svc.ids.NewID(), At: now, Actor: l0, Kind: domain.EventPoolProbeRecorded,
					EntityKind: domain.EntityPool, EntityID: "pool-filler",
				}); err != nil {
					return err
				}
			}
			return nil
		})

		dec := domain.CoordinatorDecision{
			DossierID: f.d.ID,
			BaseRev:   f.item().Rev,
			Decision:  domain.CoordRoute,
			Runtime:   "other",
			Brief:     "primary runtime failing",
		}
		res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Decision: dec,
		}))(t)
		equal(t, "refused", res.Refused, "")
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}))(t)

		// Page 1 wakes on the pressing Ask and includes the L2 routed summary line.
		res1 := unwrap(f.svc.WaitInbox(f.ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
		if res1.TimedOut || !res1.HasMore {
			t.Fatalf("expected page-1 wake with HasMore=true, got TimedOut=%v HasMore=%v", res1.TimedOut, res1.HasMore)
		}
		if !slices.ContainsFunc(res1.Asks, func(a domain.Ask) bool { return a.ID == ask.ID }) {
			t.Fatalf("expected pressing Ask on page 1, got %+v", res1.Asks)
		}
		var page1Runtime []string
		for _, line := range res1.Summary {
			if strings.HasPrefix(line, "runtime:") {
				page1Runtime = append(page1Runtime, line)
			}
		}
		if len(page1Runtime) != 1 || !strings.Contains(page1Runtime[0], "L2 routed") {
			t.Fatalf("expected 1 L2 routed line on page 1, got %+v", page1Runtime)
		}

		// Confirm the steer event actually landed after page 1's cursor.
		page2Rows := unwrap(f.svc.Outbox(f.ctx, res1.Cursor, 10000))(t)
		if !slices.ContainsFunc(page2Rows, func(r domain.OutboxRow) bool {
			return r.Event.Kind == domain.EventDossierSteered && r.Event.Detail.ReasonCode == string(domain.CoordRoute)
		}) {
			t.Fatalf("expected EventDossierSteered(route) on page 2 after cursor %d", res1.Cursor)
		}

		// Page 2 after 30m must not emit a duplicate routing changed line or spurious summary.
		clk.at = clk.at.Add(30 * time.Minute)
		waitCtx, cancel := context.WithTimeout(f.ctx, 100*time.Millisecond)
		defer cancel()
		res2 := unwrap(f.svc.WaitInbox(waitCtx, owner, WaitInboxRequest{Cursor: res1.Cursor}))(t)
		if !res2.TimedOut {
			t.Fatalf("expected page 2 L2 route steer to be deduplicated with no summary, got %+v", res2)
		}
	})
}

func TestL3WaitGathersNewsThatOnlyInforms(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	f.create() // keeps the key result open
	var items []domain.Dossier
	for range 3 {
		d := f.create()
		unwrap(f.svc.AwaitDossier(ctx, owner, d.ID))(t)
		items = append(items, d)
	}
	asked := f.create()
	cursor := waitCursor(t, f)

	for _, d := range items {
		closeAsSystem(t, f, d)
		f.clock.at = f.clock.at.Add(gatherWindow / 4)
		equal(t, "held back", waitCheckNow(t, f.svc, owner.ID, cursor).Count, 0)
		equal(t, "cursor stays before what is held back", waitNoWake(t, f.svc, owner, cursor).Cursor, cursor)
	}
	atOnce := f.clock.at
	f.clock.at = atOnce.Add(gatherWindow / 4) // a minute after the first
	together := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "three endings in one wake", together.Count, 3)
	equal(t, "nothing left", waitCheckNow(t, f.svc, owner.ID, together.Cursor).Count, 0)

	f.clock.at = atOnce
	unwrap(f.svc.OpenAsk(ctx, owner, askRequest(asked)))(t)
	question := unwrap(f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "question returns at once", len(question.Asks), 1)
	equal(t, "with the gathered endings", question.Count, 4)
}

func TestL3WaitReturnsOnceWhenTheWorkRunsOut(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	draft := f.draft()
	draft.Owner = "bob"
	unwrap(f.svc.CreateDossier(ctx, domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, draft))(t) // keeps the key result open

	draft = f.draft()
	draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "Verify delivery", Required: true}}
	deliver := func(title string) domain.Dossier {
		draft.Intent.Title = title
		return f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t))
	}
	confirm := func(d domain.Dossier) {
		run := f.start(d, domain.RunVerifier)
		unwrap(f.svc.RecordReceipt(ctx, actorFor(run), probeReceipt(run, d, domain.VerificationPass)))(t)
		equal(t, "confirmed by the probe", f.dossier(d.ID).State, domain.DossierConfirmed)
	}
	first := deliver("First delivery")
	held := f.create()
	f.steer(held, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "later"}})
	cursor := waitCursor(t, f)

	confirm(first)
	equal(t, "collected while an item is held", waitCheckNow(t, f.svc, owner.ID, cursor).Count, 0)

	f.steer(f.dossier(held.ID), domain.SteerCancel, domain.SteerPayload{})
	out := waitCheckNow(t, f.svc, owner.ID, cursor)
	equal(t, "both closings at once", len(out.Summary), 2)
	for _, want := range []string{"First delivery", "cancelled"} {
		if !strings.Contains(strings.Join(out.Summary, "\n"), want) {
			t.Fatalf("summary %q is missing %q", out.Summary, want)
		}
	}

	f.clock.at = f.clock.at.Add(summaryInterval)
	equal(t, "said once", waitCheckNow(t, f.svc, owner.ID, out.Cursor).Count, 0)

	next := deliver("Next delivery")
	confirm(next)
	again := waitCheckNow(t, f.svc, owner.ID, out.Cursor)
	equal(t, "the work ran out again", len(again.Summary), 1)
	if !strings.Contains(again.Summary[0], "Next delivery") {
		t.Fatalf("second summary = %q, want the next delivery", again.Summary)
	}
}

func TestL3WaitGathersFindingsButNoDanger(t *testing.T) {
	var worker domain.ID
	finding := func(severity domain.Severity) func(command, domain.Dossier) error {
		return func(c command, d domain.Dossier) error {
			run, err := c.tx.Run(c.ctx, worker)
			if err != nil {
				return err
			}
			refs := []string{"blind_sample:file.go"} // goes to the supervisor at any severity
			hash := domain.EvidenceSetHash(refs)
			v := domain.AuditFinding{
				ID: "finding", DossierID: d.ID, AuditorRunID: run.ID, State: domain.FindingOpen,
				Category: domain.AuditOverBuilding, Severity: severity, Addressee: owner.ID,
				ShardKey: "dossier:" + string(d.ID), PolicyPackVer: run.PolicyPackVer,
				EvidenceRefs: refs, EvidenceHash: hash, DedupeKey: domain.FindingDedupeKey(d.ID, domain.AuditOverBuilding, hash),
				RecommendedAction: "Remove it", CreatedAt: c.at,
			}
			return c.tx.InsertAuditFinding(c.ctx, v, c.event(domain.EventFindingOpened, domain.EntityFinding, v.ID, &d.ID))
		}
	}
	for _, tc := range []struct {
		name string
		held bool
		add  func(c command, d domain.Dossier) error
	}{
		{"finding", true, finding(domain.SeverityP1)},
		{"urgent finding", false, finding(domain.SeverityP0)},
		{"upstream change", true, func(c command, d domain.Dossier) error {
			return c.emitUpstreamAlert(owner.ID, "upstream", []upstreamAlertItem{{dossier: d, details: []string{"Item (upstream): held"}}})
		}},
		{"danger", false, func(c command, d domain.Dossier) error {
			_, err := c.upsertOperationalAlert(domain.AlertLoop, "loop:"+string(d.ID), owner.ID, domain.InboxP1, "repeated failures", []domain.ID{d.ID}, nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newL2Fixture(t)
			worker = f.lease().ID
			cursor := f.outboxCursor()
			f.write(t, func(c command) error { return tc.add(c, f.d) })
			equal(t, "held back", waitCheckNow(t, f.svc, owner.ID, cursor).Count == 0, tc.held)
			equal(t, "count after a minute", f.waitInboxCheck(owner.ID, cursor).Count, 1)
		})
	}
}

// TestL3WaitStandingAlertIsNoNews: one more item in it wakes nobody, more urgency does.
func TestL3WaitStandingAlertIsNoNews(t *testing.T) {
	f := newL2Fixture(t)
	one := f.d
	other := unwrap(f.svc.CreateDossier(t.Context(), owner, domain.DossierDraft{KRID: one.KRID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Another"}}))(t)
	alert := func(tier domain.InboxTier, message string, items ...domain.ID) int {
		t.Helper()
		cursor := f.outboxCursor()
		f.write(t, func(c command) error {
			_, err := c.upsertOperationalAlert(domain.AlertLoop, "loop:"+string(one.ID), owner.ID, tier, message, items, nil)
			return err
		})
		if f.outboxCursor() == cursor {
			t.Fatal("the alert recorded no event")
		}
		return waitCheckNow(t, f.svc, owner.ID, cursor).Count
	}
	equal(t, "opened", alert(domain.InboxP1, "failed 3 times", one.ID), 1)
	equal(t, "another item", alert(domain.InboxP1, "failed 4 times", one.ID, other.ID), 0)
	equal(t, "more urgent", alert(domain.InboxP0, "failed 5 times", one.ID, other.ID), 1)
}

func TestL3WaitAwaitedItemThatGoesOn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event func(f *fixture, d domain.Dossier)
		want  int
	}{
		{"delivered", func(f *fixture, d domain.Dossier) { f.deliver(d) }, 0},
		{"parked until a time", func(f *fixture, d domain.Dossier) {
			at := f.clock.at.Add(time.Hour)
			f.system(func(c command) error {
				_, err := c.park(d, domain.ParkReason{Kind: domain.ParkEnvironment, Text: "retry", ReactivateWhen: &at}, domain.EventDetail{})
				return err
			})
		}, 0},
		{"parked", func(f *fixture, d domain.Dossier) {
			f.system(func(c command) error {
				_, err := c.park(d, domain.ParkReason{Kind: domain.ParkSteer, Text: "stop"}, domain.EventDetail{})
				return err
			})
		}, 1},
		{"needs a person", func(f *fixture, d domain.Dossier) {
			f.system(func(c command) error { _, err := c.setWaiting(d, domain.WaitHuman, "decision"); return err })
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			draft := f.draft()
			draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true}}
			d := unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t)
			unwrap(f.svc.AwaitDossier(t.Context(), owner, d.ID))(t)
			cursor := waitCursor(t, f)
			tc.event(f, d)
			equal(t, "count", waitCheckNow(t, f.svc, owner.ID, cursor).Count, tc.want)
		})
	}
}

func TestL3WaitAwaitedItemNeedsAPersonOnlyAfterItsChecks(t *testing.T) {
	f := newFixture(t)
	f.online()
	draft := f.draft()
	draft.Intent.Acceptance = []domain.Check{
		{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true},
		{ID: "look", Kind: domain.CheckHuman, Spec: "Look at it", Required: true},
	}
	d := unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t)
	unwrap(f.svc.AwaitDossier(t.Context(), owner, d.ID))(t)
	cursor := waitCursor(t, f)
	d = f.deliver(d)
	equal(t, "wakes while a check is owed", waitCheckNow(t, f.svc, owner.ID, cursor).Count, 0)
	f.probePass(d)
	equal(t, "waits on", f.settle(d).WaitingOn, domain.WaitHuman)
	equal(t, "wakes once only a person is left", waitCheckNow(t, f.svc, owner.ID, cursor).Count, 1)
}

func TestL3WaitSecondRefusalReturnsAtOnce(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	refuse := func() int {
		t.Helper()
		d = f.deliver(f.dossier(d.ID))
		cursor := waitCursor(t, f)
		f.system(func(c command) error {
			next := d
			next.State = domain.DossierRunning
			_, err := c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "acceptance_failed"})
			return err
		})
		return waitCheckNow(t, f.svc, owner.ID, cursor).Count
	}
	equal(t, "first refusal", refuse(), 0)
	equal(t, "second refusal", refuse(), 1)
	d = f.dossier(d.ID)
	f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Another goal"}})
	equal(t, "first refusal of a new goal", refuse(), 0)
}

func TestL3WaitDoesNotRepeatOpenDecisionOnTokensOrOwnActs(t *testing.T) {
	f, ctx := newFixture(t), t.Context()
	f.svc.(*service).steering = steer.New(f.ids)
	supervisor := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	d := f.create()

	for range 5 {
		runID, at := f.ids.NewID(), f.clock.at
		put(&f.db.tx.runs, runID, domain.Run{
			ID: runID, DossierID: &d.ID, Role: domain.RunWorker, IntentRev: 1, LeaseEpoch: 1, NodeID: "node",
			QueuedAt: at, LeasedAt: &at, EndedAt: &at, Outcome: new(domain.RunSucceeded), Tokens: new(int64(200)),
		})
	}

	// 1. Open one Ask: WaitInbox delivers the open decision once.
	cursor := waitCursor(t, f)
	req1 := askRequest(d)
	req1.TimeoutDefault = domain.TimeoutKeepWaiting
	ask1 := unwrap(f.svc.OpenAsk(ctx, owner, req1))(t)
	first := unwrap(f.svc.WaitInbox(ctx, supervisor, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "first wake count", first.Count, 1)
	cursor = first.Cursor

	// 2. Grow supervisor tokens past 30% and check that the alert does not wake L3.
	var seen []domain.HostedUsageReading
	var total int64
	growTokens := func(delta int64) {
		t.Helper()
		f.clock.at = f.clock.at.Add(time.Minute)
		total += delta
		seen = unwrap(write(ctx, f.svc.(*service), l0, func(c command) ([]domain.HostedUsageReading, error) {
			return c.recordHostedUsage(domain.HostedL3Report{MemberID: owner.ID,
				Usage: []domain.HostedTokenUsage{{Session: "sup-1", Tokens: new(total)}}}, seen)
		}))(t)
		f.clock.at = f.clock.at.Add(time.Hour)
		check(t, f.svc.Sweep(ctx))
	}
	growTokens(1000) // baseline reading
	for _, delta := range []int64{1500, 3950, 1080} {
		check(t, f.svc.RecordItemRead(ctx, supervisor, d.ID))
		growTokens(delta)
	}
	alerts := unwrap(f.db.tx.Alerts(ctx, new(domain.AlertOpen)))(t)
	if !slices.ContainsFunc(alerts, func(a domain.Alert) bool {
		return a.Kind == domain.AlertTokenWaste && strings.Contains(a.Message, "supervisor excess")
	}) {
		t.Fatalf("missing supervisor excess alert in %+v", alerts)
	}
	if res := waitNoWake(t, f.svc, supervisor, cursor); !res.TimedOut {
		t.Fatalf("growing supervisor tokens should not wake, got %+v", res)
	}

	// 3. Supervisor's own steer, remark, park, and journal write do not bring the item back as news,
	// both under the L3 principal and under the member credential with a proven L3 session.
	proof := domain.SHA256Hex([]byte("session-proof-for-supervisor-test-123456"))
	lease := unwrap(f.svc.SwitchL3(ctx, owner, L3SwitchRequest{
		Mode: domain.L3Manual, Runtime: "claude", ExpectedEpoch: new(int64(0)), ProofHash: proof,
	}))(t)
	sessionCtx := WithL3Session(ctx, lease.Epoch, proof)

	note := "waiting on owner"
	unwrap(f.svc.ApplySteer(sessionCtx, supervisor, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: &note, Remark: true},
	}))(t)
	d = f.dossier(d.ID)
	unwrap(f.svc.ApplySteer(sessionCtx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
		Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "paused while ask is open"}},
	}))(t)
	note2 := "parked via session"
	unwrap(f.svc.ApplySteer(sessionCtx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: &note2, Remark: true},
	}))(t)
	unwrap(f.svc.L3JournalSet(sessionCtx, owner, L3JournalRequest{
		ExpectedVersion: new(0), Content: "Parked item while waiting for answer.",
	}))(t)
	if res := waitNoWake(t, f.svc, supervisor, cursor); !res.TimedOut {
		t.Fatalf("supervisor's own steer/park/journal should not wake, got %+v", res)
	}

	// 4. Opening another Ask wakes once.
	req2 := askRequest(d)
	req2.Question = "Second decision needed?"
	req2.Options = []string{"proceed", "stop"}
	req2.TimeoutDefault = domain.TimeoutKeepWaiting
	ask2 := unwrap(f.svc.OpenAsk(sessionCtx, owner, req2))(t)
	second := unwrap(f.svc.WaitInbox(ctx, supervisor, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "second ask wake count", second.Count, 1)
	cursor = second.Cursor

	// 5. An answer by somebody else wakes.
	unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask1.ID, Option: ask1.Options[0]}))(t)
	answered := unwrap(f.svc.WaitInbox(ctx, supervisor, WaitInboxRequest{Cursor: cursor}))(t)
	if answered.TimedOut || answered.Count == 0 {
		t.Fatalf("answer by somebody else should wake, got %+v", answered)
	}
	cursor = answered.Cursor

	// 6. A passed deadline wakes.
	f.clock.at = ask2.Deadline.Add(time.Second)
	check(t, f.svc.Sweep(ctx))
	expired := unwrap(f.svc.WaitInbox(ctx, supervisor, WaitInboxRequest{Cursor: cursor}))(t)
	if expired.TimedOut || expired.Count == 0 {
		t.Fatalf("passed deadline should wake, got %+v", expired)
	}
}

// system runs one command of L0.
func (f *fixture) system(run func(c command) error) {
	f.t.Helper()
	check(f.t, f.svc.(*service).update(f.t.Context(), l0, run))
}

// waitCheckNow is what WaitInbox would return to who without waiting.
func waitCheckNow(t *testing.T, svc Service, who domain.ID, cursor int64) domain.WaitInboxResult {
	t.Helper()
	s := svc.(*service)
	return unwrap(read(t.Context(), s.db, func(r store.Reader) (domain.WaitInboxResult, error) {
		chk, err := s.checkWaitInbox(t.Context(), r, who, cursor, "")
		return chk.result, err
	}))(t)
}

func TestL3WaitIgnoresReviewerRepair(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	passReviewProbe(t, ff, commit.SHA256)
	review := pullRole(t, ff, domain.RunReviewer)
	cursor := waitCursor(t, ff.fixture)

	repair := artifact(domain.ArtifactCommit, "repair")
	files := []domain.FileStat{changed("pkg/example.go", 5), changed("pkg/example_test.go", 10)}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, repairReceipt(t, *review.Run, commit, repair, findings("small edge case"), files...)))(t)
	equal(t, "repair accepted", ff.dossier(d.ID).Delivery.ArtifactSHA256, repair.SHA256)

	if res := waitCheckNow(t, ff.svc, d.Owner, cursor); res.Count != 0 {
		t.Fatalf("reviewer self-repair woke WaitInbox: %+v", res)
	}
}
