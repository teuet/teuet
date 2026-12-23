package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestKernelRelayedGoalsLifecycleAndRevert(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	s := f.svc.(*service)

	alice := owner // id "alice"
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	unwrap(f.svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: alice.ID}))(t)
	unwrap(f.svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: bob.ID}))(t)
	unwrap(f.svc.IssueToken(ctx, alice, IssueTokenRequest{
		Principal: aliceL3, Owner: alice.ID, TokenHash: domain.Hash(strings.Repeat("a", 64)),
	}))(t)

	relay := domain.MessageRelay{OnBehalfOf: alice.ID, SourceMsgID: "msg-1", Quote: "Ship v1 with alice by Friday"}
	fields := domain.GoalFields{MessageRelay: relay}

	// 1. No verifier configured -> refused with plain-language reason.
	if _, err := f.svc.CreateObjective(ctx, aliceL3, "Ship v1", 2, fields); !errors.Is(err, ErrForbidden) ||
		!strings.Contains(err.Error(), "no message check is set up on this server") {
		t.Fatalf("no verifier: got %v, want ErrForbidden naming missing message check", err)
	}

	// Configure verifier: accepts msg-1/msg-2 from alice only.
	s.cfg.VerifyMessage = func(_ context.Context, human domain.ID, msg, quote string, _ time.Time) (bool, error) {
		if human != alice.ID {
			return false, nil
		}
		return (msg == "msg-1" || msg == "msg-2") && strings.Contains(quote, "Ship"), nil
	}

	// 2. No quote / no relay -> refused on add and every edit.
	if _, err := f.svc.CreateObjective(ctx, aliceL3, "No quote", 2); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no relay add objective: got %v, want ErrForbidden", err)
	}
	if _, err := f.svc.CreateObjective(ctx, aliceL3, "No quote", 2, domain.GoalFields{
		MessageRelay: domain.MessageRelay{OnBehalfOf: alice.ID, SourceMsgID: "msg-1"},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing quote: got %v, want ErrForbidden", err)
	}
	if err := f.svc.EditObjective(ctx, aliceL3, f.kr.ObjectiveID, "Unquoted"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no relay edit objective: got %v, want ErrForbidden", err)
	}
	if err := f.svc.SetObjectivePriority(ctx, aliceL3, f.kr.ObjectiveID, 5); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no relay priority: got %v, want ErrForbidden", err)
	}
	if err := f.svc.SetObjectiveClosed(ctx, aliceL3, f.kr.ObjectiveID, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no relay close objective: got %v, want ErrForbidden", err)
	}

	// 3. Not verified and quote of somebody else -> refused with plain-language reason.
	if _, err := f.svc.CreateObjective(ctx, aliceL3, "Unverified", 2, domain.GoalFields{
		MessageRelay: domain.MessageRelay{OnBehalfOf: alice.ID, SourceMsgID: "msg-bad", Quote: "Ship v1"},
	}); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "the check did not confirm that this person wrote the quoted message") {
		t.Fatalf("not verified: got %v, want ErrForbidden naming unconfirmed message", err)
	}
	if _, err := f.svc.CreateObjective(ctx, aliceL3, "Other person", 2, domain.GoalFields{
		MessageRelay: domain.MessageRelay{OnBehalfOf: bob.ID, SourceMsgID: "msg-1", Quote: "Ship v1"},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("quote of somebody else (on_behalf_of=bob): got %v, want ErrForbidden", err)
	}
	if _, err := f.svc.CreateObjective(ctx, aliceL3, "Wrong quote", 2, domain.GoalFields{
		MessageRelay: domain.MessageRelay{OnBehalfOf: alice.ID, SourceMsgID: "msg-1", Quote: "Unrelated words"},
	}); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "the check did not confirm that this person wrote the quoted message") {
		t.Fatalf("unmatched quote: got %v, want ErrForbidden naming unconfirmed message", err)
	}

	// 4. Emergency stays human-only: setting/clearing, and any relayed goal write on or under an
	// emergency Objective while the flag is still set.
	if err := f.svc.SetObjectiveEmergency(ctx, aliceL3, f.kr.ObjectiveID, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("supervisor emergency: got %v, want ErrForbidden", err)
	}
	emObj := unwrap(f.svc.CreateObjective(ctx, alice, "Emergency objective", 1))(t)
	emKR := unwrap(f.svc.CreateKeyResult(ctx, alice, emObj.ID, "Emergency KR", domain.GoalFields{Owner: &alice.ID}))(t)
	check(t, f.svc.SetObjectiveEmergency(ctx, alice, emObj.ID, true))

	// Every relayed write on the emergency Objective or its KR is refused while Emergency is set.
	if err := f.svc.EditObjective(ctx, aliceL3, emObj.ID, "Renamed", fields); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed edit emergency objective: got %v, want ErrForbidden", err)
	}
	if err := f.svc.SetObjectivePriority(ctx, aliceL3, emObj.ID, 9, relay); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed priority emergency objective: got %v, want ErrForbidden", err)
	}
	if err := f.svc.SetObjectiveClosed(ctx, aliceL3, emObj.ID, true, relay); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed close emergency objective: got %v, want ErrForbidden", err)
	}
	if _, err := f.svc.CreateKeyResult(ctx, aliceL3, emObj.ID, "Added under emergency", fields); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed add kr under emergency objective: got %v, want ErrForbidden", err)
	}
	if err := f.svc.EditKeyResult(ctx, aliceL3, emKR.ID, "Renamed KR", fields); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed edit kr under emergency objective: got %v, want ErrForbidden", err)
	}
	if err := f.svc.SetKeyResultClosed(ctx, aliceL3, emKR.ID, true, relay); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed close kr under emergency objective: got %v, want ErrForbidden", err)
	}
	normalObj := unwrap(f.svc.CreateObjective(ctx, alice, "Normal target", 4))(t)
	normalKR := unwrap(f.svc.CreateKeyResult(ctx, alice, normalObj.ID, "Normal KR"))(t)
	if err := f.svc.MoveKeyResult(ctx, aliceL3, emKR.ID, normalObj.ID, relay); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed move kr out of emergency objective: got %v, want ErrForbidden", err)
	}
	if err := f.svc.MoveKeyResult(ctx, aliceL3, normalKR.ID, emObj.ID, relay); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed move kr into emergency objective: got %v, want ErrForbidden", err)
	}
	// Progress on current_value under an emergency Objective stays allowed without a quote.
	emProgress := "50%"
	check(t, f.svc.EditKeyResult(ctx, aliceL3, emKR.ID, "", domain.GoalFields{CurrentValue: &emProgress}))
	// Nothing else changed on emObj; alice herself can still edit, close, and reopen it.
	gotEmObj := unwrap(read(ctx, f.db, func(r store.Reader) (domain.Objective, error) { return r.Objective(ctx, emObj.ID) }))(t)
	equal(t, "emergency title unchanged", gotEmObj.Title, "Emergency objective")
	equal(t, "emergency priority unchanged", gotEmObj.Priority, 1)
	check(t, f.svc.EditObjective(ctx, alice, emObj.ID, "Emergency objective v2"))
	check(t, f.svc.SetObjectiveClosed(ctx, alice, emObj.ID, true))
	if err := f.svc.SetObjectiveClosed(ctx, aliceL3, emObj.ID, false, relay); !errors.Is(err, ErrForbidden) {
		t.Fatalf("relayed reopen emergency objective: got %v, want ErrForbidden", err)
	}
	check(t, f.svc.SetObjectiveClosed(ctx, alice, emObj.ID, false))

	// 5. Person as today (without relay) works; human with relay is refused.
	humanObj := unwrap(f.svc.CreateObjective(ctx, alice, "Direct human objective", 3))(t)
	if _, err := f.svc.CreateObjective(ctx, alice, "Human relayed", 3, fields); !errors.Is(err, ErrForbidden) {
		t.Fatalf("human with relay: got %v, want ErrForbidden", err)
	}

	// 6. One verified message backs multiple goals (add objective + add KR).
	due := "2026-06-01"
	target := "100%"
	obj := unwrap(f.svc.CreateObjective(ctx, aliceL3, "Ship v1", 2, domain.GoalFields{
		MessageRelay: relay, Owner: &alice.ID, DueOn: &due,
	}))(t)
	kr := unwrap(f.svc.CreateKeyResult(ctx, aliceL3, obj.ID, "Zero regressions", domain.GoalFields{
		MessageRelay: relay, Owner: &alice.ID, DueOn: &due, TargetValue: &target,
	}))(t)

	// 7. Current value of KR needs no quote for KR owner's supervisor.
	cur := "40%"
	check(t, f.svc.EditKeyResult(ctx, aliceL3, kr.ID, "", domain.GoalFields{CurrentValue: &cur}))

	// 8. Every relayed edit works and can be taken back while it is the last change of that goal.
	capture := func(fn func(context.Context) error) domain.ID {
		t.Helper()
		var evID domain.ID
		check(t, fn(domain.CaptureEventID(ctx, &evID)))
		if evID == "" {
			t.Fatal("expected recorded audit event ID")
		}
		return evID
	}
	newDue := "2026-06-15"
	newTarget := "99.9%"
	evEditObj := capture(func(c context.Context) error {
		return f.svc.EditObjective(c, aliceL3, obj.ID, "Ship v1.1", domain.GoalFields{
			MessageRelay: relay, Owner: &bob.ID, DueOn: &newDue, Reason: "alice moved date",
		})
	})
	// Wrong person or supervisor refused on take-back.
	if err := f.svc.RevertRelayedGoal(ctx, bob, evEditObj); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob revert alice's goal: got %v, want ErrForbidden", err)
	}
	if err := f.svc.RevertRelayedGoal(ctx, aliceL3, evEditObj); !errors.Is(err, ErrForbidden) {
		t.Fatalf("supervisor revert: got %v, want ErrForbidden", err)
	}
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evEditObj))
	gotObj := unwrap(read(ctx, f.db, func(r store.Reader) (domain.Objective, error) { return r.Objective(ctx, obj.ID) }))(t)
	equal(t, "title restored", gotObj.Title, "Ship v1")
	equal(t, "owner restored", gotObj.Owner, alice.ID)
	equal(t, "due restored", gotObj.DueOn, due)

	evPrio := capture(func(c context.Context) error {
		return f.svc.SetObjectivePriority(c, aliceL3, obj.ID, 1, relay)
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evPrio))
	gotObj = unwrap(read(ctx, f.db, func(r store.Reader) (domain.Objective, error) { return r.Objective(ctx, obj.ID) }))(t)
	equal(t, "priority restored", gotObj.Priority, 2)

	evEditKR := capture(func(c context.Context) error {
		return f.svc.EditKeyResult(c, aliceL3, kr.ID, "Zero p0 regressions", domain.GoalFields{
			MessageRelay: relay, TargetValue: &newTarget,
		})
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evEditKR))
	evMoveKR := capture(func(c context.Context) error {
		return f.svc.MoveKeyResult(c, aliceL3, kr.ID, humanObj.ID, relay)
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evMoveKR))
	gotKR := unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, kr.ID) }))(t)
	equal(t, "kr moved back", gotKR.ObjectiveID, obj.ID)

	check(t, f.svc.SetKeyResultClosed(ctx, aliceL3, kr.ID, true, relay))
	check(t, f.svc.SetKeyResultClosed(ctx, aliceL3, kr.ID, false, relay))
	check(t, f.svc.SetObjectiveClosed(ctx, aliceL3, obj.ID, true, relay))
	check(t, f.svc.SetObjectiveClosed(ctx, aliceL3, obj.ID, false, relay))

	// TeamView lists relayed goals naming supervisor, person, message ID, and quote.
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	if len(team.RelayedGoals) < 10 {
		t.Fatalf("expected >= 10 relayed goals in TeamView, got %d", len(team.RelayedGoals))
	}
	for _, g := range team.RelayedGoals {
		equal(t, "actor", g.Actor, aliceL3)
		equal(t, "on_behalf_of", g.OnBehalfOf, alice.ID)
		equal(t, "source_msg_id", g.SourceMsgID, "msg-1")
		equal(t, "quote", g.Quote, relay.Quote)
	}

	// 9. Take back a newly added goal (with no later change to it) while active work exists under it:
	// goal closes, work is kept, waits, and says why.
	var enterNewKR domain.ID
	freshKR := unwrap(f.svc.CreateKeyResult(domain.CaptureEventID(ctx, &enterNewKR), aliceL3, obj.ID, "Fresh KR", domain.GoalFields{
		MessageRelay: relay,
	}))(t)
	d := unwrap(f.svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
		KRID: freshKR.ID, Owner: alice.ID,
		Intent: domain.IntentDraft{Goal: "Implement check"},
	}))(t)
	// bob's item under the same goal is bob's: taking back alice's goal leaves it alone.
	bobItem := unwrap(f.svc.CreateDossier(ctx, bob, domain.DossierDraft{
		KRID: freshKR.ID, Owner: bob.ID,
		Intent: domain.IntentDraft{Goal: "Implement other check"},
	}))(t)
	check(t, f.svc.RevertRelayedGoal(ctx, alice, enterNewKR))
	if got := f.dossier(bobItem.ID); got.State == domain.DossierParked {
		t.Fatalf("taking back alice's goal parked bob's item: %+v", got.ParkReason)
	}
	// Second revert on the same event changes nothing and says so.
	if err := f.svc.RevertRelayedGoal(ctx, alice, enterNewKR); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "already taken back") {
		t.Fatalf("second revert: got %v, want ErrInvalid already taken back", err)
	}
	// Passing a goal entity ID instead of an event ID is not resolved.
	if err := f.svc.RevertRelayedGoal(ctx, alice, freshKR.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revert by entity ID: got %v, want ErrNotFound", err)
	}

	gotKR = unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, freshKR.ID) }))(t)
	equal(t, "new kr closed on take back", gotKR.Closed, true)
	gotDossier := f.dossier(d.ID)
	equal(t, "work kept and waiting (parked)", gotDossier.State, domain.DossierParked)
	if gotDossier.ParkReason == nil || !strings.Contains(gotDossier.ParkReason.Text, "taken back") {
		t.Fatalf("expected park reason explaining take-back, got %+v", gotDossier.ParkReason)
	}
}

func TestKernelRelayedGoalSupersededAndMoveDestinationAndOpenWork(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	s := f.svc.(*service)

	alice := owner
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	unwrap(f.svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: alice.ID}))(t)
	unwrap(f.svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: bob.ID}))(t)
	unwrap(f.svc.IssueToken(ctx, alice, IssueTokenRequest{
		Principal: aliceL3, Owner: alice.ID, TokenHash: domain.Hash(strings.Repeat("b", 64)),
	}))(t)
	s.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil }
	relay := domain.MessageRelay{OnBehalfOf: alice.ID, SourceMsgID: "msg-sup", Quote: "Adjust goals"}

	capture := func(fn func(context.Context) error) domain.ID {
		t.Helper()
		var evID domain.ID
		check(t, fn(domain.CaptureEventID(ctx, &evID)))
		if evID == "" {
			t.Fatal("expected recorded audit event ID")
		}
		return evID
	}

	// Setup Objective A, Objective B, and KR under A.
	due1, due2, due3 := "2026-06-01", "2026-06-15", "2026-07-01"
	tgt1, tgt2, tgt3 := "50%", "80%", "95%"
	objA := unwrap(f.svc.CreateObjective(ctx, alice, "Obj A", 2, domain.GoalFields{Owner: &alice.ID, DueOn: &due1}))(t)
	objB := unwrap(f.svc.CreateObjective(ctx, alice, "Obj B", 3))(t)
	kr := unwrap(f.svc.CreateKeyResult(ctx, alice, objA.ID, "KR 1", domain.GoalFields{
		Owner: &alice.ID, DueOn: &due1, TargetValue: &tgt1,
	}))(t)

	// 1. Any later write to the same goal (even to another field, or saving the same due date)
	// refuses take-back and names the edit command.
	evObjTitle := capture(func(c context.Context) error {
		return f.svc.EditObjective(c, aliceL3, objA.ID, "Obj A relayed", domain.GoalFields{MessageRelay: relay})
	})
	check(t, f.svc.EditObjective(ctx, alice, objA.ID, "", domain.GoalFields{DueOn: &due1}))
	if err := f.svc.RevertRelayedGoal(ctx, alice, evObjTitle); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet objective edit ") {
		t.Fatalf("later same-value due date on objective: got %v, want ErrInvalid naming teuet objective edit", err)
	}
	check(t, f.svc.EditObjective(ctx, alice, objA.ID, "", domain.GoalFields{DueOn: &due2, Reason: "alice date"}))
	if err := f.svc.RevertRelayedGoal(ctx, alice, evObjTitle); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet objective edit ") {
		t.Fatalf("later edit on other field: got %v, want ErrInvalid naming teuet objective edit", err)
	}
	gotA := unwrap(read(ctx, f.db, func(r store.Reader) (domain.Objective, error) { return r.Objective(ctx, objA.ID) }))(t)
	equal(t, "title untouched on refused revert", gotA.Title, "Obj A relayed")
	equal(t, "due_on untouched on refused revert", gotA.DueOn, due2)

	// 2. Later write to a KR (including saving the current due date) refuses take-back and names teuet kr edit.
	evTarget := capture(func(c context.Context) error {
		return f.svc.EditKeyResult(c, aliceL3, kr.ID, "", domain.GoalFields{MessageRelay: relay, TargetValue: &tgt2})
	})
	check(t, f.svc.EditKeyResult(ctx, alice, kr.ID, "", domain.GoalFields{DueOn: &due1}))
	if err := f.svc.RevertRelayedGoal(ctx, alice, evTarget); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet kr edit ") {
		t.Fatalf("later same-value due date on kr: got %v, want ErrInvalid naming teuet kr edit", err)
	}
	check(t, f.svc.EditKeyResult(ctx, alice, kr.ID, "", domain.GoalFields{TargetValue: &tgt3}))
	if err := f.svc.RevertRelayedGoal(ctx, alice, evTarget); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet kr edit ") {
		t.Fatalf("superseded kr revert: got %v, want ErrInvalid naming teuet kr edit", err)
	}

	// 3. Taking back a creation is also refused if anything was written to the goal since.
	var evCreateObj domain.ID
	newObj := unwrap(f.svc.CreateObjective(domain.CaptureEventID(ctx, &evCreateObj), aliceL3, "Relayed new", 5, domain.GoalFields{MessageRelay: relay}))(t)
	check(t, f.svc.EditObjective(ctx, alice, newObj.ID, "Edited by alice"))
	if err := f.svc.RevertRelayedGoal(ctx, alice, evCreateObj); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet objective edit ") {
		t.Fatalf("revert created objective after later edit: got %v, want ErrInvalid", err)
	}
	gotNew := unwrap(read(ctx, f.db, func(r store.Reader) (domain.Objective, error) { return r.Objective(ctx, newObj.ID) }))(t)
	equal(t, "created objective stays open on refused revert", gotNew.Closed, false)
	_ = due3

	// 4. Move KR from A to B, close empty A, add work under KR, take back move -> refused with reopen command.
	krMove := unwrap(f.svc.CreateKeyResult(ctx, alice, objA.ID, "Move me"))(t)
	evMove := capture(func(c context.Context) error {
		return f.svc.MoveKeyResult(c, aliceL3, krMove.ID, objB.ID, relay)
	})
	check(t, f.svc.SetObjectiveClosed(ctx, alice, objA.ID, true))
	workUnderMoved := unwrap(f.svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
		KRID: krMove.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Open work under moved KR"},
	}))(t)
	if err := f.svc.RevertRelayedGoal(ctx, alice, evMove); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet objective reopen ") {
		t.Fatalf("revert move to closed parent: got %v, want ErrInvalid with reopen command", err)
	}
	gotMovedKR := unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, krMove.ID) }))(t)
	equal(t, "kr stays under B", gotMovedKR.ObjectiveID, objB.ID)
	equal(t, "work stays open", f.dossier(workUnderMoved.ID).State, domain.DossierOpen)

	// Reopen A -> now taking back the move succeeds cleanly.
	check(t, f.svc.SetObjectiveClosed(ctx, alice, objA.ID, false))
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evMove))
	gotMovedKR = unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, krMove.ID) }))(t)
	equal(t, "kr restored to open A", gotMovedKR.ObjectiveID, objA.ID)

	// 10. Taking back a relayed reopen with open work under the goal parks the work and records why.
	objReopen := unwrap(f.svc.CreateObjective(ctx, alice, "Reopen me", 6))(t)
	krReopen := unwrap(f.svc.CreateKeyResult(ctx, alice, objReopen.ID, "KR reopen"))(t)
	check(t, f.svc.SetKeyResultClosed(ctx, alice, krReopen.ID, true))
	evReopenKR := capture(func(c context.Context) error {
		return f.svc.SetKeyResultClosed(c, aliceL3, krReopen.ID, false, relay)
	})
	workUnderReopened := unwrap(f.svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
		KRID: krReopen.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Work added after reopen"},
	}))(t)
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evReopenKR))
	gotKRReopen := unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, krReopen.ID) }))(t)
	equal(t, "reopened kr closed on take back", gotKRReopen.Closed, true)
	gotWork := f.dossier(workUnderReopened.ID)
	equal(t, "work under reopened kr parked", gotWork.State, domain.DossierParked)
	if gotWork.ParkReason == nil || !strings.Contains(gotWork.ParkReason.Text, "taken back") {
		t.Fatalf("expected park reason, got %+v", gotWork.ParkReason)
	}

	// 11. Same-value relays for edit, priority, close/reopen, and move each record an event ID,
	// and taking each back leaves the goal and its work unchanged.
	sameObj := unwrap(f.svc.CreateObjective(ctx, alice, "Same obj", 2, domain.GoalFields{DueOn: &due1}))(t)
	sameKR := unwrap(f.svc.CreateKeyResult(ctx, alice, sameObj.ID, "Same KR", domain.GoalFields{DueOn: &due1}))(t)
	sameWork := unwrap(f.svc.CreateDossier(ctx, aliceL3, domain.DossierDraft{
		KRID: sameKR.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Open work"},
	}))(t)
	evSameEdit := capture(func(c context.Context) error {
		return f.svc.EditObjective(c, aliceL3, sameObj.ID, "Same obj", domain.GoalFields{MessageRelay: relay})
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evSameEdit))
	evSamePrio := capture(func(c context.Context) error {
		return f.svc.SetObjectivePriority(c, aliceL3, sameObj.ID, 2, relay)
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evSamePrio))
	evSameReopenObj := capture(func(c context.Context) error {
		return f.svc.SetObjectiveClosed(c, aliceL3, sameObj.ID, false, relay)
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evSameReopenObj))
	evSameReopenKR := capture(func(c context.Context) error {
		return f.svc.SetKeyResultClosed(c, aliceL3, sameKR.ID, false, relay)
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evSameReopenKR))
	evSameMoveKR := capture(func(c context.Context) error {
		return f.svc.MoveKeyResult(c, aliceL3, sameKR.ID, sameObj.ID, relay)
	})
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evSameMoveKR))
	gotSameObj := unwrap(read(ctx, f.db, func(r store.Reader) (domain.Objective, error) { return r.Objective(ctx, sameObj.ID) }))(t)
	gotSameKR := unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, sameKR.ID) }))(t)
	equal(t, "same-value reverts keep objective open", gotSameObj.Closed, false)
	equal(t, "same-value reverts keep objective priority", gotSameObj.Priority, 2)
	equal(t, "same-value reverts keep kr open", gotSameKR.Closed, false)
	equal(t, "same-value reverts keep kr handle", gotSameKR.Handle.Handle, sameKR.Handle.Handle)
	equal(t, "same-value reverts keep work open", f.dossier(sameWork.ID).State, domain.DossierOpen)

	// Same-state close on an already closed KR preserves ClosedAt and taking it back keeps it closed.
	closedKR := unwrap(f.svc.CreateKeyResult(ctx, alice, sameObj.ID, "Closed KR"))(t)
	check(t, f.svc.SetKeyResultClosed(ctx, alice, closedKR.ID, true))
	origClosedAt := unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, closedKR.ID) }))(t).ClosedAt
	f.clock.at = f.clock.at.Add(time.Hour)
	evSameCloseKR := capture(func(c context.Context) error {
		return f.svc.SetKeyResultClosed(c, aliceL3, closedKR.ID, true, relay)
	})
	gotClosedKR := unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, closedKR.ID) }))(t)
	if origClosedAt == nil || gotClosedKR.ClosedAt == nil || !gotClosedKR.ClosedAt.Equal(*origClosedAt) {
		t.Fatalf("same-state close changed ClosedAt: got %v, want %v", gotClosedKR.ClosedAt, origClosedAt)
	}
	check(t, f.svc.RevertRelayedGoal(ctx, alice, evSameCloseKR))
	gotClosedKR = unwrap(read(ctx, f.db, func(r store.Reader) (domain.KeyResult, error) { return r.KeyResult(ctx, closedKR.ID) }))(t)
	equal(t, "taking back same-state close keeps kr closed", gotClosedKR.Closed, true)

	// 12. Goal aliases stay with the person; supervisors can still alias work items.
	emObj := unwrap(f.svc.CreateObjective(ctx, alice, "Emergency alias", 1))(t)
	check(t, f.svc.SetObjectiveEmergency(ctx, alice, emObj.ID, true))
	for _, tc := range []struct {
		name string
		kind domain.EntityKind
		id   domain.ID
	}{
		{"objective", domain.EntityObjective, sameObj.ID},
		{"kr", domain.EntityKeyResult, sameKR.ID},
		{"emergency objective", domain.EntityObjective, emObj.ID},
	} {
		err := f.svc.SetAlias(ctx, aliceL3, tc.kind, tc.id, "sup-alias")
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "goal alias stays with the person") {
			t.Fatalf("supervisor alias on %s: got %v, want ErrForbidden naming goal alias", tc.name, err)
		}
	}
	check(t, f.svc.SetAlias(ctx, aliceL3, domain.EntityDossier, sameWork.ID, "work-alias"))
	check(t, f.svc.SetAlias(ctx, alice, domain.EntityObjective, sameObj.ID, "obj-alias"))
	check(t, f.svc.SetAlias(ctx, alice, domain.EntityKeyResult, sameKR.ID, "kr-alias"))
	check(t, f.svc.SetAlias(ctx, alice, domain.EntityObjective, emObj.ID, "em-alias"))
	check(t, f.svc.SetAlias(ctx, alice, domain.EntityDossier, sameWork.ID, "work-alias-2"))

	// 13. Explicitly saving an existing goal alias records a later write and blocks take-back.
	evTitleObj := capture(func(c context.Context) error {
		return f.svc.EditObjective(c, aliceL3, sameObj.ID, "Same obj renamed", domain.GoalFields{MessageRelay: relay})
	})
	check(t, f.svc.SetAlias(ctx, alice, domain.EntityObjective, sameObj.ID, "obj-alias"))
	if err := f.svc.RevertRelayedGoal(ctx, alice, evTitleObj); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet objective edit ") {
		t.Fatalf("revert objective after same-alias save: got %v, want ErrInvalid naming edit command", err)
	}
	evTitleKR := capture(func(c context.Context) error {
		return f.svc.EditKeyResult(c, aliceL3, sameKR.ID, "Same KR renamed", domain.GoalFields{MessageRelay: relay})
	})
	check(t, f.svc.SetAlias(ctx, alice, domain.EntityKeyResult, sameKR.ID, "kr-alias"))
	if err := f.svc.RevertRelayedGoal(ctx, alice, evTitleKR); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "teuet kr edit ") {
		t.Fatalf("revert kr after same-alias save: got %v, want ErrInvalid naming edit command", err)
	}
}
