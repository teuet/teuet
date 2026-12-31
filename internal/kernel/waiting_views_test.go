package kernel

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// TestEveryViewSaysTheSameWaits puts one of each kind into a ledger and compares what waits for a
// person, their supervisor and another member in every view: the same lines, word for word.
func TestEveryViewSaysTheSameWaits(t *testing.T) {
	f := newStatusFixture(t)
	svc := f.svc.(*service)
	ctx, at := t.Context(), f.clock.at
	alice, bob := aliceOwner, domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: alice.ID, Kind: domain.PrincipalL3}
	bobL3 := domain.Principal{ID: bob.ID, Kind: domain.PrincipalL3}
	routeTestSupervisor(t, f.fixture, aliceL3, alice.ID)
	routeTestSupervisor(t, f.fixture, bobL3, bob.ID)
	cursor := waitCursor(t, f.fixture)
	kr := unwrap(f.svc.CreateKeyResult(ctx, alice, f.kr.ObjectiveID, "All landed"))(t)
	kr.Owner = alice.ID
	put(&f.db.tx.krs, kr.ID, kr)
	item := func(id, who domain.ID, state domain.DossierState, on domain.WaitingOn, deps ...domain.ID) domain.Dossier {
		d := f.item(id, state, on, deps...)
		d.Owner = who
		put(&f.db.tx.dossiers, id, d)
		return d
	}
	open := func(a domain.Ask, who domain.ID) domain.Ask {
		return unwrap(f.svc.OpenAsk(ctx, alice, AskRequest{
			Kind: a.Kind, Addressee: who, DossierIDs: a.DossierIDs, Question: a.Question, Options: a.Options,
		}))(t)
	}
	alert := func(cause string, who domain.ID, items ...domain.ID) domain.ID {
		observed, _, err := audit.ObserveAlert(ctx, &f.db.tx, f.ids, l0, domain.Alert{
			Kind: domain.AlertOverdue, RootCauseKey: cause, Addressee: who, Tier: domain.InboxP1,
			Message: "Overdue", DossierIDs: items,
		}, at)
		check(t, err)
		return observed.ID
	}

	item("approve", alice.ID, domain.DossierDelivered, domain.WaitHuman)
	conflict := item("conflict", alice.ID, domain.DossierRunning, domain.WaitNone)
	unwrap(write(ctx, svc, l0, func(c command) (domain.Dossier, error) {
		tip := strings.Repeat("c", 40)
		if err := c.recordRule(conflict.ID, ruleEvent{cause: domain.WakeMergeConflict, subject: f.ids.NewID()}, ruleReplayed, domain.ID(tip)); err != nil {
			return conflict, err
		}
		return c.reworkMergeConflict(conflict, domain.SideEffect{RunID: "merge", ResultRef: tip, Reason: merge.ReasonRebaseConflict}, []string{"release.txt"}, publicationRework{})
	}))(t)
	item("granted", alice.ID, domain.DossierDelivered, domain.WaitHuman)
	granted := f.db.tx.dossiers["granted"]
	granted.RepoTargets = []domain.RepoTarget{{RepoID: "repo-granted"}}
	put(&f.db.tx.dossiers, granted.ID, granted)
	unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{GranteeID: alice.ID, Scope: "acceptance", Repos: []domain.ID{"repo-granted"}}))(t)
	refused := item("refused", alice.ID, domain.DossierRunning, domain.WaitNone)
	f.system(func(c command) error { return c.holdForRefusal(refused, domain.RunWorker) })
	item("escalated", alice.ID, domain.DossierRunning, domain.WaitL3)
	f.endRun(item("failed", alice.ID, domain.DossierRunning, domain.WaitNone), domain.RunWorker, domain.RunFailed, "out of ideas")
	item("dropped", alice.ID, domain.DossierCancelled, domain.WaitNone)
	item("orphan", alice.ID, domain.DossierOpen, domain.WaitDeps, "dropped")
	item("audited", alice.ID, domain.DossierRunning, domain.WaitNone)
	findings := unwrap(audit.New(f.ids).SubmitFindings(ctx, &f.db.tx,
		domain.Run{ID: "auditor", Role: domain.RunAuditor, PolicyPackVer: "policy-v1"},
		[]audit.FindingDraft{{DossierID: "audited", Category: domain.AuditOverBuilding, Severity: domain.SeverityP0,
			EvidenceRefs: []string{"evidence"}, RecommendedAction: "Trim it."}}, at))(t)
	equal(t, "findings written", len(findings), 1)
	item("late", alice.ID, domain.DossierOpen, domain.WaitNode)
	alert("alert-item", alice.ID, "late")
	alone := alert("alert-alone", alice.ID)
	sharedAlert := alert("alert-shared", "operator")
	item("risky", alice.ID, domain.DossierRunning, domain.WaitNone)
	alert("alert-risky", alice.ID, "risky")
	risky := ask("", "Delete it?", "risky")
	risky.Kind = domain.AskIrreversibleRisk
	risky = open(risky, alice.ID)
	item("shared", alice.ID, domain.DossierRunning, domain.WaitHuman)
	open(ask("ask-bob", "Bob, which way?", "shared"), bob.ID)
	item("bobs", bob.ID, domain.DossierDelivered, domain.WaitHuman)
	idle := unwrap(f.svc.CreateKeyResult(ctx, alice, f.kr.ObjectiveID, "All landed early"))(t)
	idle.Owner, idle.DueOn = alice.ID, at.AddDate(0, 0, 1).Format(time.DateOnly)
	put(&f.db.tx.krs, idle.ID, idle)
	early := item("early", alice.ID, domain.DossierConfirmed, domain.WaitNone)
	early.KRID = idle.ID
	put(&f.db.tx.dossiers, early.ID, early)
	landed := item("landed", alice.ID, domain.DossierConfirmed, domain.WaitNone)
	landed.KRID = kr.ID
	put(&f.db.tx.dossiers, landed.ID, landed)

	for _, tc := range []struct {
		person, supervisor domain.Principal
		want               map[domain.ID]string
	}{
		{alice, aliceL3, map[domain.ID]string{
			"approve": "person decision approve", "granted": "L3 decision approve", "refused": "person ask answer", "conflict": "L3 ask answer", "escalated": "L3 decision decide",
			"failed": "L3 failed decide", "orphan": "L3 waiting decide", "audited": "L3 finding acknowledge",
			"risky": "person ask answer", kr.ID: "L3 kr_landed close",
		}},
		{bob, bobL3, map[domain.ID]string{
			"shared": "person ask answer", "bobs": "person decision approve",
		}},
	} {
		t.Run(string(tc.person.ID), func(t *testing.T) {
			member := tc.person.ID
			attention := unwrap(f.svc.AttentionView(ctx, tc.supervisor, member))(t)
			personAttention := unwrap(f.svc.AttentionView(ctx, tc.person, ""))(t)
			if !reflect.DeepEqual(attention, personAttention) {
				t.Fatalf("person attention = %+v, supervisor attention = %+v", personAttention, attention)
			}
			got := map[domain.ID]string{}
			for who, lines := range map[string][]domain.StatusLine{"person": attention.Owner, "L3": attention.L3} {
				for _, l := range lines {
					got[l.Key()] = fmt.Sprintf("%s %s %s", who, l.Why, l.Next)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("waits = %v\nwant %v", got, tc.want)
			}

			status := unwrap(f.svc.NowAll(ctx, member))(t).Status
			board := unwrap(f.svc.BoardView(ctx, member))(t)
			if !reflect.DeepEqual(status, board.Status) {
				t.Errorf("status = %+v\nboard = %+v", status, board.Status)
			}
			wantFor := map[domain.ID]domain.ID{"shared": bob.ID, "approve": alice.ID, "bobs": bob.ID}
			for _, lane := range board.Lanes {
				for _, kr := range lane.KeyResults {
					for _, row := range kr.Rows {
						if who, ok := wantFor[row.DossierID]; ok {
							equal(t, string(row.DossierID)+" waits for", row.Headline.WaitingFor, who)
							delete(wantFor, row.DossierID)
						}
					}
				}
			}
			equal(t, "missing rows", len(wantFor), 0)
			waiting := waitsForMember(slices.Clone(status), member)
			for _, l := range status {
				if (l.Group == domain.StatusNeedsYou || l.Group == domain.StatusSupervisor) && !l.WaitsForMember(member) {
					t.Errorf("%s stands under %s for %s", l.Key(), l.Group, member)
				}
			}
			if member == alice.ID {
				l := lineOf(status, idle.ID)
				if l != nil {
					t.Errorf("goal without work before its due date = %+v", l)
				}
			}
			for _, lane := range board.Lanes {
				for _, kr := range lane.KeyResults {
					for _, row := range kr.Rows {
						if l := lineOf(status, row.DossierID); l != nil && row.NeedsHuman {
							equal(t, "cell of "+string(row.DossierID), row.Headline.WithSupervisor, l.Group == domain.StatusSupervisor)
						}
					}
				}
			}
			byKey := map[domain.ID]domain.StatusLine{}
			for _, l := range waiting {
				byKey[l.Key()] = l
			}
			same := func(view string, lines []domain.StatusLine, n int) {
				t.Helper()
				equal(t, view+" count", n, len(waiting))
				for _, l := range lines {
					if !reflect.DeepEqual(l, byKey[l.Key()]) {
						t.Errorf("%s has %+v\nstatus has %+v", view, l, byKey[l.Key()])
					}
				}
			}
			if l, ok := byKey["risky"]; member == alice.ID && (!ok || l.Ask == nil || l.Ref != risky.ID || len(l.Notes) != 1) {
				t.Errorf("risky = %+v, want its question and one note", l)
			}
			same("attention", append(attention.Owner, attention.L3...), len(got))
			brief := unwrap(f.svc.L3Brief(ctx, tc.supervisor, member))(t)
			same("brief", brief.Waiting, brief.Totals.Waiting.Total)

			wake := unwrap(f.svc.WaitInbox(ctx, tc.supervisor, WaitInboxRequest{Cursor: cursor}))(t)
			same("wake", wake.Open, len(wake.Open))
			if member == alice.ID {
				line := lineOf(wake.Status, conflict.ID)
				if line == nil || line.Ask == nil || line.SupervisorSince == nil || !strings.Contains(line.Question, "release.txt") {
					t.Fatalf("conflict did not wake the supervisor with its question: %+v", line)
				}
			}
			for _, l := range wake.Status {
				if shown := lineOf(status, l.Key()); shown == nil || !reflect.DeepEqual(l, *shown) {
					t.Errorf("woke for %+v\nstatus has %+v", l, shown)
				}
			}
			// An alert without an item offers nothing to choose: it waits, and still wakes.
			notices := []domain.ID{sharedAlert}
			if member == alice.ID {
				notices = append(notices, alone)
			}
			for _, id := range notices {
				if l := lineOf(wake.Status, id); l == nil || l.Group != domain.StatusWaiting {
					t.Errorf("alert %s = %+v, want it to wake as a waiting line", id, l)
				}
			}
			for _, l := range waiting {
				if (l.Why == "ask" || l.Why == "finding") && lineOf(wake.Status, l.Key()) == nil {
					t.Errorf("%s woke nobody", l.Key())
				}
			}
		})
	}

	// Once her supervisor is gone, everything is the person's.
	f.clock.at = f.clock.at.Add(audit.L3AbsentAfter)
	attention := unwrap(f.svc.AttentionView(ctx, alice, ""))(t)
	equal(t, "with an absent supervisor", len(attention.L3), 0)
	for _, l := range attention.Owner {
		equal(t, string(l.Key())+" group", l.Group, domain.StatusNeedsYou)
	}
	equal(t, "nothing lost", len(attention.Owner), 10)

	// Alice sees whom her item waits for, and Bob's question does not stand with hers.
	for _, l := range unwrap(f.svc.Now(ctx, alice.ID))(t).Status {
		if l.DossierID == "shared" && (l.Group != domain.StatusWaiting || l.Member != bob.ID) {
			t.Errorf("shared = %+v, want it to wait for bob", l)
		}
	}
}

func lineOf(lines []domain.StatusLine, key domain.ID) *domain.StatusLine {
	for i := range lines {
		if lines[i].Key() == key {
			return &lines[i]
		}
	}
	return nil
}
