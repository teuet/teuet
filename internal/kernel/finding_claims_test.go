package kernel

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func claimOn(d domain.Dossier, id, run domain.ID, severity domain.Severity, at time.Time) domain.AuditFinding {
	refs := []string{"trace:" + string(id)}
	hash := domain.EvidenceSetHash(refs)
	return domain.AuditFinding{
		ID: id, DossierID: d.ID, AuditorRunID: run, State: domain.FindingOpen, Category: domain.AuditIntentDeviation,
		Severity: severity, Addressee: d.Owner, ShardKey: "KR:" + string(d.KRID), PolicyPackVer: "policy-v1",
		EvidenceRefs: refs, EvidenceHash: hash, DedupeKey: domain.FindingDedupeKey(d.ID, domain.AuditIntentDeviation, hash),
		RecommendedAction: "Keep alice's input", CreatedAt: at,
	}
}

func TestReviewAnswersOpenFindings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		severity domain.Severity
		decision domain.Decision
		answer   string
		reason   string
		want     domain.FindingState
		rework   bool
	}{
		{"holds and changes requested", domain.SeverityP1, domain.DecisionReject, "holds", "pkg/example.go:3 drops it", domain.FindingActed, true},
		{"holds but approved", domain.SeverityP2, domain.DecisionApprove, "holds", "pkg/example.go:3 drops it", domain.FindingOpen, false},
		{"does not hold", domain.SeverityP2, domain.DecisionApprove, "does_not_hold", "pkg/example.go:3 keeps it", domain.FindingDismissed, false},
		{"does not hold beside other changes", domain.SeverityP1, domain.DecisionReject, "does_not_hold", "pkg/example.go:3 keeps it", domain.FindingDismissed, false},
		{"no evidence", domain.SeverityP1, domain.DecisionReject, "does_not_hold", " ", domain.FindingOpen, false},
		{"P0 stays with the supervisor", domain.SeverityP0, domain.DecisionReject, "does_not_hold", "pkg/example.go:3 keeps it", domain.FindingOpen, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
			ff.svc.(*service).cfg.Audit = audit.New(ff.ids)
			ff.db.tx.findings = []domain.AuditFinding{claimOn(d, "claim-1", "auditor", tc.severity, ff.clock.at)}
			unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
				PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
			}))(t)
			passReviewProbe(t, ff, commit.SHA256)
			review := pullRole(t, ff, domain.RunReviewer)
			equal(t, "the review is asked about it", strings.Contains(review.Brief, "- claim-1 ("), tc.severity != domain.SeverityP0)
			req := dispositionReceipt(t, *review.Run, commit.SHA256, tc.decision)
			req.Review.Reason = "pkg/example.go:9 has another error"
			req.Review.FindingAnswers = []domain.CommentAnswer{{ID: "claim-1", Decision: tc.answer, Reason: tc.reason}}
			req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "synthetic review transcript")}
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)

			equal(t, "state", ff.db.tx.findings[0].State, tc.want)
			verdicts := unwrap(ff.db.tx.Verdicts(t.Context(), d.ID))(t)
			equal(t, "part of the requested rework",
				strings.Contains(verdicts[len(verdicts)-1].Reason, "Audit finding that holds: claim-1 (") && strings.Contains(ff.dossier(d.ID).Approach, tc.reason), tc.rework)
		})
	}
}

type claimsFixture struct {
	*l2Fixture
	run domain.ID // the auditor
}

func newClaimsFixture(t *testing.T) claimsFixture {
	f := claimsFixture{newL2Fixture(t), "auditor-1"}
	f.write(t, func(c command) error {
		return c.tx.InsertRun(c.ctx, domain.Run{ID: f.run, Role: domain.RunAuditor, QueuedAt: c.at,
			EndedAt: &c.at, Outcome: ptr(domain.RunSucceeded)}, c.event(domain.EventRunQueued, domain.EntityRun, f.run, nil))
	})
	return f
}

func (f claimsFixture) pass(d time.Duration) {
	f.t.Helper()
	clock := f.svc.(*service).clock.(*manualClock)
	clock.at = clock.at.Add(d)
	unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(f.t)
	check(f.t, f.svc.Sweep(f.ctx))
}

// closedItem closes one more item of the key result with n findings from now on.
func (f claimsFixture) closedItem(state domain.DossierState, n int) domain.Dossier {
	f.t.Helper()
	d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{KRID: f.d.KRID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Keep the input"}}))(f.t)
	f.write(f.t, func(c command) (err error) {
		if d, err = c.tx.Dossier(c.ctx, d.ID); err != nil {
			return err
		}
		if err = c.revokeRuns(d.ID, "test closed"); err != nil {
			return err
		}
		if state == domain.DossierConfirmed {
			if d, err = c.setState(d, domain.DossierRunning, "test"); err != nil {
				return err
			}
			art := artifact(domain.ArtifactCommit, string(d.ID))
			if err = c.tx.InsertArtifact(c.ctx, art, c.event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256), nil)); err != nil {
				return err
			}
			next := d
			next.State, next.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: c.at}
			if d, err = c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "test"}); err != nil {
				return err
			}
		}
		next := d
		next.State, next.WaitingOn = state, domain.WaitNone
		if state == domain.DossierConfirmed {
			next.ConfirmedAt, next.ConfirmBasis = &c.at, ptr(domain.ConfirmHuman)
		}
		if d, err = c.save(d, next, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "test"}); err != nil {
			return err
		}
		for i := range n {
			claim := claimOn(d, domain.ID(fmt.Sprintf("%s-claim-%02d", d.ID, i)), f.run, domain.SeverityP2, c.at)
			if err = c.tx.InsertAuditFinding(c.ctx, claim, c.event(domain.EventFindingOpened, domain.EntityFinding, claim.ID, &d.ID)); err != nil {
				return err
			}
		}
		return nil
	})
	return d
}

func (f claimsFixture) findings(id domain.ID) []domain.AuditFinding {
	f.t.Helper()
	return unwrap(f.svc.Findings(f.ctx, &id))(f.t)
}

func (f claimsFixture) states(id domain.ID) map[domain.FindingState]int {
	n := map[domain.FindingState]int{}
	for _, row := range f.findings(id) {
		n[row.State]++
	}
	return n
}

// asked returns how many findings L2 was woken for, and by how many runs.
func (f claimsFixture) asked() (wakes, runs int) {
	f.t.Helper()
	seen := map[domain.ID]bool{}
	f.write(f.t, func(c command) error {
		triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
		for _, tr := range triggers {
			if tr.Cause == domain.WakeClosedFindings {
				wakes++
				if tr.ConsumedByRunID != nil {
					seen[*tr.ConsumedByRunID] = true
				}
			}
		}
		return err
	})
	return wakes, len(seen)
}

// coordinator leases the L2 run of the batch.
func (f claimsFixture) coordinator() PullLeaseResult {
	f.t.Helper()
	f.pass(coord.CoalesceWindow)
	for range 5 {
		pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(f.t)
		if pull.Leased && pull.Run.Role == domain.RunCoordinator {
			return pull
		}
	}
	f.t.Fatal("no coordinator run")
	return PullLeaseResult{}
}

func (f claimsFixture) answer(run domain.Run, d domain.Dossier, answers []domain.CommentAnswer) {
	f.t.Helper()
	unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
		Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: d.Rev, Decision: domain.CoordNoAction, Brief: "see findings", Findings: answers}}))(f.t)
}

func (f claimsFixture) finish(run domain.Run, outcome domain.RunOutcome) {
	f.t.Helper()
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: outcome}))(f.t)
}

// supervisorLine returns the one status line about findings, or "".
func (f claimsFixture) supervisorLine() string {
	f.t.Helper()
	line := ""
	for _, l := range unwrap(f.svc.Now(f.ctx, owner.ID))(f.t).Status {
		if l.Why == "finding" {
			if line != "" {
				f.t.Fatalf("a second line: %+v", l)
			}
			line = l.Title + " " + l.Question
		}
	}
	return line
}

func (f claimsFixture) wait(cursor int64) domain.WaitInboxResult {
	f.t.Helper()
	return f.waitInboxCheck(owner.ID, cursor)
}

func TestClosedFindingsWakeL2InBatches(t *testing.T) {
	t.Run("ten", func(t *testing.T) {
		f := newClaimsFixture(t)
		f.closedItem(domain.DossierConfirmed, 5)
		f.closedItem(domain.DossierConfirmed, 4)
		f.pass(time.Minute)
		wakes, _ := f.asked()
		equal(t, "nine wait", wakes, 0)
		f.closedItem(domain.DossierCancelled, 1)
		f.pass(time.Minute)
		f.coordinator()
		wakes, runs := f.asked()
		equal(t, "ten go", wakes, 10)
		equal(t, "in one run", runs, 1)
		equal(t, "and are not with the supervisor", f.supervisorLine(), "")
	})
	t.Run("a day", func(t *testing.T) {
		f := newClaimsFixture(t)
		d := f.closedItem(domain.DossierConfirmed, 1)
		f.pass(findingBatchAge - time.Second)
		wakes, _ := f.asked()
		equal(t, "waits", wakes, 0)
		f.pass(time.Second)
		wakes, _ = f.asked()
		equal(t, "goes", wakes, 1)
		equal(t, "stays open", f.states(d.ID)[domain.FindingOpen], 1)
	})
	t.Run("more than twenty", func(t *testing.T) {
		f := newClaimsFixture(t)
		d := f.closedItem(domain.DossierConfirmed, 32)
		f.pass(time.Minute)
		pull := f.coordinator()
		wakes, _ := f.asked()
		equal(t, "one batch at a time", wakes, 20)
		var answers []domain.CommentAnswer
		for _, row := range f.findings(d.ID) {
			answers = append(answers, domain.CommentAnswer{ID: string(row.ID), Decision: "dismiss", Reason: "the input is kept"})
		}
		f.answer(*pull.Run, d, answers)
		f.finish(*pull.Run, domain.RunSucceeded)
		equal(t, "only the batch is decided", f.states(d.ID)[domain.FindingDismissed], 20)
		f.pass(time.Minute)
		wakes, _ = f.asked()
		equal(t, "then the rest", wakes, 32)
	})
}

func TestL2DecidesClosedFindings(t *testing.T) {
	f := newClaimsFixture(t)
	d, other, gone := f.closedItem(domain.DossierConfirmed, 4), f.closedItem(domain.DossierConfirmed, 5), f.closedItem(domain.DossierCancelled, 1)
	f.pass(time.Minute)
	pull := f.coordinator()
	rows := f.findings(d.ID)
	equal(t, "L2 reads the finding", strings.Contains(pull.Brief, string(rows[0].ID)+" (P2 intent_deviation): Keep alice's input"), true)
	f.answer(*pull.Run, d, []domain.CommentAnswer{
		{ID: string(rows[0].ID), Decision: "act", Reason: "pkg/a.go:1 drops it"},
		{ID: string(rows[1].ID), Decision: "act", Reason: "pkg/b.go:2 drops it"},
		{ID: string(rows[2].ID), Decision: "dismiss", Reason: "pkg/c.go:3 keeps it"},
		{ID: string(rows[3].ID), Decision: "unsure", Reason: "the goal does not say"},
	})
	f.answer(*pull.Run, other, nil)
	f.answer(*pull.Run, gone, []domain.CommentAnswer{{ID: string(f.findings(gone.ID)[0].ID), Decision: "act", Reason: "repair it"}})
	f.finish(*pull.Run, domain.RunSucceeded)

	rows = f.findings(d.ID)
	equal(t, "acted", rows[0].State, domain.FindingActed)
	equal(t, "acted too", rows[1].State, domain.FindingActed)
	equal(t, "dismissed", rows[2].State, domain.FindingDismissed)
	equal(t, "no provisional dismissal of the supervisor", rows[2].DismissalSource, domain.DismissalSource(""))
	equal(t, "unsure", rows[3].PassedOn(), true)
	equal(t, "a cancelled item is not repaired", f.findings(gone.ID)[0].PassedOn(), true)

	reopened := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "reopened once", reopened.Intent.Rev, d.Intent.Rev+1)
	equal(t, "running", reopened.State, domain.DossierRunning)
	events := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierReopened, domain.EventFindingDismissed}}))(t)
	equal(t, "dismissed by the run", events[0].Actor.ID, pull.Run.ID)
	i := slices.IndexFunc(events, func(ev domain.AuditRow) bool { return ev.Kind == domain.EventDossierReopened })
	if i < 0 || !strings.Contains(fmt.Sprintf("%s", events[i].Detail.Changes), "finding:"+string(rows[1].ID)) {
		t.Fatalf("the reopening does not name its findings: %+v", events)
	}
	equal(t, "one line with their number", f.supervisorLine(), "Audit findings on closed items that need a decision: 7 ")

	f.pass(time.Minute)
	wakes, _ := f.asked()
	equal(t, "nothing is asked twice", wakes, 10)
}

// TestWishDoesNotReopen: a finding that only wishes for a longer report or for one more run of a
// test is noted on its item, while the fault of another item reopens that one.
func TestWishDoesNotReopen(t *testing.T) {
	f := newClaimsFixture(t)
	wishes, fault := f.closedItem(domain.DossierConfirmed, 2), f.closedItem(domain.DossierConfirmed, 8)
	f.pass(time.Minute)
	pull := f.coordinator()
	rows := f.findings(wishes.ID)
	reasons := []string{"asks only for a longer report", "asks only to run the test once more against the old code"}
	f.answer(*pull.Run, wishes, []domain.CommentAnswer{
		{ID: string(rows[0].ID), Decision: "dismiss", Reason: reasons[0]},
		{ID: string(rows[1].ID), Decision: "dismiss", Reason: reasons[1]},
	})
	f.answer(*pull.Run, fault, []domain.CommentAnswer{{ID: string(f.findings(fault.ID)[0].ID), Decision: "act", Reason: "pkg/a.go:1 drops the input"}})

	after := unwrap(f.svc.Dossier(f.ctx, wishes.ID))(t)
	equal(t, "state", after.State, domain.DossierConfirmed)
	equal(t, "goal revision", after.Intent.Rev, wishes.Intent.Rev)
	noted := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{DossierID: &wishes.ID, Kinds: []domain.EventKind{domain.EventFindingDismissed}}))(t)
	equal(t, "both are noted", len(noted), 2)
	for i, ev := range noted {
		if !strings.Contains(fmt.Sprintf("%s %s", ev.Detail.ReasonCode, ev.Detail.Changes), reasons[i]) {
			t.Errorf("the item does not say why: %+v", ev.Detail)
		}
	}
	faults := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDossierReopened, domain.EventDefectReported}}))(t)
	equal(t, "one fault that can hold a merge", len(faults), 1)
	equal(t, "of the other item", *faults[0].DossierID, fault.ID)
}

func TestClosedFindingsWithoutL2(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		f := newClaimsFixture(t)
		d := f.closedItem(domain.DossierConfirmed, 9)
		check(t, f.svc.SwitchL2(f.ctx, owner, f.d.KRID, false, domain.Setting{Reason: "alice decides"}))
		cursor := f.wait(0).Cursor
		f.pass(time.Minute)
		equal(t, "nine wait", f.supervisorLine(), "")
		f.closedItem(domain.DossierConfirmed, 1)
		f.pass(time.Minute)
		equal(t, "the batch goes to the supervisor", f.supervisorLine(), "Audit findings on closed items that need a decision: 10 ")
		equal(t, "and wakes the supervisor", len(f.wait(cursor).Findings), 10)
		wakes, _ := f.asked()
		equal(t, "not to L2", wakes, 0)

		// The supervisor can have the item repaired the same way.
		unwrap(f.svc.DecideFinding(f.ctx, supervisor, DecideFindingRequest{FindingID: f.findings(d.ID)[0].ID, Action: domain.FindingActed, ScheduleRework: true}))(t)
		equal(t, "reopened", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).State, domain.DossierRunning)
	})
	t.Run("switched off while L2 has the batch", func(t *testing.T) {
		f := newClaimsFixture(t)
		d := f.closedItem(domain.DossierConfirmed, 10)
		f.pass(time.Minute)
		run := *f.coordinator().Run
		check(t, f.svc.SwitchL2(f.ctx, owner, f.d.KRID, false, domain.Setting{Reason: "alice decides"}))
		f.pass(time.Second)
		equal(t, "with the supervisor", f.supervisorLine() != "", true)
		f.answer(run, d, []domain.CommentAnswer{{ID: string(f.findings(d.ID)[0].ID), Decision: "dismiss", Reason: "late"}})
		equal(t, "a late answer changes nothing", f.states(d.ID)[domain.FindingAcknowledged], 10)
	})
	t.Run("two failed runs", func(t *testing.T) {
		f := newClaimsFixture(t)
		d := f.closedItem(domain.DossierConfirmed, 10)
		f.pass(time.Minute)
		for range coord.MaxWakesPerCause {
			equal(t, "still open", f.states(d.ID)[domain.FindingOpen], 10)
			f.finish(*f.coordinator().Run, domain.RunFailed)
		}
		f.pass(time.Second)
		equal(t, "then the supervisor", f.states(d.ID)[domain.FindingAcknowledged], 10)
	})
}

// TestLineOfClosedFindingsKeepsItsRoot: the line goes by its first finding, and by the item once
// all are on one, but stays the same line until the last is settled.
func TestLineOfClosedFindingsKeepsItsRoot(t *testing.T) {
	f := newClaimsFixture(t)
	first, second := f.closedItem(domain.DossierConfirmed, 5), f.closedItem(domain.DossierConfirmed, 5)
	check(t, f.svc.SwitchL2(f.ctx, owner, f.d.KRID, false, domain.Setting{Reason: "alice decides"}))
	f.pass(time.Minute)
	line := func() domain.StatusLine {
		t.Helper()
		lines := unwrap(f.svc.Now(f.ctx, owner.ID))(t).Status
		i := slices.IndexFunc(lines, func(l domain.StatusLine) bool { return l.Root != "" })
		if i < 0 {
			t.Fatalf("no line of the findings: %+v", lines)
		}
		return lines[i]
	}
	before := line()
	for _, finding := range f.findings(first.ID) {
		unwrap(f.svc.DecideFinding(f.ctx, supervisor, DecideFindingRequest{FindingID: finding.ID, Action: domain.FindingDismissed, Reason: "alice keeps it"}))(t)
	}
	after := line()
	equal(t, "goes by the item left", after.DossierID, second.ID)
	equal(t, "under another key", before.Key() != after.Key(), true)
	equal(t, "still the same line", before.Same(after), true)
}

func TestFindingsDoNotExpire(t *testing.T) {
	f := newClaimsFixture(t)
	f.write(t, func(c command) error {
		for i, severity := range []domain.Severity{domain.SeverityP0, domain.SeverityP1} {
			claim := claimOn(f.d, domain.ID(fmt.Sprintf("open-%d", i)), f.run, severity, c.at)
			if err := c.tx.InsertAuditFinding(c.ctx, claim, c.event(domain.EventFindingOpened, domain.EntityFinding, claim.ID, &f.d.ID)); err != nil {
				return err
			}
		}
		return nil
	})
	f.pass(10 * 24 * time.Hour)
	equal(t, "open item", f.states(f.d.ID)[domain.FindingOpen], 2)
	wakes, _ := f.asked()
	equal(t, "L2 is not asked about an open item", wakes, 0)

	// The absence alert is a note on the item's line, which holds the finding to decide.
	status := func() *domain.StatusLine {
		return lineOf(unwrap(f.svc.Now(f.ctx, owner.ID))(t).Status, f.d.ID)
	}
	line := status()
	if line == nil || line.Group != domain.StatusNeedsYou || line.Why != "finding" || len(line.Notes) != 1 || !strings.Contains(line.Notes[0], "open-0") || strings.Contains(line.Notes[0], "open-1") {
		t.Fatalf("expected the absence alert naming only the P0 finding, got %+v", line)
	}

	s := f.svc.(*service)
	check(t, s.db.RecordL3Heartbeat(f.ctx, owner.ID, s.clock.Now()))
	f.pass(time.Second)
	line = status()
	if line == nil || line.Group != domain.StatusSupervisor || line.Why != "finding" || line.Ref != "open-0" || line.More != 0 {
		t.Fatalf("expected only the P0 finding with the returning supervisor, got %+v", line)
	}
}

func (tx *testTx) AuditFinding(_ context.Context, id domain.ID) (domain.AuditFinding, error) {
	for _, f := range tx.findings {
		if f.ID == id {
			return f, nil
		}
	}
	return domain.AuditFinding{}, store.ErrNotFound
}

func (tx *testTx) UpdateAuditFinding(_ context.Context, expected domain.FindingState, f domain.AuditFinding, ev domain.AuditRow) error {
	i := slices.IndexFunc(tx.findings, func(old domain.AuditFinding) bool { return old.ID == f.ID && old.State == expected })
	if i < 0 {
		return store.ErrConflict
	}
	tx.findings[i] = f
	return tx.AppendEvent(context.Background(), ev)
}
