package kernel

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (f sampleFixture) recheck(rate string) {
	f.t.Helper()
	check(f.t, f.svc.EditKeyResult(f.t.Context(), owner, f.kr, "", domain.GoalFields{Recheck: &rate}))
}

// closes delivers id (again) with one repository and confirms it the way an acceptance does.
func (f sampleFixture) closes(id domain.ID) domain.Dossier {
	f.t.Helper()
	f.clock.at = f.clock.at.Add(time.Second)
	f.pool("pool-strong", "alice", 10)
	f.pool("bob-pool", "bob", 10)
	var d domain.Dossier
	f.write(func(c command) {
		var err error
		if d, err = c.tx.Dossier(c.ctx, id); errors.Is(err, store.ErrNotFound) {
			d = domain.Dossier{ID: id, KRID: f.kr, Owner: owner.ID, Rev: 1, State: domain.DossierRunning, WaitingOn: domain.WaitNone,
				CreatedAt: c.at, LastEventAt: c.at, CreatedBy: owner, RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}},
				Intent: domain.Intent{Rev: 1, SHA256: domain.SHA256Hex([]byte(id)), IntentDraft: domain.IntentDraft{Goal: "Preserve alice's input"}}}
			ev := c.event(domain.EventDossierCreated, domain.EntityDossier, id, &id)
			ev.DossierRev = &d.Rev
			check(f.t, c.tx.InsertDossier(c.ctx, d, ev))
		} else {
			check(f.t, err)
		}
		d = f.delivery(c, d, fmt.Sprintf("%s round %d", id, d.Intent.Rev), "pool-strong", "", string(id), false)
		check(f.t, c.revokeRuns(id, "test delivered"))
		next := d
		next.State, next.ConfirmedAt, next.ConfirmBasis = domain.DossierConfirmed, &c.at, ptr(domain.ConfirmHuman)
		d = unwrap(c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "acceptance"}))(f.t)
	})
	return d
}

// judges leases the queued check of d and records its result.
func (f sampleFixture) judges(d domain.Dossier, decision domain.Decision, reason string) {
	f.t.Helper()
	f.clock.at = f.clock.at.Add(time.Second)
	f.sweep()
	pull := f.pull()
	if pull.Run == nil || pull.Run.Kind != domain.KindSample || *pull.Run.DossierID != d.ID {
		f.t.Fatalf("no check of %s leased: %+v", d.ID, pull.Run)
	}
	req := dispositionReceipt(f.t, *pull.Run, d.Delivery.ArtifactSHA256, decision)
	req.Review.Reason = reason
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, reason+string(d.ID))}
	unwrap(f.svc.RecordReceipt(f.t.Context(), f.node, req))(f.t)
}

func (f sampleFixture) checks() domain.ClosedChecks {
	f.t.Helper()
	brief := unwrap(f.svc.L3Brief(f.t.Context(), owner, owner.ID))(f.t).Objectives[0].KeyResults[0]
	goals := unwrap(f.svc.GoalsView(f.t.Context()))(f.t).Objectives[0].KeyResults[0]
	equal(f.t, "brief and goals agree", brief.Checks, goals.Checks)
	n := goals.Checks
	equal(f.t, "the parts add up to closed", n.Right+n.Wrong+n.NotYet+n.Impossible, goals.ConfirmedCount)
	return n
}

const stillWrong = "pkg/example.go:8 drops alice's input.\nTarget-Still-Has-Error: yes"

func TestRecheckRateDrawsClosingItems(t *testing.T) {
	drawn := func(rate string) []domain.ID {
		f := newSampleFixture(t)
		f.recheck(rate)
		for i := range 60 {
			f.closes(domain.ID(fmt.Sprintf("item-%02d", i)))
		}
		// Neither a later sweep nor the weekly draw adds one.
		f.clock.at = f.clock.at.AddDate(0, 0, 7)
		f.sweep()
		var ids []domain.ID
		for _, s := range f.sampleRows() {
			equal(t, "drawn at the close", s.AtClose(), true)
			ids = append(ids, s.DossierID)
		}
		slices.Sort(ids)
		return ids
	}
	equal(t, "0 percent", len(drawn("0")), 0)
	equal(t, "100 percent", len(slices.Compact(drawn("100"))), 60)
	five := drawn("5")
	if len(five) == 0 || len(five) > 9 {
		t.Fatalf("5 percent of 60 drew %d", len(five))
	}
	if again := drawn("5"); !slices.Equal(five, again) {
		t.Fatalf("the draw is not fixed: %v, %v", five, again)
	}
}

func TestRecheckRateSetAndRemoved(t *testing.T) {
	f := newSampleFixture(t)
	f.closes("before")
	equal(t, "no rate draws nothing at the close", len(f.sampleRows()), 0)
	f.recheck("100")
	f.closes("during")
	equal(t, "only the item that closes is drawn", len(f.sampleRows()), 1)
	f.recheck("")
	f.closes("after")
	equal(t, "nothing drawn without a rate", len(f.sampleRows()), 1)

	f.clock.at = sampleWeek.AddDate(0, 0, 7)
	f.sweep()
	rows := f.sampleRows()
	equal(t, "the weekly draw is back", len(rows), 2)
	for _, s := range rows {
		equal(t, "an item is drawn once", s.AtClose(), s.DossierID == "during")
	}
}

func TestRecheckAuthority(t *testing.T) {
	f := newSampleFixture(t)
	ctx := t.Context()
	for _, bad := range []string{"-1", "101", "5%", "05", "x"} {
		if err := f.svc.EditKeyResult(ctx, owner, f.kr, "", domain.GoalFields{Recheck: &bad}); !errors.Is(err, ErrInvalid) {
			t.Errorf("rate %q: %v", bad, err)
		}
	}
	other := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	if err := f.svc.EditKeyResult(ctx, other, f.kr, "", domain.GoalFields{Recheck: ptr("5")}); !errors.Is(err, ErrForbidden) {
		t.Errorf("supervisor of another member: %v", err)
	}
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID}))(t)
	check(t, f.svc.EditKeyResult(ctx, owner, f.kr, "", domain.GoalFields{Owner: &owner.ID}))
	own := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	check(t, f.svc.EditKeyResult(ctx, own, f.kr, "", domain.GoalFields{Recheck: ptr("25")}))
	equal(t, "rate", unwrap(f.svc.GoalsView(ctx))(t).Objectives[0].KeyResults[0].KeyResult.Recheck, "25")
}

func TestThreeRechecksRunBesideEachOtherBeforeNewWork(t *testing.T) {
	f := newSampleFixture(t)
	f.recheck("100")
	for _, id := range []domain.ID{"one", "two", "three"} {
		f.closes(id)
	}
	fresh := unwrap(f.svc.CreateDossier(t.Context(), owner, domain.DossierDraft{KRID: f.kr, Owner: owner.ID,
		Intent: domain.IntentDraft{Goal: "New work"}, RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}}}))(t)
	f.clock.at = f.clock.at.Add(time.Second)
	f.sweep()
	for range 3 {
		if pull := f.pull(); pull.Run == nil || pull.Run.Kind != domain.KindSample {
			t.Fatalf("want a check, got %+v", pull.Run)
		}
	}
	if pull := f.pull(); pull.Run == nil || *pull.Run.DossierID != fresh.ID {
		t.Fatalf("want the new item last, got %+v", pull.Run)
	}
}

func TestRecheckWrongReopensOnceThenAsksSupervisor(t *testing.T) {
	f := newSampleFixture(t)
	f.recheck("100")
	item := func() domain.Dossier { return unwrap(f.svc.Dossier(t.Context(), "alice-item"))(t) }

	d := f.closes("alice-item")
	equal(t, "not checked", f.checks(), domain.ClosedChecks{NotYet: 1})
	f.judges(d, domain.DecisionReject, stillWrong)
	equal(t, "reopened", item().State, domain.DossierRunning)
	equal(t, "new round", item().Intent.Rev, domain.Revision(2))
	equal(t, "an open item is not counted as closed", f.checks(), domain.ClosedChecks{})

	f.recheck("1") // the repair is checked at any rate
	d = f.closes("alice-item")
	equal(t, "the repair is not checked yet", f.checks(), domain.ClosedChecks{NotYet: 1})
	f.judges(d, domain.DecisionReject, stillWrong)
	equal(t, "no further round", item().State, domain.DossierConfirmed)
	equal(t, "judged wrong", f.checks(), domain.ClosedChecks{Wrong: 1})
	findings := unwrap(f.svc.DossierView(t.Context(), d.ID))(t).Findings
	equal(t, "each result is a finding for the supervisor", len(findings), 2)

	// The supervisor decides for another round; its repair is right.
	f.clock.at = f.clock.at.Add(time.Second)
	unwrap(f.svc.ReopenDossier(t.Context(), owner, ReopenRequest{DossierID: d.ID, Reason: "still wrong", Evidence: []string{"pkg/example.go:8"}}))(t)
	d = f.closes("alice-item")
	f.judges(d, domain.DecisionApprove, "")
	equal(t, "right after the repair", f.checks(), domain.ClosedChecks{Right: 1})
	equal(t, "one sample for each close", len(f.sampleRows()), 3)
}

func TestRecheckRepairedMeanwhileIsOnlyRecorded(t *testing.T) {
	f := newSampleFixture(t)
	f.recheck("100")
	d := f.closes("alice-item")
	f.judges(d, domain.DecisionReject, "pkg/example.go:8 dropped input.\nTarget-Still-Has-Error: no")
	equal(t, "stays closed", unwrap(f.svc.Dossier(t.Context(), d.ID))(t).State, domain.DossierConfirmed)
	equal(t, "counted wrong", f.checks(), domain.ClosedChecks{Wrong: 1})
}

func TestRecheckOfAnItemThatWasRight(t *testing.T) {
	f := newSampleFixture(t)
	f.recheck("100")
	d := f.closes("alice-item")
	f.judges(d, domain.DecisionReject, stillWrong)
	f.clock.at = f.clock.at.Add(time.Second)
	unwrap(f.svc.CloseAsRight(t.Context(), owner, CloseAsRightRequest{DossierID: d.ID, Reason: "the caller checks it", Evidence: []string{"pkg/caller.go:12"}}))(t)
	equal(t, "right after all", f.checks(), domain.ClosedChecks{Right: 1})
	equal(t, "the same delivery is not checked twice", len(f.sampleRows()), 1)
}

func TestRecheckFollowsAnItemReopenedWhileItWaited(t *testing.T) {
	f := newSampleFixture(t)
	f.recheck("100")
	d := f.closes("alice-item")
	f.sweep() // the check is queued
	f.clock.at = f.clock.at.Add(time.Second)
	unwrap(f.svc.ReopenDossier(t.Context(), owner, ReopenRequest{DossierID: d.ID, Reason: "missed case", Evidence: []string{"pkg/example.go:8"}}))(t)
	d = f.closes("alice-item")
	f.judges(d, domain.DecisionApprove, "")
	equal(t, "one check covers the present delivery", len(f.sampleRows()), 1)
	equal(t, "right", f.checks(), domain.ClosedChecks{Right: 1})
}

func TestRecheckImpossibleWithoutOneRepository(t *testing.T) {
	f := newSampleFixture(t)
	f.confirmed("none", sampleWeek)
	f.confirmed("several", sampleWeek, domain.RepoTarget{RepoID: "repo-1"}, domain.RepoTarget{RepoID: "repo-2"})
	equal(t, "cannot be checked", f.checks(), domain.ClosedChecks{Impossible: 2})
}

func TestFailingRecheckBacksOff(t *testing.T) {
	f := newSampleFixture(t)
	f.recheck("100")
	f.closes("alice-item")
	for range 20 {
		f.clock.at = f.clock.at.Add(time.Second)
		f.sweep()
		pull := f.pull()
		if pull.Run == nil {
			f.clock.at = f.clock.at.Add(6 * time.Hour)
			f.pool("bob-pool", "bob", 10)
			f.sweep()
			if pull = f.pull(); pull.Run == nil {
				t.Fatal("the check never came back")
			}
			return
		}
		unwrap(f.svc.RecordReceipt(t.Context(), f.node, RunReceipt{RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed}))(t)
	}
	t.Fatalf("a check that keeps failing was started 20 times in %s", 20*time.Second)
}
