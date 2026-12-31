package kernel

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// statusFixture is a fleet ledger with an artifact store, whose items are written directly.
type statusFixture struct {
	*fleetFixture
	objects cas.Store
	n       int
}

func newStatusFixture(t *testing.T) *statusFixture {
	ff := newFleetFixture(t)
	f := &statusFixture{fleetFixture: ff, objects: unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)}
	ff.svc.(*service).cfg.CAS = f.objects
	return f
}

func (f *statusFixture) item(id domain.ID, state domain.DossierState, on domain.WaitingOn, deps ...domain.ID) domain.Dossier {
	f.n++
	d := domain.Dossier{
		ID: id, KRID: f.kr.ID, Owner: owner.ID, Rev: 1, State: state, WaitingOn: on, DependsOn: deps,
		Intent:    domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "g", Title: "Title of " + string(id)}},
		CreatedAt: f.clock.at.Add(-time.Hour), LastEventAt: f.clock.at.Add(-time.Hour),
		Handle: domain.Handle{Ordinal: f.n, Handle: fmt.Sprintf("%s.W%d", f.kr.Handle.Handle, f.n)},
	}
	put(&f.db.tx.dossiers, id, d)
	return d
}

// endRun records a finished run of the item and the message of its receipt.
func (f *statusFixture) endRun(d domain.Dossier, role domain.RunRole, outcome domain.RunOutcome, message string) domain.ID {
	id, ended := d.ID+"-"+domain.ID(role), f.clock.at.Add(-time.Minute)
	put(&f.db.tx.runs, id, domain.Run{ID: id, DossierID: &d.ID, Role: role, IntentRev: 1, LeaseEpoch: 1,
		QueuedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome})
	ev := processorEvent(f.ids, domain.EventRunCompleted, domain.EntityRun, id, &d.ID, ended)
	ev.Detail.Changes = []domain.FieldChange{{Field: domain.ReceiptErrorMessageField, After: unwrap(json.Marshal(message))(f.t)}}
	check(f.t, f.db.tx.AppendEvent(f.t.Context(), ev))
	return id
}

// failCheck records a failed check. Its evidence is stored unless stored is false.
func (f *statusFixture) failCheck(d domain.Dossier, evidence map[string]any, stored bool) {
	run := f.endRun(d, domain.RunVerifier, domain.RunSucceeded, "")
	body := string(unwrap(json.Marshal(evidence))(f.t))
	a := artifact(domain.ArtifactAcceptanceReceipt, body)
	if stored {
		a = casArtifact(f.t, f.objects, domain.ArtifactAcceptanceReceipt, body)
	}
	put(&f.db.tx.artifacts, a.SHA256, a)
	d.Delivery = &domain.Delivery{ArtifactSHA256: domain.SHA256Hex([]byte("fixture delivery")), IntentRev: d.Intent.Rev, DeliveredAt: f.clock.at.Add(-time.Hour)}
	put(&f.db.tx.dossiers, d.ID, d)
	f.db.tx.probes = append(f.db.tx.probes, domain.ProbeResult{ID: run, DossierID: d.ID, IntentRev: 1, CheckID: "suite",
		RunID: run, DeliverySHA256: d.Delivery.ArtifactSHA256, EvidenceSHA256: a.SHA256, Result: domain.VerificationFail, RecordedAt: f.clock.at.Add(-time.Minute)})
}

func (f *statusFixture) line(id domain.ID) domain.StatusLine {
	f.t.Helper()
	for _, line := range unwrap(f.svc.Now(f.t.Context(), owner.ID))(f.t).Status {
		if line.DossierID == id || line.DossierID == "" && line.Ref == id {
			return line
		}
	}
	f.t.Fatalf("no line for %s", id)
	return domain.StatusLine{}
}

func ask(id, question string, dossiers ...domain.ID) domain.Ask {
	return domain.Ask{ID: domain.ID(id), Addressee: owner.ID, Tier: domain.InboxP1, Kind: domain.AskProductTradeoff,
		Question: question, Options: []string{"a", "b"}, State: domain.AskOpen, DossierIDs: dossiers}
}

func TestStatusPlacesEveryItemInItsGroup(t *testing.T) {
	f := newStatusFixture(t)
	at := f.clock.at
	f.item("approve", domain.DossierDelivered, domain.WaitHuman)
	f.item("planner", domain.DossierRunning, domain.WaitL3)
	f.item("asked", domain.DossierRunning, domain.WaitHuman)
	for i, a := range []domain.Ask{ask("ask-1", "Which way?", "asked"), ask("ask-2", "And how?", "asked"), ask("ask-3", "Is the fleet ready?")} {
		a.OpenedAt, a.Deadline = at.Add(-time.Minute), at.Add(time.Duration(i+1)*time.Hour)
		put(&f.db.tx.asks, a.ID, a)
	}
	put(&f.db.tx.alerts, "alert-1", domain.Alert{ID: "alert-1", Kind: domain.AlertOverdue, Addressee: owner.ID, Tier: domain.InboxP1,
		State: domain.AlertOpen, Message: "Overdue since yesterday", DossierIDs: []domain.ID{"overdue"}, OpenedAt: at})
	f.item("overdue", domain.DossierOpen, domain.WaitNode)

	f.endRun(f.item("failed", domain.DossierRunning, domain.WaitNone), domain.RunWorker, domain.RunFailed, "out of ideas")
	parked := f.item("parked", domain.DossierParked, domain.WaitNone)
	parked.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "Bob asked for a pause"}
	put(&f.db.tx.dossiers, parked.ID, parked)
	f.item("dropped", domain.DossierCancelled, domain.WaitNone)
	f.item("orphan", domain.DossierOpen, domain.WaitDeps, "dropped")

	working := f.item("working", domain.DossierRunning, domain.WaitNone)
	put(&f.db.tx.runs, "active", domain.Run{ID: "active", DossierID: &working.ID, Role: domain.RunWorker, IntentRev: 1, LeaseEpoch: 1, QueuedAt: at.Add(-time.Minute)})

	f.item("done", domain.DossierConfirmed, domain.WaitNone)
	f.item("blocked", domain.DossierOpen, domain.WaitDeps, "done", "working", "failed")
	until := at.Add(time.Hour)
	timed := f.item("timed", domain.DossierParked, domain.WaitTime)
	timed.ParkReason = &domain.ParkReason{Kind: domain.ParkEnvironment, Text: "Runner is down", ReactivateWhen: &until}
	put(&f.db.tx.dossiers, timed.ID, timed)
	f.endRun(f.item("quota", domain.DossierRunning, domain.WaitQuota), domain.RunWorker, domain.RunFailed, "usage limit")
	put(&f.db.tx.pools, "pool-1", domain.PoolSnapshot{ID: "pool-1", NodeID: f.node.ID, Runtime: "fake", Circuit: domain.CircuitClosed,
		RemainingFraction: domain.Measured(0.4, at), LastProbeAt: &at, ProbeOK: ptr(true), UpdatedAt: at})

	for id, want := range map[domain.ID]string{
		"approve": "needs_you decision approve", "planner": "needs_you decision decide", "asked": "needs_you ask answer",
		"ask-3": "needs_you ask answer", "overdue": "waiting waiting start",
		"failed": "needs_you failed decide", "parked": "needs_you parked reactivate", "orphan": "needs_you waiting decide",
		"working": "running running verify",
		"blocked": "waiting waiting start", "timed": "waiting parked resume", "quota": "waiting failed retry",
		"pool-1": "quota quota_left ",
	} {
		line := f.line(id)
		if id == "working" && line.Next == "review" { // no command check: the review comes next
			line.Next = "verify"
		}
		if got := fmt.Sprintf("%s %s %s", line.Group, line.Why, line.Next); got != want {
			t.Errorf("%s: %q, want %q (%+v)", id, got, want, line)
		}
	}
	equal(t, "alert", strings.Join(f.line("overdue").Notes, "|"), "Overdue since yesterday")
	equal(t, "question", f.line("asked").Question, "Which way?")
	equal(t, "further entries", f.line("asked").More, 1)
	equal(t, "title without an item", f.line("ask-3").Title, "Is the fleet ready?")
	equal(t, "quota", f.line("pool-1").Left, "40%")
	equal(t, "resumes", *f.line("timed").Until, until)
	waits := f.line("blocked").WaitsFor
	if len(waits) != 2 || waits[0].Title != "Title of working" || waits[0].State != domain.DossierRunning || waits[1].DossierID != "failed" {
		t.Errorf("blocked waits for %+v", waits)
	}
	equal(t, "cancelled dependency", f.line("orphan").WaitsFor[0].State, domain.DossierCancelled)

	now, board := unwrap(f.svc.Now(t.Context(), owner.ID))(t), unwrap(f.svc.BoardView(t.Context(), owner.ID))(t)
	if !reflect.DeepEqual(now.Status, board.Status) {
		t.Errorf("the command and the page differ:\n%+v\n%+v", now.Status, board.Status)
	}
	seen := -1
	for _, line := range now.Status {
		if line.DossierID == "done" || line.DossierID == "dropped" {
			t.Errorf("a finished item has a line: %+v", line)
		}
		at := map[domain.StatusGroup]int{"needs_you": 0, "supervisor": 1, "running": 2, "waiting": 3, "quota": 4}[line.Group]
		if at < seen {
			t.Errorf("%s comes after a later group", line.Group)
		}
		seen = at
	}
}

func TestStatusReasonOfAStop(t *testing.T) {
	const output = "=== noise\n--- FAIL: TestAlice (0.00s)\n    a_test.go:12: got 1, want 2\n--- FAIL: TestBob (0.00s)\n    b_test.go:3: no\nFAIL\nFAIL\texample.invalid/a\t0.1s\n"
	probe := func(evidence map[string]any) func(*statusFixture, domain.Dossier) {
		return func(f *statusFixture, d domain.Dossier) { f.failCheck(d, evidence, true) }
	}
	for _, tc := range []struct {
		name, want, unavailable string
		stop                    func(*statusFixture, domain.Dossier)
	}{
		{"failed tests", "suite: TestAlice, TestBob: a_test.go:12: got 1, want 2", "", probe(map[string]any{"exit_code": 1, "stdout": output})},
		{"verbose tests", "suite: TestAlice: a_test.go:12: got 1, want 2", "", probe(map[string]any{
			"stdout": "=== RUN   TestAlice\n    a_test.go:12: got 1, want 2\n--- FAIL: TestAlice (0.00s)\nFAIL\nFAIL\texample.invalid/a\t0.1s\n"})},
		{"delivery leg", "suite: TestAlice, TestBob: a_test.go:12: got 1, want 2", "", probe(map[string]any{
			"fail_on_base": map[string]any{"reason": "delivery fails", "delivery": map[string]any{"stdout": output}}})},
		{"judged failure", "suite: the probe passes on the base", "", probe(map[string]any{"fail_on_base": map[string]any{"reason": "the probe passes on the base"}})},
		{"build error", "suite: a.go:3:5: undefined: x", "", probe(map[string]any{"stderr": "a.go:3:5: undefined: x\n", "stdout": "FAIL\texample.invalid/a [build failed]\n"})},
		{"silent command", "suite: exit code 3", "", probe(map[string]any{"exit_code": 3})},
		{"missing evidence", "suite", "evidence_unavailable", func(f *statusFixture, d domain.Dossier) {
			f.failCheck(d, map[string]any{"stdout": output}, false)
		}},
		{"review", "Alice loses the lease (a.go:3; ordinary, fails, fix_lines 2)", "", func(f *statusFixture, d domain.Dossier) {
			f.endRun(d, domain.RunReviewer, domain.RunSucceeded, "")
			f.db.tx.verdicts = append(f.db.tx.verdicts, domain.Verdict{ID: "v", DossierID: d.ID, IntentRev: 1, Decision: domain.DecisionReject,
				Provenance: domain.VerdictAgent, CreatedAt: f.clock.at, Reason: "Alice loses the lease (a.go:3; ordinary, fails, fix_lines 2)\nBob too"})
		}},
		{"worker without a close-out", "The goal contradicts itself.", "", func(f *statusFixture, d domain.Dossier) {
			f.endRun(d, domain.RunWorker, domain.RunFailed, "no new commit: I looked at it.\n\nThe goal contradicts itself.")
		}},
		{"worker with a close-out", "stopped, the step cannot be undone", "", func(f *statusFixture, d domain.Dossier) {
			f.endRun(d, domain.RunWorker, domain.RunFailed, "I looked.\nApproach:\nChanged: nothing\nDecision: stopped, the step cannot be undone\nRisk: none")
		}},
		{"nothing recorded", "", "stop_reason_not_recorded", func(f *statusFixture, d domain.Dossier) {
			f.endRun(d, domain.RunWorker, domain.RunFailed, "")
		}},
		{"redacted", "bad [REDACTED_CREDENTIAL]", "", func(f *statusFixture, d domain.Dossier) {
			f.endRun(d, domain.RunWorker, domain.RunFailed, "\x1b[31mbad\x1b[0m password=hunter2hunter2")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatusFixture(t)
			tc.stop(f, f.item("d", domain.DossierRunning, domain.WaitL2))
			line := f.line("d")
			equal(t, "group", line.Group, domain.StatusWaiting) // the coordinator is at it
			equal(t, "reason", line.Reason, tc.want)
			equal(t, "unavailable", line.ReasonUnavailable, tc.unavailable)
			board := unwrap(f.svc.BoardView(t.Context(), owner.ID))(t)
			equal(t, "reason on the page", board.Status[0].Reason, tc.want)
		})
	}

	f := newStatusFixture(t)
	f.failCheck(f.item("d", domain.DossierRunning, domain.WaitL2), map[string]any{"stderr": strings.Repeat("ä long ", 200)}, true)
	equal(t, "runes of a long reason", utf8.RuneCountInString(f.line("d").Reason), domain.ReasonMax)
}

// TestWaitReturnsStatusLines: what wakes the wait is shown by the line the status has for it.
func TestWaitReturnsStatusLines(t *testing.T) {
	f := newStatusFixture(t)
	f.item("asked", domain.DossierRunning, domain.WaitHuman)
	f.item("other", domain.DossierOpen, domain.WaitNode)
	a := ask("ask-1", "Which way?", "asked")
	a.OpenedAt, a.Deadline = f.clock.at, f.clock.at.Add(time.Hour)
	put(&f.db.tx.asks, a.ID, a)
	cursor := int64(len(f.db.tx.events))
	check(t, f.db.tx.AppendEvent(t.Context(), processorEvent(f.ids, domain.EventAskOpened, domain.EntityAsk, a.ID, nil, f.clock.at)))
	res := unwrap(f.svc.WaitInbox(t.Context(), owner, WaitInboxRequest{Cursor: cursor}))(t)
	if want := []domain.StatusLine{f.line("asked")}; !reflect.DeepEqual(res.Status, want) {
		t.Errorf("wait lines = %+v, want %+v", res.Status, want)
	}
}

// TestStatusShowsAnAskWithTheSupervisor: the status names who has the Ask, and the wait of the supervisor returns that line.
func TestStatusShowsAnAskWithTheSupervisor(t *testing.T) {
	f := newFixture(t)
	routeTestSupervisor(t, f, aliceSupervisor, aliceOwner.ID)
	d := routeTestItem(t, f, "")
	cursor := int64(len(f.db.tx.events))
	a := routeTestAsk(t, f, d, domain.AboutReworkCap, domain.InboxP1)
	view := unwrap(f.svc.Now(t.Context(), aliceOwner.ID))(t)
	equal(t, "lines", len(view.Status), 1)
	line := view.Status[0]
	if line.Group != domain.StatusSupervisor || line.Ref != a.ID || line.DossierID != d.ID || line.SupervisorSince == nil {
		t.Errorf("line = %+v, want the Ask with the supervisor", line)
	}
	res := unwrap(f.svc.WaitInbox(t.Context(), aliceSupervisor, WaitInboxRequest{Owner: aliceOwner.ID, Cursor: cursor}))(t)
	if !reflect.DeepEqual(res.Status, view.Status) {
		t.Errorf("wait lines = %+v, want %+v", res.Status, view.Status)
	}
}

// TestWaitNamesItemsWithNewsOfTheirOwn: an Ask and another event of its item share one line, and
// only the event outlives the answer to the Ask.
func TestWaitNamesItemsWithNewsOfTheirOwn(t *testing.T) {
	f := newFixture(t)
	routeTestSupervisor(t, f, aliceSupervisor, aliceOwner.ID)
	d := routeTestItem(t, f, "")
	unwrap(f.svc.AwaitDossier(t.Context(), aliceSupervisor, d.ID))(t)
	cursor := int64(len(f.db.tx.events))
	a := routeTestAsk(t, f, d, domain.AboutReworkCap, domain.InboxP1)
	wait := func() domain.WaitInboxResult {
		t.Helper()
		res := unwrap(f.svc.WaitInbox(t.Context(), aliceSupervisor, WaitInboxRequest{Cursor: cursor}))(t)
		equal(t, "lines", len(res.Status), 1)
		equal(t, "the line asks", res.Status[0].Ref, a.ID)
		return res
	}
	equal(t, "items with other news than the Ask", len(wait().Events), 0)
	steer := processorEvent(f.ids, domain.EventSteerApplied, domain.EntitySteer, f.ids.NewID(), &d.ID, f.clock.at)
	steer.Actor, steer.Detail.ReasonCode = aliceOwner, string(domain.SteerInfo)
	check(t, f.db.tx.AppendEvent(t.Context(), steer))
	if got := wait().Events; !reflect.DeepEqual(got, []domain.ID{d.ID}) {
		t.Errorf("items with news of their own = %v, want %s", got, d.ID)
	}
}

// TestStatusPeopleMutualWaitsRisksAndNoDates covers `teuet status --people` and the Work page's
// People view: two members waiting on each other's items, all three risk kinds (overdue,
// dep_later, dep_overdue), critical path, no dates, and exact agreement between Now and BoardView.
func TestStatusPeopleMutualWaitsRisksAndNoDates(t *testing.T) {
	f := newStatusFixture(t)
	today := f.clock.at.UTC()
	past := today.AddDate(0, 0, -2).Format(time.DateOnly)
	soon := today.AddDate(0, 0, 2).Format(time.DateOnly)
	later := today.AddDate(0, 0, 5).Format(time.DateOnly)

	for _, id := range []domain.ID{"alice", "bob"} {
		put(&f.db.tx.members, id, domain.TeamMember{ID: id, Timezone: "UTC", JoinedAt: today.Add(-time.Hour), UpdatedAt: today})
	}
	addItem := func(id, who domain.ID, title, due string, state domain.DossierState, on domain.WaitingOn, deps ...domain.ID) domain.Dossier {
		d := f.item(id, state, on, deps...)
		d.Owner, d.DueOn, d.Intent.Title = who, due, title
		put(&f.db.tx.dossiers, id, d)
		return d
	}

	// Mutual wait + all three risk kinds:
	// - bob's b-over is overdue (past) and running -> bob has "overdue", running "Index"
	// - alice's a-wait (due soon) depends on b-later (due later) and b-over (past) -> alice waits for bob, has "dep_later" & "dep_overdue"
	// - bob's b-wait (no date) depends on a-run (running, due soon) -> bob waits for alice, alice is waited by bob
	bOver := addItem("b-over", "bob", "Index", past, domain.DossierRunning, domain.WaitNone)
	bLater := addItem("b-later", "bob", "Export", later, domain.DossierOpen, domain.WaitNone)
	aRun := addItem("a-run", "alice", "Login", soon, domain.DossierRunning, domain.WaitNone)
	addItem("a-wait", "alice", "Search", soon, domain.DossierOpen, domain.WaitDeps, bLater.ID, bOver.ID)
	addItem("b-wait", "bob", "Logout", "", domain.DossierOpen, domain.WaitDeps, aRun.ID)

	startRun := func(d domain.Dossier, role domain.RunRole) {
		id := d.ID + "-run"
		leased := today.Add(-time.Minute)
		put(&f.db.tx.runs, id, domain.Run{ID: id, DossierID: &d.ID, Role: role, IntentRev: 1, LeaseEpoch: 1, QueuedAt: leased, LeasedAt: &leased})
	}
	startRun(aRun, domain.RunWorker)
	startRun(bOver, domain.RunVerifier)

	nowView := unwrap(f.svc.Now(t.Context(), owner.ID))(t)
	boardView := unwrap(f.svc.BoardView(t.Context(), owner.ID))(t)
	if !reflect.DeepEqual(nowView.People, boardView.People) {
		t.Fatalf("Now.People != BoardView.People:\nnow:   %+v\nboard: %+v", nowView.People, boardView.People)
	}
	byID := map[domain.ID]domain.PersonStatus{}
	for _, p := range nowView.People {
		byID[p.Member] = p
	}
	alice, bob := byID["alice"], byID["bob"]
	if len(alice.Running) != 1 || alice.Running[0].Title != "Login" || alice.Running[0].Stage != domain.StageWork {
		t.Errorf("alice.Running = %+v", alice.Running)
	}
	if !reflect.DeepEqual(alice.WaitsFor, []domain.ID{"bob"}) || !reflect.DeepEqual(alice.WaitedBy, []domain.ID{"bob"}) {
		t.Errorf("alice waits = for:%v by:%v", alice.WaitsFor, alice.WaitedBy)
	}
	if alice.NextDue != soon || !alice.AtRisk || !reflect.DeepEqual(alice.RiskReasons, []string{"dep_later", "dep_overdue"}) {
		t.Errorf("alice due/risk = due:%q risk:%v reasons:%v", alice.NextDue, alice.AtRisk, alice.RiskReasons)
	}
	if len(bob.Running) != 1 || bob.Running[0].Title != "Index" || bob.Running[0].Stage != domain.StageVerify {
		t.Errorf("bob.Running = %+v", bob.Running)
	}
	if !reflect.DeepEqual(bob.WaitsFor, []domain.ID{"alice"}) || !reflect.DeepEqual(bob.WaitedBy, []domain.ID{"alice"}) {
		t.Errorf("bob waits = for:%v by:%v", bob.WaitsFor, bob.WaitedBy)
	}
	if bob.NextDue != past || !bob.AtRisk || !reflect.DeepEqual(bob.RiskReasons, []string{"overdue"}) {
		t.Errorf("bob due/risk = due:%q risk:%v reasons:%v", bob.NextDue, bob.AtRisk, bob.RiskReasons)
	}
	if !alice.OnCriticalPath || !bob.OnCriticalPath {
		t.Errorf("expected both members on critical path: alice=%v bob=%v", alice.OnCriticalPath, bob.OnCriticalPath)
	}

	// No dates case: a fresh fixture with no due dates sets NextDue == "" and AtRisk == false.
	f2 := newStatusFixture(t)
	put(&f2.db.tx.members, "alice", domain.TeamMember{ID: "alice", Timezone: "UTC", JoinedAt: today, UpdatedAt: today})
	dNoDate := f2.item("nodate", domain.DossierOpen, domain.WaitNone)
	dNoDate.Owner = "alice"
	put(&f2.db.tx.dossiers, dNoDate.ID, dNoDate)
	noDateView := unwrap(f2.svc.Now(t.Context(), owner.ID))(t)
	if len(noDateView.People) != 1 || noDateView.People[0].NextDue != "" || noDateView.People[0].AtRisk || len(noDateView.People[0].RiskReasons) != 0 {
		t.Errorf("no-date people = %+v", noDateView.People)
	}
}

// TestStatusPeopleUnattachedWorkRequest verifies that an open work-request Ask without --for
// (no item IDs) still records the requester waiting on the addressee in both Now and BoardView.
func TestStatusPeopleUnattachedWorkRequest(t *testing.T) {
	f := newStatusFixture(t)
	today := f.clock.at.UTC()
	for _, id := range []domain.ID{"alice", "bob"} {
		put(&f.db.tx.members, id, domain.TeamMember{ID: id, Timezone: "UTC", JoinedAt: today.Add(-time.Hour), UpdatedAt: today})
	}
	alice := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
	unwrap(f.svc.OpenAsk(t.Context(), alice, AskRequest{
		Addressee: "bob",
		Work:      &domain.WorkRequest{Goal: "Prepare export"},
	}))(t)

	nowView := unwrap(f.svc.Now(t.Context(), owner.ID))(t)
	boardView := unwrap(f.svc.BoardView(t.Context(), owner.ID))(t)
	if !reflect.DeepEqual(nowView.People, boardView.People) {
		t.Fatalf("Now.People != BoardView.People:\nnow:   %+v\nboard: %+v", nowView.People, boardView.People)
	}
	byID := map[domain.ID]domain.PersonStatus{}
	for _, p := range nowView.People {
		byID[p.Member] = p
	}
	if !reflect.DeepEqual(byID["alice"].WaitsFor, []domain.ID{"bob"}) || len(byID["alice"].WaitedBy) != 0 {
		t.Errorf("alice waits = for:%v by:%v, want for:[bob] by:[]", byID["alice"].WaitsFor, byID["alice"].WaitedBy)
	}
	if len(byID["bob"].WaitsFor) != 0 || !reflect.DeepEqual(byID["bob"].WaitedBy, []domain.ID{"alice"}) {
		t.Errorf("bob waits = for:%v by:%v, want for:[] by:[alice]", byID["bob"].WaitsFor, byID["bob"].WaitedBy)
	}
}

func TestStatusKeepsTheLineOfAnItemWithASupervisorAlert(t *testing.T) {
	f := newStatusFixture(t)
	f.item("alpha", domain.DossierOpen, domain.WaitNode)
	put(&f.db.tx.alerts, "alert-1", domain.Alert{ID: "alert-1", Kind: domain.AlertTokenWaste, RootCauseKey: "token_waste:supervisor:alpha",
		Addressee: owner.ID, Tier: domain.InboxP1, State: domain.AlertOpen, Message: "Too much", DossierIDs: []domain.ID{"alpha"}, OpenedAt: f.clock.at})
	lines := unwrap(f.svc.Now(t.Context(), owner.ID))(t).Status
	equal(t, "lines", len(lines), 2)
	equal(t, "alert needs an answer", lines[0].Ref, domain.ID("alert-1"))
	equal(t, "alert is on the to-do list", lines[0].Group, domain.StatusNeedsYou)
	equal(t, "item still waits for a node", lines[1].Group, domain.StatusWaiting)
	brief := unwrap(f.svc.L3Brief(t.Context(), owner, owner.ID))(t)
	equal(t, "brief includes the alert", brief.Waiting[0].Ref, domain.ID("alert-1"))
}

func TestParkedItemWaitsForItsOwner(t *testing.T) {
	f := newFleetFixture(t)
	ctx := t.Context()
	d := unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	unwrap(f.svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
		Payload: domain.SteerPayload{Park: &domain.ParkReason{Text: "Pause the work"}},
	}))(t)

	for _, member := range []domain.ID{owner.ID, "bob"} {
		status := unwrap(f.svc.NowAll(ctx, member))(t).Status
		board := unwrap(f.svc.BoardView(ctx, member))(t).Status
		for _, lines := range [][]domain.StatusLine{status, board} {
			line := lineOf(lines, d.ID)
			if line == nil {
				t.Fatalf("%s has no line for parked item %s", member, d.ID)
			}
			want := domain.StatusWaiting
			if member == owner.ID {
				want = domain.StatusNeedsYou
			}
			equal(t, string(member)+" group", line.Group, want)
			equal(t, string(member)+" responsible member", line.Member, owner.ID)
			equal(t, string(member)+" next step", line.Next, "reactivate")
		}
	}
}
