package kernel

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

var deadlineAlice = domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}

func deadlineLedger(t *testing.T) (Service, store.Database, *manualClock) {
	t.Helper()
	db := unwrap(store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.sqlite")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 3, 11, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)
	unwrap(svc.UpsertMember(t.Context(), deadlineAlice, UpsertMemberRequest{MemberID: "alice", Timezone: "America/Los_Angeles"}))(t)
	unwrap(svc.UpsertMember(t.Context(), deadlineAlice, UpsertMemberRequest{MemberID: "bob"}))(t)
	return svc, db, clock
}

func overdueAlerts(t *testing.T, db store.Database) map[string]domain.Alert {
	t.Helper()
	open := domain.AlertOpen
	alerts := unwrap(read(t.Context(), db, func(r store.Reader) ([]domain.Alert, error) {
		return r.Alerts(t.Context(), &open)
	}))(t)
	result := make(map[string]domain.Alert)
	for _, a := range alerts {
		if a.Kind != domain.AlertOverdue {
			continue
		}
		if _, exists := result[a.RootCauseKey]; exists {
			t.Fatalf("multiple open alerts for %s", a.RootCauseKey)
		}
		result[a.RootCauseKey] = a
	}
	return result
}

func TestDeadlineObjectiveAlertLifecycle(t *testing.T) {
	svc, reader, clock := deadlineLedger(t)
	ctx := t.Context()
	makeGoal := func(title string, owner *domain.ID) domain.Objective {
		return unwrap(svc.CreateObjective(ctx, deadlineAlice, title, 1, domain.GoalFields{Owner: owner, DueOn: ptr("2030-03-10")}))(t)
	}
	unowned := makeGoal("First objective", nil)
	owned := makeGoal("Second objective", ptr(domain.ID("alice")))
	view := unwrap(svc.GoalsView(ctx))(t)
	unownedProgress, _ := findObjective(view, unowned.ID)
	ownedProgress, _ := findObjective(view, owned.ID)
	equal(t, "unowned owner", unownedProgress.Objective.Owner, "")
	equal(t, "UTC overdue", unownedProgress.Objective.Deadline.Overdue, true)
	equal(t, "local due soon", ownedProgress.Objective.Deadline.DueSoon, true)
	check(t, svc.Sweep(ctx))
	alerts := overdueAlerts(t, reader)
	equal(t, "one alert for each person before local midnight", len(alerts), 2)
	equal(t, "without an owner, first person", alerts[string(unowned.ID)].Addressee, "alice")
	equal(t, "without an owner, second person", alerts[string(unowned.ID)+":bob"].Addressee, "bob")

	clock.at = clock.at.Add(7 * time.Hour)
	check(t, svc.Sweep(ctx))
	alerts = overdueAlerts(t, reader)
	equal(t, "alerts after local midnight", len(alerts), 3)
	equal(t, "owned alert", alerts[string(owned.ID)].Addressee, "alice")
	now := unwrap(svc.Now(ctx, owner.ID))(t)
	equal(t, "due entries", len(now.Deadlines), 2)

	if err := svc.EditObjective(ctx, deadlineAlice, unowned.ID, "", domain.GoalFields{DueOn: ptr("2030-03-12")}); err == nil {
		t.Fatal("moved a set date without a reason")
	}
	check(t, svc.EditObjective(ctx, deadlineAlice, unowned.ID, "", domain.GoalFields{DueOn: ptr("2030-03-12"), Reason: "New date"}))
	check(t, svc.Sweep(ctx))
	equal(t, "moving date leaves only the owned alert", len(overdueAlerts(t, reader)), 1)
	check(t, svc.EditObjective(ctx, deadlineAlice, unowned.ID, "", domain.GoalFields{DueOn: ptr("2030-03-10"), Reason: "Restore date"}))
	check(t, svc.Sweep(ctx))
	original := overdueAlerts(t, reader)[string(unowned.ID)]
	for _, next := range []domain.ID{"alice", "bob", ""} {
		check(t, svc.EditObjective(ctx, deadlineAlice, unowned.ID, "", domain.GoalFields{Owner: &next, Reason: "Change responsibility"}))
		check(t, svc.Sweep(ctx))
		alerts = overdueAlerts(t, reader)
		assigned, other := next, ""
		if next == "" { // bob keeps his, alice gets one again
			assigned, other = "bob", "alice"
		}
		equal(t, "reassigned alert", alerts[string(unowned.ID)].Addressee, assigned)
		equal(t, "same alert", alerts[string(unowned.ID)].ID, original.ID)
		equal(t, "alert of the other person", string(alerts[string(unowned.ID)+":alice"].Addressee), other)
	}
	check(t, svc.SetObjectiveClosed(ctx, deadlineAlice, unowned.ID, true))
	check(t, svc.Sweep(ctx))
	equal(t, "closing resolves alert", overdueAlerts(t, reader)[string(unowned.ID)].ID, "")
	view = unwrap(svc.GoalsView(ctx))(t)
	equal(t, "closed status", view.Closed[0].Objective.Deadline.Overdue, false)
}

func TestDeadlineKeyResultOwnersAndInheritance(t *testing.T) {
	svc, reader, _ := deadlineLedger(t)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, deadlineAlice, "Objective", 1))(t)
	for _, tc := range []struct {
		name      string
		owner     *domain.ID
		withItems bool
		addressee domain.ID
	}{
		{"set", ptr(domain.ID("bob")), true, "bob"},
		{"derived", nil, true, "alice"},
		{"unowned", nil, false, "alice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kr := unwrap(svc.CreateKeyResult(ctx, deadlineAlice, o.ID, tc.name, domain.GoalFields{Owner: tc.owner, DueOn: ptr("2030-03-09"), TargetValue: ptr("10")}))(t)
			var inherited domain.Dossier
			if tc.withItems {
				draft := domain.DossierDraft{KRID: kr.ID, Owner: "alice", Intent: domain.IntentDraft{Goal: "Deliver"}, RepoTargets: []domain.RepoTarget{}}
				inherited = unwrap(svc.CreateDossier(ctx, deadlineAlice, draft))(t)
				draft.DueOn = "2030-03-08"
				own := unwrap(svc.CreateDossier(ctx, deadlineAlice, draft))(t)
				view := unwrap(svc.DossierView(ctx, inherited.ID))(t)
				equal(t, "own date remains empty", view.Dossier.DueOn, "")
				equal(t, "inherited provenance", *view.Dossier.Deadline.Own, false)
				equal(t, "inherited date", view.Dossier.Deadline.DueOn, "2030-03-09")
				check(t, svc.Sweep(ctx))
				equal(t, "own date raises alert", overdueAlerts(t, reader)[string(own.ID)].Addressee, "alice")
				if _, err := svc.RetitleDossier(ctx, deadlineAlice, own.ID, "", domain.GoalFields{DueOn: ptr("")}); err == nil {
					t.Fatal("cleared own date without a reason")
				}
				unwrap(svc.RetitleDossier(ctx, deadlineAlice, own.ID, "", domain.GoalFields{DueOn: ptr(""), Reason: "Follow the result"}))(t)
				equal(t, "clearing own date resolves alert", overdueAlerts(t, reader)[string(own.ID)].ID, "")
				own = unwrap(svc.RetitleDossier(ctx, deadlineAlice, own.ID, "", domain.GoalFields{DueOn: ptr("2030-03-08")}))(t)
				check(t, svc.Sweep(ctx))
				unwrap(svc.ApplySteer(ctx, deadlineAlice, steer.Request{
					DossierID: own.ID, BaseRev: &own.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
				}))(t)
				finished := unwrap(svc.Dossier(ctx, own.ID))(t)
				equal(t, "finished has no due status", finished.Deadline.Overdue, false)
				equal(t, "finished item alert resolved", overdueAlerts(t, reader)[string(own.ID)].ID, "")

			}
			check(t, svc.Sweep(ctx))
			alerts := overdueAlerts(t, reader)
			alert := alerts[string(kr.ID)]
			equal(t, "key result alert addressee", alert.Addressee, tc.addressee)
			if tc.withItems {
				equal(t, "inheriting item has no alert", alerts[string(inherited.ID)].ID, "")
				if !strings.Contains(alert.Message, "1 open item") {
					t.Fatalf("alert count missing in %q", alert.Message)
				}
				check(t, svc.EditKeyResult(ctx, deadlineAlice, kr.ID, "", domain.GoalFields{DueOn: ptr("2030-03-13"), Reason: "New date"}))
				d := unwrap(svc.Dossier(ctx, inherited.ID))(t)
				equal(t, "date follows result", d.Deadline.DueOn, "2030-03-13")
				equal(t, "changed date status", d.Deadline.Overdue, false)
			}
		})
	}
}

// TestDeadlineKeyResultReachesEveryItemOwner covers an overdue result without a set owner.
func TestDeadlineKeyResultReachesEveryItemOwner(t *testing.T) {
	svc, reader, _ := deadlineLedger(t)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, deadlineAlice, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, deadlineAlice, o.ID, "Result", domain.GoalFields{DueOn: ptr("2030-03-09"), TargetValue: ptr("10")}))(t)
	items := map[domain.ID]domain.ID{}
	for _, id := range []domain.ID{"alice", "bob"} {
		items[id] = unwrap(svc.CreateDossier(ctx, domain.Principal{Kind: domain.PrincipalHuman, ID: id},
			domain.DossierDraft{KRID: kr.ID, Owner: id, Intent: domain.IntentDraft{Goal: "Deliver"}, RepoTargets: []domain.RepoTarget{}}))(t).ID
	}
	check(t, svc.Sweep(ctx))
	check(t, svc.Sweep(ctx))
	alerts := overdueAlerts(t, reader)
	equal(t, "one alert for each owner", len(alerts), 2)
	for _, alert := range alerts {
		if !slices.Equal(alert.DossierIDs, []domain.ID{items[alert.Addressee]}) || !strings.Contains(alert.Message, "2 open items") {
			t.Fatalf("alert = %+v, want the item of its addressee", alert)
		}
	}
	check(t, svc.EditKeyResult(ctx, deadlineAlice, kr.ID, "", domain.GoalFields{Owner: ptr(domain.ID("bob")), Reason: "One owner"}))
	check(t, svc.Sweep(ctx))
	alerts = overdueAlerts(t, reader)
	equal(t, "alerts with a set owner", len(alerts), 1)
	for _, alert := range alerts {
		equal(t, "set owner", alert.Addressee, "bob")
		equal(t, "items of a set owner", len(alert.DossierIDs), 2)
	}
	check(t, svc.EditKeyResult(ctx, deadlineAlice, kr.ID, "", domain.GoalFields{DueOn: ptr("2030-03-13"), Reason: "New date"}))
	equal(t, "alerts after the date moved", len(overdueAlerts(t, reader)), 0)
}

func TestDeadlineValueAuthorityAndAudit(t *testing.T) {
	svc, _, clock := deadlineLedger(t)
	ctx := t.Context()
	o := unwrap(svc.CreateObjective(ctx, deadlineAlice, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, deadlineAlice, o.ID, "Result", domain.GoalFields{Owner: ptr(domain.ID("alice")), TargetValue: ptr("10")}))(t)
	aliceL3 := domain.Principal{Kind: domain.PrincipalL3, ID: "alice"}
	bobL3 := domain.Principal{Kind: domain.PrincipalL3, ID: "bob"}
	if err := svc.EditKeyResult(ctx, bobL3, kr.ID, "", domain.GoalFields{CurrentValue: ptr("4")}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other member's L3 returned %v", err)
	}
	if err := svc.EditKeyResult(ctx, aliceL3, kr.ID, "", domain.GoalFields{TargetValue: ptr("4")}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("L3 target edit returned %v", err)
	}
	check(t, svc.EditKeyResult(ctx, aliceL3, kr.ID, "", domain.GoalFields{CurrentValue: ptr("4"), Reason: "Measured"}))
	rows := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventOKREdited}}))(t)
	equal(t, "one edit", len(rows), 1)
	row := rows[0]
	equal(t, "actor", row.Actor, aliceL3)
	equal(t, "time", row.At.Equal(clock.at), true)
	equal(t, "reason", row.Detail.ReasonCode, "Measured")
	if !slices.ContainsFunc(row.Detail.Changes, func(change domain.FieldChange) bool {
		return change.Field == "current_value" && string(change.Before) == `""` && string(change.After) == `"4"`
	}) {
		t.Fatalf("missing value change: %+v", row.Detail.Changes)
	}
}
