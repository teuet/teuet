package kernel

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestTokenWasteAlertLifecycle(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	var pushes []string
	notify := func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		pushes = append(pushes, text)
		return true, "", nil
	}
	svc := New(db, clock, ids, Config{Notifier: notify, ScanInterval: time.Minute}, nil, nil)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t).ID, "Result"))(t)
	items := map[domain.ID]domain.Dossier{}
	run := func(member domain.ID, cause domain.RunCause) {
		t.Helper()
		id := ids.NewID()
		r := domain.Run{ID: id, DossierID: new(items[member].ID), Role: domain.RunWorker, Runtime: "fake", Cause: cause, IntentRev: 1,
			NodeID: "node", LeaseEpoch: 1, QueuedAt: clock.at, LeasedAt: &clock.at, EndedAt: &clock.at,
			Outcome: new(domain.RunSucceeded), Tokens: new(int64(100))}
		check(t, db.Update(ctx, func(tx store.Tx) error {
			return tx.InsertRun(ctx, r, processorEvent(ids, domain.EventRunQueued, domain.EntityRun, id, r.DossierID, clock.at))
		}))
	}
	for _, member := range []domain.ID{"alice", "bob"} {
		unwrap(svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: member, Timezone: "UTC"}))(t)
		items[member] = unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: member, Intent: domain.IntentDraft{Goal: "Work"}}))(t)
		for range 4 {
			run(member, domain.RunCauseFirst)
		}
		run(member, domain.RunCauseRejected)
	}
	sweep := func(state domain.AlertState) map[domain.ID]domain.Alert {
		t.Helper()
		check(t, svc.Sweep(ctx))
		alerts := unwrap(read(ctx, db, func(r store.Reader) ([]domain.Alert, error) { return r.Alerts(ctx, &state) }))(t)
		byMember := map[domain.ID]domain.Alert{}
		for _, a := range alerts {
			if a.Kind != domain.AlertTokenWaste {
				continue
			}
			if _, twice := byMember[a.Addressee]; twice {
				t.Fatalf("two alerts for %s", a.Addressee)
			}
			byMember[a.Addressee] = a
		}
		return byMember
	}
	events := func() int {
		rows := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAlertOpened, domain.EventInboxAggregated}}))(t)
		n := 0
		for _, row := range rows {
			if strings.HasPrefix(row.Detail.ReasonCode, "token_waste:") {
				n++
			}
		}
		return n
	}

	first := sweep(domain.AlertOpen)
	equal(t, "one alert each", len(first), 2)
	for member, alert := range first {
		equal(t, "own item", alert.DossierIDs[0], items[member].ID)
	}
	headlines := 0
	for _, text := range pushes {
		if line, rest, _ := strings.Cut(text, "\n"); strings.HasPrefix(line, "Token waste, 24 h: 20.0% of tokens") && strings.HasPrefix(rest, "daily ") {
			headlines++
		}
	}
	equal(t, "digests begin with the token line", headlines, 2)

	// The same alert carries fresh evidence as the measured share changes.
	clock.at = clock.at.Add(time.Hour)
	run("alice", domain.RunCauseRejected)
	again := sweep(domain.AlertOpen)["alice"]
	equal(t, "same alert", again.ID, first["alice"].ID)
	if !strings.Contains(again.Message, "200 of 600 tokens") {
		t.Fatalf("alert kept stale evidence: %s", again.Message)
	}
	equal(t, "two opens and one update", events(), 3)

	// The checks run once per hour, and the alert closes when the share falls.
	for range 10 {
		run("alice", domain.RunCauseFirst)
	}
	equal(t, "still open within the hour", len(sweep(domain.AlertOpen)), 2)
	clock.at = clock.at.Add(time.Hour)
	left := sweep(domain.AlertOpen)
	equal(t, "one alert left", len(left), 1)
	equal(t, "for bob", left["bob"].ID, first["bob"].ID)
	equal(t, "alice's is resolved", sweep(domain.AlertResolved)["alice"].ID, first["alice"].ID)

	// Start a fresh measured window before the supervisors answer.
	clock.at = clock.at.Add(24 * time.Hour)
	sample := func(member domain.ID, clean, repeated int) {
		for range clean {
			run(member, domain.RunCauseFirst)
		}
		for range repeated {
			run(member, domain.RunCauseRejected)
		}
	}
	for _, member := range []domain.ID{"alice", "bob"} {
		sample(member, 4, 1)
	}
	open := sweep(domain.AlertOpen)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	accepted := AlertAnswerRequest{AlertID: open[alice.ID].ID, Option: "accepted", Reason: "The retries are worth keeping while the checks stabilize."}
	changed := AlertAnswerRequest{AlertID: open[bob.ID].ID, Option: "changed", Reason: "I shortened the review instructions.", ActionToken: "review-instructions"}
	_, err := svc.AnswerAlert(ctx, bob, accepted)
	equal(t, "only the addressee can answer", err, ErrForbidden)
	_, err = svc.AnswerAlert(ctx, bob, AlertAnswerRequest{AlertID: changed.AlertID, Option: changed.Option})
	if err == nil {
		t.Fatal("an empty answer closed the alert")
	}
	got := unwrap(svc.AnswerAlert(ctx, bob, changed))(t)
	equal(t, "answer resolves alert", got.State, domain.AlertResolved)
	equal(t, "answer has author", got.Answer.By, bob)
	equal(t, "answer used the current share", *got.Answer.Baseline, 20.0)
	unwrap(svc.AnswerAlert(ctx, alice, accepted))(t)

	clock.at = clock.at.Add(23 * time.Hour)
	for _, member := range []domain.ID{"alice", "bob"} {
		sample(member, 4, 1)
	}
	equal(t, "closed until the check is due", len(sweep(domain.AlertOpen)), 0)
	clock.at = clock.at.Add(time.Hour)
	cursor := unwrap(read(ctx, db, func(r store.Reader) (int64, error) { return r.LatestOutboxCursor(ctx) }))(t)
	reopened := sweep(domain.AlertOpen)
	equal(t, "only the unchanged number reopens", len(reopened), 1)
	equal(t, "same alert reopens", reopened[bob.ID].ID, changed.AlertID)
	equal(t, "earlier words are stored", reopened[bob.ID].Answer.Reason, changed.Reason)
	brief := unwrap(svc.L3Brief(ctx, bob, bob.ID))(t)
	if !slices.ContainsFunc(brief.Waiting, func(l domain.StatusLine) bool {
		return l.Ref == changed.AlertID && strings.Contains(l.Question, changed.Reason)
	}) {
		t.Fatalf("the brief did not quote the previous answer: %+v", brief.Waiting)
	}
	checked := unwrap(read(ctx, db, func(r store.Reader) (waitCheck, error) {
		return svc.(*service).checkWaitInbox(ctx, r, bob.ID, cursor, "")
	}))(t)
	equal(t, "reopening wakes nobody", checked.result.Count, 0)
	equal(t, "reopening schedules no wake", checked.dueAt.IsZero(), true)

	replayed := unwrap(svc.AnswerAlert(ctx, bob, changed))(t)
	equal(t, "replaying an earlier answer leaves the alert open", replayed.State, domain.AlertOpen)
	changed.ActionToken = "review-instructions-again"
	unwrap(svc.AnswerAlert(ctx, bob, changed))(t)
	clock.at = clock.at.Add(24 * time.Hour)
	sample(alice.ID, 3, 2)
	sample(bob.ID, 5, 1)
	next := sweep(domain.AlertOpen)
	equal(t, "newly worse acceptance reopens", next[alice.ID].ID, accepted.AlertID)
	equal(t, "a lower share still above the limit stays closed", next[bob.ID].ID, domain.ID(""))

	clock.at = clock.at.Add(time.Hour)
	equal(t, "the improved sample stays closed", sweep(domain.AlertOpen)[bob.ID].ID, domain.ID(""))
	clock.at = clock.at.Add(23 * time.Hour)
	sample(bob.ID, 5, 1)
	fresh := sweep(domain.AlertOpen)[bob.ID]
	if fresh.ID == "" || fresh.ID == changed.AlertID {
		t.Fatalf("a new day with a smaller breach needs a new alert: %+v", fresh)
	}
	changed.AlertID = fresh.ID
	changed.ActionToken = "review-instructions-third"
	unwrap(svc.AnswerAlert(ctx, bob, changed))(t)
	clock.at = clock.at.Add(24 * time.Hour)
	unknown := sweep(domain.AlertOpen)[bob.ID]
	equal(t, "unknown also reopens", unknown.ID, changed.AlertID)
	if !strings.Contains(unknown.Message, "unknown") {
		t.Fatalf("unknown measurement is missing: %s", unknown.Message)
	}

	clock.at = clock.at.Add(time.Hour)
	sample(alice.ID, 4, 1)
	open = sweep(domain.AlertOpen)
	accepted.AlertID = open[alice.ID].ID
	unwrap(svc.AnswerAlert(ctx, alice, accepted))(t)
	items[alice.ID] = unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "More work"},
	}))(t)
	clock.at = clock.at.Add(time.Hour)
	sample(alice.ID, 5, 1)
	equal(t, "another item with a smaller share leaves the acceptance closed", sweep(domain.AlertOpen)[alice.ID].ID, domain.ID(""))
	clock.at = clock.at.Add(24 * time.Hour)
	sample(alice.ID, 3, 2)
	equal(t, "exceeding the accepted share reopens it", sweep(domain.AlertOpen)[alice.ID].ID, accepted.AlertID)

}

func TestTokenWasteNamesLargestRunsAndRetiresOldRules(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{ScanInterval: time.Minute}, nil, nil)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t).ID, "Result"))(t)
	item := func() domain.Dossier {
		return unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Work"}}))(t)
	}
	run := func(d domain.Dossier, age time.Duration, cause domain.RunCause, tokens int64) domain.ID {
		t.Helper()
		at := clock.at.Add(-age)
		r := domain.Run{ID: ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", Cause: cause, IntentRev: 1,
			NodeID: "node", LeaseEpoch: 1, QueuedAt: at, LeasedAt: &at, EndedAt: &at,
			Outcome: new(domain.RunSucceeded), Tokens: &tokens, TokensBeforeFirstWrite: new(int64(200_000)),
			TokenParts: domain.TokenParts{Turns: new(int64(10))}, StepUsage: domain.StepUsage{MedianStepTokens: new(int64(55_000))}}
		check(t, db.Update(ctx, func(tx store.Tx) error {
			return tx.InsertRun(ctx, r, processorEvent(ids, domain.EventRunQueued, domain.EntityRun, r.ID, &d.ID, at))
		}))
		return r.ID
	}
	for range 5 {
		run(item(), 48*time.Hour, domain.RunCauseFirst, 250_000)
	}
	for range 3 {
		run(item(), time.Hour, domain.RunCauseFirst, 250_000)
	}
	repeated := item()
	run(repeated, 48*time.Hour, domain.RunCauseFirst, 250_000)
	run(repeated, 2*time.Hour, domain.RunCauseRejected, 400_000)
	run(repeated, time.Hour, domain.RunCauseFailedCheck, 350_000)
	parked := item()
	unwrap(svc.ApplySteer(ctx, owner, steer.Request{DossierID: parked.ID, BaseRev: &parked.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark, Payload: domain.SteerPayload{Park: &domain.ParkReason{Text: "On hold"}}}))(t)
	var largest []domain.ID
	for _, tokens := range []int64{4_000_000, 3_000_000, 2_000_000, 1_000_000} {
		largest = append(largest, run(item(), time.Hour, domain.RunCauseFirst, tokens))
	}
	check(t, db.Update(ctx, func(tx store.Tx) error {
		ev := processorEvent(ids, domain.EventHostedTokenUsage, domain.EntityMember, owner.ID, nil, clock.at)
		ev.Detail.TokenIncrease = &domain.HostedTokenUsage{Session: "example", Item: parked.ID, Tokens: new(int64(25_000))}
		if err := tx.AppendEvent(ctx, ev); err != nil {
			return err
		}
		for _, rule := range []string{"first_step", "closed_items", "supervisor"} {
			a := domain.Alert{ID: domain.ID(rule), Kind: domain.AlertTokenWaste, RootCauseKey: "token_waste:" + rule + ":" + string(parked.ID),
				Addressee: owner.ID, DossierIDs: []domain.ID{parked.ID}, State: domain.AlertOpen, Tier: domain.InboxP1, OpenedAt: clock.at, Message: "Old alert"}
			if err := tx.InsertAlert(ctx, a, processorEvent(ids, domain.EventAlertOpened, domain.EntityAlert, a.ID, nil, clock.at)); err != nil {
				return err
			}
		}
		oldAnswer := domain.Alert{ID: "old-answer", Kind: domain.AlertTokenWaste, RootCauseKey: "token_waste:closed_items:" + string(owner.ID),
			Addressee: owner.ID, Tier: domain.InboxP1, State: domain.AlertResolved, OpenedAt: clock.at, ResolvedAt: &clock.at,
			Answer: &domain.AlertAnswer{Option: "accepted", By: owner, At: clock.at, Baseline: new(6.0), Reason: "Earlier decision."}}
		return tx.InsertAlert(ctx, oldAnswer, processorEvent(ids, domain.EventAlertResolved, domain.EntityAlert, oldAnswer.ID, nil, clock.at))
	}))
	check(t, svc.Sweep(ctx))
	alerts := unwrap(read(ctx, db, func(r store.Reader) ([]domain.Alert, error) { return r.Alerts(ctx, new(domain.AlertOpen)) }))(t)
	waste := slices.DeleteFunc(alerts, func(a domain.Alert) bool { return a.Kind != domain.AlertTokenWaste })
	if len(waste) != 1 || !strings.Contains(waste[0].Message, "7000000") {
		t.Fatalf("want a single alert naming the 7000000-token excess, got %+v", waste)
	}
	for _, id := range largest[:3] {
		if !strings.Contains(waste[0].Message, string(id)) {
			t.Fatalf("missing run %s in %s", id, waste[0].Message)
		}
	}
	if strings.Contains(waste[0].Message, "(run "+string(largest[3])+")") {
		t.Fatalf("fourth run named in %s", waste[0].Message)
	}
	view := unwrap(svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
	var decoded domain.EfficiencyView
	check(t, json.Unmarshal(unwrap(json.Marshal(view))(t), &decoded))
	if len(decoded.TokenWaste) != 1 {
		t.Fatalf("want one person's token waste in Efficiency JSON: %+v", decoded.TokenWaste)
	}
	share := decoded.TokenWaste[0]
	if share.Total != 11_525_000 || share.Waste != 7_750_000 || len(share.Parts) != 3 {
		t.Fatalf("want only the kind excess and repeated rounds counted: %+v", share)
	}
	top := share.Parts[0]
	if top.Tokens != 7_000_000 || len(top.Runs) != 3 || share.KindUnmeasured != 0 {
		t.Fatalf("unexpected kind evidence: %+v", top)
	}
	for i, run := range top.Runs {
		if run.Item == "" || run.Round != 1 || run.RunID != largest[i] ||
			run.Tokens != int64(4-i)*1_000_000 || run.ModelCalls == nil || *run.ModelCalls != 10 ||
			run.MedianTokensPerCall == nil || *run.MedianTokensPerCall != 55_000 ||
			run.BeforeFirstWrite == nil || *run.BeforeFirstWrite != 200_000 {
			t.Fatalf("incomplete run evidence: %+v", run)
		}
	}
	for _, part := range share.Parts[1:] {
		for _, r := range part.Runs {
			equal(t, "round number includes earlier rounds", r.Round, map[string]int{"rounds repeated after rejected": 2, "rounds repeated after failed check": 3}[part.Cause])
		}
	}
	old := unwrap(read(ctx, db, func(r store.Reader) (domain.Alert, error) { return r.Alert(ctx, "old-answer") }))(t)
	if old.Answer == nil || old.Answer.Baseline == nil || *old.Answer.Baseline != 6 || old.Answer.Reason != "Earlier decision." {
		t.Fatalf("legacy answer changed: %+v", old.Answer)
	}

	rows := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAlertResolved}}))(t)
	for _, rule := range []string{"first_step", "closed_items", "supervisor"} {
		if !slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
			return row.EntityID == domain.ID(rule) && row.Detail.ReasonCode == "token_waste:rule_replaced"
		}) {
			t.Fatalf("missing replacement of %s", rule)
		}
	}
}
