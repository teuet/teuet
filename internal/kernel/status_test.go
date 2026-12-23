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
		StartedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome})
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
	f.db.tx.probes = append(f.db.tx.probes, domain.ProbeResult{ID: run, DossierID: d.ID, IntentRev: 1, CheckID: "suite",
		RunID: run, EvidenceSHA256: a.SHA256, Result: domain.VerificationFail, RecordedAt: f.clock.at.Add(-time.Minute)})
}

func (f *statusFixture) line(id domain.ID) domain.StatusLine {
	f.t.Helper()
	for _, line := range unwrap(f.svc.Now(f.t.Context()))(f.t).Status {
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
	put(&f.db.tx.runs, "active", domain.Run{ID: "active", DossierID: &working.ID, Role: domain.RunWorker, IntentRev: 1, LeaseEpoch: 1, StartedAt: at.Add(-time.Minute)})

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
		"ask-3": "needs_you ask answer", "overdue": "needs_you alert look",
		"failed": "stopped failed decide", "parked": "stopped parked reactivate", "orphan": "stopped waiting decide",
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

	now, board := unwrap(f.svc.Now(t.Context()))(t), unwrap(f.svc.BoardView(t.Context()))(t)
	if !reflect.DeepEqual(now.Status, board.Status) {
		t.Errorf("the command and the page differ:\n%+v\n%+v", now.Status, board.Status)
	}
	seen := -1
	for _, line := range now.Status {
		if line.DossierID == "done" || line.DossierID == "dropped" {
			t.Errorf("a finished item has a line: %+v", line)
		}
		at := map[domain.StatusGroup]int{"needs_you": 0, "stopped": 1, "running": 2, "waiting": 3, "quota": 4}[line.Group]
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
		{"review", "P1: Alice loses the lease", "", func(f *statusFixture, d domain.Dossier) {
			f.endRun(d, domain.RunReviewer, domain.RunSucceeded, "")
			f.db.tx.verdicts = append(f.db.tx.verdicts, domain.Verdict{ID: "v", DossierID: d.ID, IntentRev: 1, Decision: domain.DecisionReject,
				Provenance: domain.VerdictAgent, CreatedAt: f.clock.at, Reason: "I read the change.\n\n## **P1: Alice loses the lease**\nDetails.\n- P1: another"})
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
			equal(t, "group", line.Group, domain.StatusStopped)
			equal(t, "reason", line.Reason, tc.want)
			equal(t, "unavailable", line.ReasonUnavailable, tc.unavailable)
			board := unwrap(f.svc.BoardView(t.Context()))(t)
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

// TestStatusShowsAnAskWithTheSupervisor: the owner's inbox leaves the Ask out, the status keeps
// its line, and the wait of the supervisor returns that line.
func TestStatusShowsAnAskWithTheSupervisor(t *testing.T) {
	f := newFixture(t)
	routeTestSupervisor(t, f, aliceL3, aliceOwner.ID)
	d := routeTestItem(t, f, "")
	cursor := int64(len(f.db.tx.events))
	a := routeTestAsk(t, f, d, domain.ReworkCapAskPrefix, domain.InboxP1)
	view := unwrap(f.svc.Now(t.Context()))(t)
	equal(t, "Asks with the supervisor", len(view.SupervisorAsks), 1)
	equal(t, "groups in the owner's inbox", len(*view.Inbox.Value), 0)
	equal(t, "lines", len(view.Status), 1)
	line := view.Status[0]
	if line.Group != domain.StatusNeedsYou || line.Ref != a.ID || line.DossierID != d.ID || line.SupervisorSince == nil {
		t.Errorf("line = %+v, want the Ask with the supervisor", line)
	}
	res := unwrap(f.svc.WaitInbox(t.Context(), aliceL3, WaitInboxRequest{Owner: aliceOwner.ID, Cursor: cursor}))(t)
	if !reflect.DeepEqual(res.Status, view.Status) {
		t.Errorf("wait lines = %+v, want %+v", res.Status, view.Status)
	}
}
