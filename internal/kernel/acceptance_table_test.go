package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// unmergedFixture delivers one item without a repository target.
func unmergedFixture(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff := newFleetFixture(t)
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.repoDraft()))(t)
	check(t, ff.svc.Sweep(t.Context()))
	commit := artifact(domain.ArtifactCommit, "unmerged-work")
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, commit)))(t)
	return ff, ff.dossier(d.ID), commit
}

// unreviewedFixture is a merged delivery whose review ended without a conclusion.
func unreviewedFixture(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
	ff, d, commit := postMergeFixture(t)
	clear(ff.db.tx.verdicts)
	return ff, d, commit
}

// askWithdrawnBy reports whether the event that withdrew the Ask names the verdict.
func askWithdrawnBy(ff *fleetFixture, ask, verdict domain.ID) bool {
	return slices.ContainsFunc(ff.db.tx.events, func(ev domain.AuditRow) bool {
		return ev.Kind == domain.EventAskWithdrawn && ev.EntityID == ask && slices.Contains(ev.Detail.RelatedIDs, verdict)
	})
}

// redeliveredFixture merges one delivery and then delivers and reviews another commit, or the
// merged one again, that never reached the target branch.
func redeliveredFixture(content string) func(*testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
	return func(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
		ff, d, _ := postMergeFixture(t)
		d.WaitingOn = domain.WaitL2
		put(&ff.db.tx.dossiers, d.ID, d)
		pullReviewFixtureRole(t, ff, domain.RunVerifier)
		approach := "bob tries again"
		ff.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: &approach})
		commit := artifact(domain.ArtifactCommit, content)
		delete(ff.db.tx.artifacts, commit.SHA256)
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, commit)))(t)
		req := dispositionReceipt(t, *pullReviewFixtureRole(t, ff, domain.RunReviewer).Run, commit.SHA256, domain.DecisionApprove)
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 second review")}
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
		return ff, ff.dossier(d.ID), commit
	}
}

// decide records alice's approval, or bob's under a grant of the named scope, or runs the sweep.
func (ff *fleetFixture) decide(d domain.Dossier, decision string) (domain.Verdict, error) {
	ff.t.Helper()
	ctx := ff.t.Context()
	switch decision {
	case "sweep":
		return domain.Verdict{}, ff.svc.Sweep(ctx)
	case "human":
		return ff.svc.RecordVerdict(ctx, owner, verdict(d, "alice-approves", domain.DecisionApprove))
	case "reject":
		return ff.svc.RecordVerdict(ctx, owner, verdict(d, "alice-rejects", domain.DecisionReject))
	}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	grant := unwrap(ff.svc.CreateGrant(ctx, owner, CreateGrantRequest{GranteeID: bob.ID, Scope: decision}))(ff.t)
	return ff.svc.RecordVerdict(ctx, bob, delegatedApprove(d, "bob-approves", grant.ID))
}

// finishChecks approves and passes every review and post-merge check the item still queues.
func (ff *fleetFixture) finishChecks(commit domain.Artifact) {
	ff.t.Helper()
	ctx := ff.t.Context()
	for range 4 {
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(ff.t)
		if lease.Run == nil {
			return
		}
		log := artifact(domain.ArtifactLog, "pkg/example.go:1 "+string(lease.Run.ID))
		req := publishedProbeReceipt(lease, commit, log, domain.VerificationPass)
		if lease.Run.Role == domain.RunReviewer {
			req = dispositionReceipt(ff.t, *lease.Run, commit.SHA256, domain.DecisionApprove)
			req.Artifacts = []domain.Artifact{log}
		} else {
			ff.markPublished(*lease.Run, strings.Repeat("a", 40))
		}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(ff.t)
	}
}

// TestAcceptanceTable holds an item in one state of the evaluation table (SPEC §4.5), lets one
// decision arrive, and checks where the item goes and whether its hold Ask ends.
func TestAcceptanceTable(t *testing.T) {
	const running, delivered, confirmed = domain.DossierRunning, domain.DossierDelivered, domain.DossierConfirmed
	const none, l2, l3 = domain.WaitNone, domain.WaitL2, domain.WaitL3
	const open, closed = domain.AskOpen, domain.AskWithdrawn
	type fixtureFunc func(*testing.T) (*fleetFixture, domain.Dossier, domain.Artifact)
	humanCheck := func(ff *fleetFixture, d *domain.Dossier, _ domain.Artifact) {
		d.Intent.Acceptance = append(slices.Clone(d.Intent.Acceptance),
			domain.Check{ID: "human-1", Kind: domain.CheckHuman, Spec: "Approve the delivery", Required: true})
	}
	failedCheck := func(ff *fleetFixture, _ *domain.Dossier, commit domain.Artifact) {
		lease := ff.leasePublishedVerifier(strings.Repeat("a", 40))
		log := artifact(domain.ArtifactLog, "post-merge failure")
		unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, publishedProbeReceipt(lease, commit, log, domain.VerificationFail)))(ff.t)
	}
	scopedRegression := func(ff *fleetFixture, d *domain.Dossier, commit domain.Artifact) {
		p := domain.ProbeResult{ID: "scoped", DossierID: d.ID, RunID: "verifier", IntentRev: d.Intent.Rev, CheckID: domain.ScopedCheckID,
			DeliverySHA256: commit.SHA256, EvidenceSHA256: commit.SHA256, Result: domain.VerificationFail}
		ev := processorEvent(ff.ids, domain.EventProbeRecorded, domain.EntityProbe, p.ID, &d.ID, ff.clock.at)
		check(ff.t, ff.db.tx.InsertProbeResult(ff.t.Context(), p, ev))
	}
	secondTarget := func(ff *fleetFixture, d *domain.Dossier, _ domain.Artifact) {
		ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-2"})
		d.RepoTargets = append(slices.Clone(d.RepoTargets), domain.RepoTarget{RepoID: "repo-2"})
	}
	for _, tc := range []struct {
		name     string
		fixture  fixtureFunc
		prepare  func(*fleetFixture, *domain.Dossier, domain.Artifact)
		state    domain.DossierState
		wait     domain.WaitingOn
		decision string

		wantState domain.DossierState
		wantWait  domain.WaitingOn
		wantAsk   domain.AskState
		reason    string
		final     domain.DossierState // once every queued review and check has passed
	}{
		{"unmerged rework stays", unmergedFixture, nil, running, l3, "human", running, l3, open, "", ""},
		{"earlier delivery merged, second did not", redeliveredFixture("second-work"), nil, running, l3, "human", running, l3, open, "", ""},
		{"merged commit delivered again", redeliveredFixture("post-merge-work"), nil, running, l3, "human", running, l3, open, "", ""},
		{"reject with one of two targets merged", postMergeFixture, secondTarget, delivered, none, "reject", running, none, open, "acceptance_failed", ""},
		{"merged review repeats for human", unreviewedFixture, humanCheck, running, l3, "human", delivered, none, closed, "review_reopened", confirmed},
		{"merged review repeats for verdict grant", unreviewedFixture, humanCheck, running, l3, "verdict", delivered, none, closed, "review_reopened", delivered},
		{"human waives a failed check of merged rework", postMergeFixture, failedCheck, running, l3, "human", confirmed, none, closed, "merged_rework_accepted", ""},
		{"delegate leaves merged rework with checks owed", postMergeFixture, humanCheck, running, l3, "acceptance", delivered, none, closed, "merged_rework_accepted", confirmed},
		{"human waives a failed check on L2 too", postMergeFixture, failedCheck, running, l2, "human", confirmed, none, closed, "merged_rework_accepted", ""},
		{"delegate leaves a scoped regression in rework", postMergeFixture, scopedRegression, running, l3, "acceptance", running, l3, open, "", ""},
		{"sweep repairs merged rework", postMergeFixture, nil, running, l3, "sweep", delivered, none, closed, "post_merge_invariant_repair", confirmed},
		{"human releases a delivered item from L3", postMergeFixture, nil, delivered, l3, "human", delivered, none, closed, "l3_accepted", confirmed},
		{"verdict grant does not release from L3", postMergeFixture, nil, delivered, l3, "verdict", delivered, l3, open, "", ""},
		{"approval does not release from L2", postMergeFixture, nil, delivered, l2, "human", delivered, l2, open, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := tc.fixture(t)
			if tc.prepare != nil {
				tc.prepare(ff, &d, commit)
			}
			d.State, d.WaitingOn, d.ReworkCount = tc.state, tc.wait, 1
			put(&ff.db.tx.dossiers, d.ID, d)
			ask := domain.Ask{
				ID: "hold-ask", Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: domain.ReworkCapAskPrefix + string(d.ID), Question: "Rework budget exhausted.", Options: []string{"retry", "cancel"},
				Deadline: ff.clock.at.Add(48 * time.Hour), TimeoutDefault: domain.TimeoutKeepWaiting, State: domain.AskOpen, OpenedAt: ff.clock.at,
			}
			put(&ff.db.tx.asks, ask.ID, ask)
			put(&ff.db.tx.wakeTriggers, "wake", domain.WakeTrigger{ID: "wake", DossierID: d.ID, IntentRev: d.Intent.Rev, Cause: domain.WakeReviewBlock})
			seen := len(ff.db.tx.events)
			workersBefore, _ := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)

			v := unwrap(ff.decide(d, tc.decision))(t)
			after := ff.dossier(d.ID)
			equal(t, "state", after.State, tc.wantState)
			equal(t, "waiting on", after.WaitingOn, tc.wantWait)
			equal(t, "rework count", after.ReworkCount, d.ReworkCount)
			ask = unwrap(ff.db.tx.Ask(t.Context(), ask.ID))(t)
			equal(t, "hold Ask", ask.State, tc.wantAsk)
			if v.ID != "" && tc.wantAsk == closed {
				equal(t, "withdrawal names the verdict", askWithdrawnBy(ff, ask.ID, v.ID), true)
			}
			equal(t, "decision left "+tc.reason, tc.reason == "" || slices.ContainsFunc(ff.db.tx.events[seen:], func(ev domain.AuditRow) bool {
				return ev.Detail.ReasonCode == tc.reason && ev.EntityKind == domain.EntityDossier
			}), true)
			equal(t, "wake still pending", len(unwrap(ff.db.tx.WakeTriggers(t.Context(), "", true))(t)) == 1, tc.state != running || after.State == running)
			workers, _ := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunWorker)
			equal(t, "worker runs", workers, workersBefore)
			if tc.final != "" {
				ff.finishChecks(commit)
				equal(t, "state after the owed checks pass", ff.dossier(d.ID).State, tc.final)
				equal(t, "then waits for a person", ff.dossier(d.ID).WaitingOn == domain.WaitHuman, tc.final == delivered)
			}
		})
	}
}

// TestDecisionQueuesOwedWork: a decision on a delivered item queues the review it still owes at
// once. It runs the real scheduler, which refuses a worker in that state.
func TestDecisionQueuesOwedWork(t *testing.T) {
	for _, decision := range []string{"retry", "approve"} {
		t.Run(decision, func(t *testing.T) {
			f := newL3HoldFixture(t)
			d := f.createDossier(t)
			check(t, f.svc.Sweep(f.ctx))
			run := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t).Run
			unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, *run, "alice-work")))(t)
			f.write(t, func(c command) error {
				d, err := c.tx.Dossier(c.ctx, d.ID)
				if err != nil {
					return err
				}
				if err := c.revokeRuns(d.ID, "node_lost"); err != nil {
					return err
				}
				return c.escalateReworkCap(d, "")
			})

			if decision == "retry" {
				unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: openAskFor(t, f.svc, f.ctx, d.ID).ID, Option: "retry"}))(t)
			} else {
				unwrap(f.svc.RecordVerdict(f.ctx, owner, verdict(unwrap(f.svc.Dossier(f.ctx, d.ID))(t), "alice-approves", domain.DecisionApprove)))(t)
			}
			equal(t, "waiting on", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).WaitingOn, domain.WaitNone)
			lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
			equal(t, "leased role", lease.Run.Role, domain.RunReviewer)
		})
	}
}

// TestDismissedFindingReleasesHold: dismissing an audit finding releases a delivered item held
// on L3 without confirming anything, so its Ask stays; no other decision or state releases it.
func TestDismissedFindingReleasesHold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  domain.DossierState
		action domain.FindingState
		want   domain.WaitingOn
	}{
		{"dismissed", domain.DossierDelivered, domain.FindingDismissed, domain.WaitNone},
		{"acknowledged", domain.DossierDelivered, domain.FindingAcknowledged, domain.WaitL3},
		{"dismissed while running", domain.DossierRunning, domain.FindingDismissed, domain.WaitL3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newL3HoldFixture(t)
			d := f.createDossier(t)
			check(t, f.svc.Sweep(f.ctx))
			run := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t).Run
			unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, *run, "alice-work")))(t)
			finding := domain.AuditFinding{
				ID: "finding", DossierID: d.ID, AuditorRunID: run.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
				EvidenceRefs: []string{"x"}, EvidenceHash: domain.SHA256Hex([]byte("x")), DedupeKey: "k", RecommendedAction: "Trim scope",
				Scope: "s", ShardKey: "s", PolicyPackVer: "p", State: domain.FindingOpen, Addressee: owner.ID,
				CreatedAt: run.QueuedAt,
			}
			f.write(t, func(c command) error {
				d, err := c.tx.Dossier(c.ctx, d.ID)
				if err != nil {
					return err
				}
				if d.State != tc.state {
					if d, err = c.setState(d, tc.state, "rework"); err != nil {
						return err
					}
				}
				if err := c.escalateReworkCap(d, ""); err != nil {
					return err
				}
				return c.tx.InsertAuditFinding(c.ctx, finding, c.event(domain.EventFindingOpened, domain.EntityFinding, finding.ID, &d.ID))
			})

			unwrap(f.svc.DecideFinding(f.ctx, owner, DecideFindingRequest{FindingID: finding.ID, Action: tc.action}))(t)
			after := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
			equal(t, "state", after.State, tc.state)
			equal(t, "waiting on", after.WaitingOn, tc.want)
			openAskFor(t, f.svc, f.ctx, d.ID)
			rows := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierWaitingChanged}}))(t)
			equal(t, "l3_accepted recorded", rows[len(rows)-1].Detail.ReasonCode == "l3_accepted", tc.want == domain.WaitNone)
		})
	}
}

// TestApprovalKeepsReworkedDelivery: a worker leased after the delivery, in ledger order, began
// newer work, so an approval no longer reopens the review of that delivery.
func TestApprovalKeepsReworkedDelivery(t *testing.T) {
	for _, observed := range []bool{true, false} {
		name := "rework leased at the clock value of the delivery"
		if observed {
			name = "worker queued before an observed delivery and leased after it"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ff := newFleetFixture(t)
			ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
				PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
			}))(t)
			draft := ff.repoDraft()
			d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
			check(t, ff.svc.Sweep(ctx))
			commit := artifact(domain.ArtifactCommit, "alice-work")
			if observed {
				ff.claimObservedCommit(d, commit)
				run := pullReviewFixtureRole(t, ff, domain.RunWorker).Run
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
			} else {
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, commit)))(t)
			}
			for range 2 {
				run := pullReviewFixtureRole(t, ff, domain.RunReviewer).Run
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
			}
			d = ff.dossier(d.ID)
			equal(t, "review ended without a conclusion", d.State, domain.DossierRunning)
			if !observed {
				approach := "bob tries again"
				ff.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: &approach})
				for range 2 { // the first stop resumes, the second wakes L2
					run := pullReviewFixtureRole(t, ff, domain.RunWorker).Run
					unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed}))(t)
				}
				d = ff.dossier(d.ID)
			}
			review := unwrap(dispatch.DeliveryReview(ctx, &ff.db.tx, d))(t)
			equal(t, "inconclusive reviews", review.Inconclusive, 2)

			unwrap(ff.decide(d, "human"))(t)
			after := ff.dossier(d.ID)
			equal(t, "state", after.State, domain.DossierRunning)
			equal(t, "waiting on", after.WaitingOn, d.WaitingOn)
			_, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunReviewer)
			equal(t, "queued reviews", queued, 0)
		})
	}
}
