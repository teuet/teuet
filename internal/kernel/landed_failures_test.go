package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var bobMember = domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}

func (ff *fleetFixture) landedFailuresFor(t *testing.T, self domain.ID, branch string) (text string) {
	t.Helper()
	runCmd(t, ff, func(c command) (err error) {
		text, err = c.landedFailures(self, map[domain.ID]string{"repo-1": branch})
		return err
	})
	return text
}

func TestLandedFailuresNameOnlyWhatIsUnresolved(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	bobs := unwrap(ff.svc.CreateDossier(t.Context(), bobMember, domain.DossierDraft{
		KRID: ff.kr.ID, Owner: bobMember.ID, RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}},
		Intent: domain.IntentDraft{Goal: "Build on the branch"},
	}))(t)
	reopen := func(reason string) {
		t.Helper()
		unwrap(ff.svc.ReopenDossier(t.Context(), owner, ReopenRequest{DossierID: d.ID, Reason: reason, Evidence: []string{"file.go:5"}}))(t)
	}
	const main = "refs/heads/main"
	equal(t, "nothing failed", ff.landedFailuresFor(t, bobs.ID, main), "")

	reopen("The total is off by one")
	got := ff.landedFailuresFor(t, bobs.ID, main)
	for _, want := range []string{d.Handle.Handle, "commit aaaaaaaaaaaa on main", "The total is off by one", "its repair"} {
		if !strings.Contains(got, want) {
			t.Errorf("note lacks %q:\n%s", want, got)
		}
	}
	equal(t, "another branch", ff.landedFailuresFor(t, bobs.ID, "refs/heads/release"), "")
	equal(t, "the item itself", ff.landedFailuresFor(t, d.ID, main), "")

	unwrap(ff.svc.CloseAsRight(t.Context(), owner, CloseAsRightRequest{DossierID: d.ID, Reason: "it was right", Evidence: []string{"run:r-1"}}))(t)
	equal(t, "closed as right", ff.landedFailuresFor(t, bobs.ID, main), "")

	reopen(strings.Repeat("long ", 100))
	if got := ff.landedFailuresFor(t, bobs.ID, main); len(got) > 500 || strings.Contains(got, "off by one") {
		t.Errorf("note is long or names an old reason:\n%s", got)
	}
	repair := domain.SHA256Hex([]byte("repair"))
	put(&ff.db.tx.sideEffects, repair, domain.SideEffect{OpID: repair, DossierID: d.ID, Action: domain.ActionMerge, IntentRev: d.Intent.Rev + 2,
		Target: main, State: domain.SideEffectCommitted, ResultRef: strings.Repeat("b", 40), UpdatedAt: ff.clock.at})
	check(t, ff.db.Update(t.Context(), func(tx store.Tx) error {
		return tx.AppendEvent(t.Context(), domain.AuditRow{EventID: "repair-landed", At: ff.clock.at, Actor: l0, Kind: domain.EventSideEffectCommitted,
			EntityKind: domain.EntitySideEffect, EntityID: domain.ID(repair), DossierID: &d.ID})
	}))
	equal(t, "repair landed", ff.landedFailuresFor(t, bobs.ID, main), "")
}

// A dependent closes before its supervisor looks, which settles the alert. The summary still says
// what happened below it.
func TestSummaryNamesTheChangeBelowAClosedItem(t *testing.T) {
	for _, l2 := range []bool{true, false} {
		ff, up, _ := confirmPostMergeItem(t)
		dep := unwrap(ff.svc.CreateDossier(t.Context(), bobMember, domain.DossierDraft{
			KRID: ff.kr.ID, Owner: bobMember.ID, DependsOn: []domain.ID{up.ID}, Intent: domain.IntentDraft{Goal: "Read the totals"},
		}))(t)
		if !l2 {
			check(t, ff.svc.SwitchL2(t.Context(), bobMember, dep.ID, false, domain.Setting{Reason: "off"}))
		}
		ff.fixture.ids = ff.ids
		cursor := waitCursor(t, ff.fixture)
		unwrap(ff.svc.ReopenDossier(t.Context(), owner, ReopenRequest{DossierID: up.ID, Reason: "wrong total", Evidence: []string{"file.go:5"}}))(t)
		closeAsSystem(t, ff.fixture, ff.dossier(dep.ID))
		unwrap(ff.svc.CloseAsRight(t.Context(), owner, CloseAsRightRequest{DossierID: up.ID, Reason: "it was right", Evidence: []string{"run:r-1"}}))(t)
		for _, a := range unwrap(ff.db.tx.Alerts(t.Context(), nil))(t) {
			if a.Kind == domain.AlertUpstreamChanged {
				equal(t, "alert", a.State, domain.AlertResolved)
			}
		}
		res := unwrap(ff.svc.WaitInbox(t.Context(), bobMember, WaitInboxRequest{Cursor: cursor}))(t)
		if !slices.ContainsFunc(res.Summary, func(line string) bool {
			return strings.Contains(line, dep.DisplayTitle()) && strings.Contains(line, string(up.ID)+"): reopened")
		}) {
			t.Errorf("L2 %t: summary = %q, want the reopened item below", l2, res.Summary)
		}
	}
}

func TestCombinedFailureTellsEachOwnerOnce(t *testing.T) {
	ff := newFleetFixture(t)
	branch := domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/main"}
	ff.db.tx.repositories = []domain.Repository{{ID: branch.RepoID}}
	items := map[domain.ID][]domain.ID{}
	var head string
	for i, member := range []domain.Principal{owner, bobMember, bobMember} {
		draft := ff.draft()
		draft.Owner, draft.RepoTargets = member.ID, []domain.RepoTarget{{RepoID: branch.RepoID}}
		d := unwrap(ff.svc.CreateDossier(t.Context(), member, draft))(t)
		d.State, d.ConfirmBasis = domain.DossierConfirmed, new(domain.ConfirmHuman)
		put(&ff.db.tx.dossiers, d.ID, d)
		items[member.ID] = append(items[member.ID], d.ID)
		op := domain.SHA256Hex([]byte{byte(i)})
		head = strings.Repeat(string(rune('a'+i)), 40)
		put(&ff.db.tx.sideEffects, op, domain.SideEffect{OpID: op, DossierID: d.ID, Action: domain.ActionMerge, IntentRev: 1,
			Target: branch.Branch, State: domain.SideEffectCommitted, ResultRef: head, UpdatedAt: ff.clock.at})
	}
	report := func(id domain.ID, result domain.VerificationResult, trace *BatchFailure) {
		t.Helper()
		run := (domain.Run{ID: id, Role: domain.RunVerifier, TriggerKind: domain.BatchSuiteKind(branch), QueuedAt: ff.clock.at}).Classified()
		runCmd(t, ff, func(c command) error {
			_, err := c.batchSuiteResult(run, RunReceipt{Outcome: domain.RunSucceeded, Probes: []ProbeEvidence{{
				CheckID: "full-suite", Result: result, TestedCommit: head, BatchFailure: trace}}}, &receiptEvidence{})
			return err
		})
	}
	open := func() map[domain.ID][]domain.Alert {
		state, told := domain.AlertOpen, map[domain.ID][]domain.Alert{}
		for _, a := range unwrap(ff.db.tx.Alerts(t.Context(), &state))(t) {
			if a.Kind == domain.AlertNotice {
				told[a.Addressee] = append(told[a.Addressee], a)
			}
		}
		return told
	}
	report("red", domain.VerificationFail, &BatchFailure{Reason: BatchNoGreen})
	for member, ids := range items {
		told := open()[member]
		equal(t, "notices of "+string(member), len(told), 1)
		if !slices.Equal(told[0].DossierIDs, domain.OrderedIDs(ids)) {
			t.Errorf("notice of %s is linked to %v, want %v", member, told[0].DossierIDs, ids)
		}
		for _, want := range []string{head[:12], "full-suite: no merge identified because " + BatchNoGreen} {
			if !strings.Contains(told[0].Message, want) {
				t.Errorf("notice lacks %q: %s", want, told[0].Message)
			}
		}
	}
	// A notice offers nothing to choose, so it is no decision while the branch is red either.
	for _, told := range open() {
		equal(t, "decisions while red", len(decisions(t, ff.fixture, told[0].ID)), 0)
	}
	report("green", domain.VerificationPass, nil)
	equal(t, "notices after a green suite", len(open()), 0)
}
