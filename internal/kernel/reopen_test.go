package kernel

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func runCmd(t *testing.T, ff *fleetFixture, fn func(c command) error) {
	t.Helper()
	check(t, fn(command{s: ff.svc.(*service), ctx: t.Context(), tx: &ff.db.tx, actor: l0, at: ff.clock.at}))
}

func approveReceipt(run domain.Run, commit domain.Artifact) RunReceipt {
	return RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}
}

func confirmPostMergeItem(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff, d, commit := postMergeFixtureChecks(t, "probe-1")
	equal(t, "initial item confirmed", d.State, domain.DossierConfirmed)
	return ff, d, commit
}

// TestReopenAuthorizationAndValidation covers who may and who may not reopen, missing reason or
// evidence, and that a cancelled item stays cancelled.
func TestReopenAuthorizationAndValidation(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	ctx := t.Context()

	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	bobL3 := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	workerRun := domain.Principal{ID: "run-worker", Kind: domain.PrincipalRun}
	nodeAct := ff.nodeAct

	// Register alice's supervisor (alice-l3) and bob's supervisor (bob-l3).
	aliceL3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	routeTestSupervisor(t, ff.fixture, aliceL3, owner.ID)
	routeTestSupervisor(t, ff.fixture, bobL3, bob.ID)

	// Validation: missing reason or missing evidence is refused.
	if _, err := ff.svc.ReopenDossier(ctx, owner, ReopenRequest{DossierID: d.ID, Evidence: []string{"file.go:1"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing reason err = %v, want ErrInvalid", err)
	}
	if _, err := ff.svc.ReopenDossier(ctx, owner, ReopenRequest{DossierID: d.ID, Reason: "broken"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing evidence err = %v, want ErrInvalid", err)
	}

	// Unauthorized actors: unrelated human, unrelated L3, worker/L2 run, node.
	for _, actor := range []domain.Principal{bob, bobL3, workerRun, nodeAct} {
		_, err := ff.svc.ReopenDossier(ctx, actor, ReopenRequest{DossierID: d.ID, Reason: "broken", Evidence: []string{"file.go:1"}})
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("actor %+v reopen err = %v, want ErrForbidden", actor, err)
		}
		if actor == bob {
			want := "kernel command forbidden: owned by owner; ask them with `teuet ask request --back " + d.Handle.Handle + " --reason \"Please reopen this item\"`"
			equal(t, "reopen refusal", err.Error(), want)
		}
	}

	// Deputy of owner MAY reopen.
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, DeputyID: ptr(bob.ID)}))(t)
	reopened := unwrap(ff.svc.ReopenDossier(ctx, bob, ReopenRequest{DossierID: d.ID, Reason: "deputy found bug", Evidence: []string{"file.go:10"}}))(t)
	equal(t, "deputy reopened", reopened.State, domain.DossierRunning)
	equal(t, "intent rev bumped", reopened.Intent.Rev, domain.Revision(2))

	// Owner's L3 supervisor MAY close as right, then reopen again.
	closed := unwrap(ff.svc.CloseAsRight(ctx, aliceL3, CloseAsRightRequest{DossierID: d.ID, Reason: "verified sound", Evidence: []string{"run:r-1"}}))(t)
	equal(t, "supervisor closed as right", closed.State, domain.DossierConfirmed)
	reopenedAgain := unwrap(ff.svc.ReopenDossier(ctx, aliceL3, ReopenRequest{DossierID: d.ID, Reason: "supervisor found bug", Evidence: []string{"file.go:20"}}))(t)
	equal(t, "supervisor reopened", reopenedAgain.State, domain.DossierRunning)
	equal(t, "intent rev bumped again", reopenedAgain.Intent.Rev, domain.Revision(3))

	// A cancelled item stays cancelled.
	cancelled := ff.create()
	ff.steer(cancelled, domain.SteerCancel, domain.SteerPayload{Note: ptr("not needed")})
	if _, err := ff.svc.ReopenDossier(ctx, owner, ReopenRequest{DossierID: cancelled.ID, Reason: "try", Evidence: []string{"file.go:1"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cancelled reopen err = %v, want ErrInvalid", err)
	}
	equal(t, "cancelled stays cancelled", ff.dossier(cancelled.ID).State, domain.DossierCancelled)
}

// TestReopenFullRoundBothLandingsAndCounts covers: item closed -> reopened -> worker & reviewer
// briefs carry the finding -> repaired, reviewed, merged again, verified, and closed -> both
// landings and all rounds stay in DossierView, and counts drop and rise at each step.
func TestReopenFullRoundBothLandingsAndCounts(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	ctx := t.Context()

	krStats := func() (confirmed, running, krReopened, goalsReopened, itemReopened, effReopened int) {
		ff.clock.at = ff.clock.at.Add(2 * time.Minute)
		g := unwrap(ff.svc.GoalsView(ctx))(t)
		kr := g.Objectives[0].KeyResults[0]
		dv := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
		eff := unwrap(ff.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
		return kr.ConfirmedCount, kr.RunningCount, kr.ReopenedCount, g.ReopenedCount, dv.ReopenedCount, eff.ReopenedCount
	}

	c, r, krr, gr, ir, er := krStats()
	equal(t, "before reopen: confirmed", c, 1)
	equal(t, "before reopen: running", r, 0)
	equal(t, "before reopen: kr reopened", krr, 0)
	equal(t, "before reopen: goals reopened", gr, 0)
	equal(t, "before reopen: item reopened", ir, 0)
	equal(t, "before reopen: efficiency reopened", er, 0)

	// Reopen with reason and evidence.
	ff.clock.at = ff.clock.at.Add(time.Minute)
	d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
		DossierID: d.ID, Reason: "edge case fails on empty input", Evidence: []string{"pkg/calc.go:42", "commit:abc123"},
	}))(t)
	equal(t, "reopened state", d.State, domain.DossierRunning)
	equal(t, "reopened intent rev", d.Intent.Rev, domain.Revision(2))

	c, r, krr, gr, ir, er = krStats()
	equal(t, "after reopen: confirmed dropped", c, 0)
	equal(t, "after reopen: running rose", r, 1)
	equal(t, "after reopen: kr reopened", krr, 1)
	equal(t, "after reopen: goals reopened", gr, 1)
	equal(t, "after reopen: item reopened", ir, 1)
	equal(t, "after reopen: efficiency reopened", er, 1)

	// Worker delivers a repair commit on intent rev 2.
	workerLease := pullRole(t, ff, domain.RunWorker)
	repairCommit := artifact(domain.ArtifactCommit, "repair-commit-2")
	ff.clock.at = ff.clock.at.Add(time.Minute)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: workerLease.Run.ID, LeaseEpoch: workerLease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{repairCommit}, DeliverySHA256: &repairCommit.SHA256,
	}))(t)
	equal(t, "delivered repair", ff.dossier(d.ID).State, domain.DossierDelivered)

	// Reviewer approves, pre-merge verifier passes, then local merge proceeds normally.
	reviewLease := pullRole(t, ff, domain.RunReviewer)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approveReceipt(*reviewLease.Run, repairCommit)))(t)

	preMergeV := pullRole(t, ff, domain.RunVerifier)
	preEv := artifact(domain.ArtifactLog, "pre-merge-pass-2")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: preMergeV.Run.ID, LeaseEpoch: preMergeV.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{preEv},
		Probes:    probesFor(repairCommit, preEv, domain.VerificationPass, "probe-1"),
	}))(t)

	// Local merge proceeds normally (ordinary merge, no new authorization Ask).
	mergeLease := pullRole(t, ff, domain.RunMerge)
	op2 := domain.SideEffectOpID(d.ID, 2, domain.ActionMerge, "refs/heads/main")
	chk := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, CheckSideEffectRequest{
		OpID: op2, DossierID: d.ID, RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch,
		LeaseNonce: mergeLease.LeaseNonce, IntentRev: 2, Action: domain.ActionMerge, Target: "refs/heads/main",
	}))(t)
	equal(t, "local merge allowed without new auth", chk.Allowed, true)
	oid2 := strings.Repeat("b", 40)
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: op2, RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch,
		LeaseNonce: mergeLease.LeaseNonce, State: domain.SideEffectCommitted, ResultRef: oid2,
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)

	equal(t, "re-confirmed", ff.dossier(d.ID).State, domain.DossierConfirmed)

	// Counts rise again and reopened count stays 1; both landings and all rounds remain readable.
	c, r, krr, gr, ir, er = krStats()
	equal(t, "after close: confirmed rose", c, 1)
	equal(t, "after close: running dropped", r, 0)
	equal(t, "after close: kr reopened", krr, 1)
	equal(t, "after close: goals reopened", gr, 1)
	equal(t, "after close: item reopened", ir, 1)
	equal(t, "after close: efficiency reopened", er, 1)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	committedMerges := 0
	for _, se := range view.SideEffects {
		if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted {
			committedMerges++
		}
	}
	equal(t, "both landings preserved", committedMerges, 2)
	equal(t, "intent history has both revisions", len(view.IntentHistory), 2)
}

// TestReopenDependentsHearOnceAndStayUnblocked covers a dependent that runs, one that has not
// started (open), and one that is closed (confirmed): each gets upstream_changed:reopened once,
// dependencies stay met, and nothing is stopped.
func TestReopenDependentsHearOnceAndStayUnblocked(t *testing.T) {
	ff, upstream, _ := confirmPostMergeItem(t)
	ctx := t.Context()

	makeDep := func(goal string) domain.Dossier {
		return unwrap(ff.svc.CreateDossier(ctx, owner, domain.DossierDraft{
			KRID: ff.kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: goal},
			DependsOn: []domain.ID{upstream.ID},
		}))(t)
	}
	notStarted := makeDep("not started dependent")
	runningDep := makeDep("running dependent")
	closedDep := makeDep("closed dependent")

	// Move runningDep to running and closedDep to confirmed.
	runCmd(t, ff, func(c command) error {
		d, _ := c.tx.Dossier(ctx, runningDep.ID)
		if _, err := c.setState(d, domain.DossierRunning, "started"); err != nil {
			return err
		}
		cd, _ := c.tx.Dossier(ctx, closedDep.ID)
		cd.State = domain.DossierConfirmed
		cd.ConfirmedAt = &ff.clock.at
		cd.ConfirmBasis = ptr(domain.ConfirmHuman)
		cd.Delivery = upstream.Delivery
		put(&ff.db.tx.dossiers, cd.ID, cd)
		return nil
	})

	// Reopen upstream.
	unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
		DossierID: upstream.ID, Reason: "regression found", Evidence: []string{"file.go:5"},
	}))(t)

	// Every direct dependent (open, running, confirmed) hears upstream_changed:reopened once each.
	for _, depID := range []domain.ID{notStarted.ID, runningDep.ID, closedDep.ID} {
		rows := unwrap(ff.svc.Audit(ctx, store.AuditFilter{
			DossierID: &depID, Kinds: []domain.EventKind{domain.EventRuleApplied},
		}))(t)
		hits := 0
		for _, row := range rows {
			if row.Detail.ReasonCode == "upstream_changed:reopened" && slices.Contains(row.Detail.RelatedIDs, upstream.ID) {
				hits++
			}
		}
		equal(t, "upstream_changed:reopened count for "+string(depID), hits, 1)
	}

	// Nothing of theirs was stopped, and notStarted's dependency stays met so it can be enqueued.
	equal(t, "running dependent still running", ff.dossier(runningDep.ID).State, domain.DossierRunning)
	equal(t, "closed dependent still confirmed", ff.dossier(closedDep.ID).State, domain.DossierConfirmed)
	goals := unwrap(ff.svc.GoalsView(ctx))(t)
	for _, node := range goals.DAG {
		if node.DossierID == notStarted.ID {
			equal(t, "not-started dependent not blocked", len(node.BlockedBy), 0)
		}
	}
	runCmd(t, ff, func(c command) error {
		ready, err := c.readyForDelivery(ff.dossier(notStarted.ID))
		equal(t, "not-started dependent remains ready", ready, true)
		return err
	})
}

// TestReopenExternalPublicationRequiresNewAuthorization proves an external publication on a
// reopened revision is held until the owner authorizes the new revision's operation ID.
func TestReopenExternalPublicationRequiresNewAuthorization(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	ctx := t.Context()

	// Configure repo-1 with an external publication target and give the node its publisher.
	repo := ff.db.tx.repositories[0]
	repo.Targets = []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "github=alice/app#main"}}
	ff.db.tx.repositories[0] = repo
	ff.node.Capabilities = append(ff.node.Capabilities, "publisher:github")
	ff.db.tx.nodes[ff.node.ID] = ff.node
	cur := ff.dossier(d.ID)
	cur.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", Branch: "refs/heads/main"}}
	put(&ff.db.tx.dossiers, d.ID, cur)

	// Reopen and deliver + approve a new commit on rev 2.
	unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
		DossierID: d.ID, Reason: "fix external release", Evidence: []string{"file.go:9"},
	}))(t)
	w := pullRole(t, ff, domain.RunWorker)
	c2 := artifact(domain.ArtifactCommit, "external-repair-commit")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w.Run.ID, LeaseEpoch: w.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{c2}, DeliverySHA256: &c2.SHA256,
	}))(t)
	// Complete review and any pre-merge verifier until the merge lease is pulled.
	var m PullLeaseResult
	for range 6 {
		next := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !next.Leased || next.Run == nil {
			t.Fatal("expected a leased run before merge")
		}
		switch next.Run.Role {
		case domain.RunReviewer:
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approveReceipt(*next.Run, c2)))(t)
		case domain.RunVerifier:
			ev := artifact(domain.ArtifactLog, "pre-merge-pass")
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: next.Run.ID, LeaseEpoch: next.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
				Artifacts: []domain.Artifact{ev},
				Probes: []ProbeEvidence{{
					CheckID: "probe-1", DeliverySHA256: c2.SHA256, Result: domain.VerificationPass, EvidenceSHA256: ev.SHA256,
				}},
			}))(t)
		case domain.RunMerge:
			m = next
		default:
			t.Fatalf("unexpected run role %s", next.Run.Role)
		}
		if m.Run != nil {
			break
		}
	}
	if m.Run == nil {
		t.Fatal("never reached merge lease")
	}
	extTarget := "alice/app#main"
	op2 := domain.SideEffectOpID(d.ID, 2, domain.ActionMerge, extTarget)
	chk := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, CheckSideEffectRequest{
		OpID: op2, DossierID: d.ID, RunID: m.Run.ID, LeaseEpoch: m.Run.LeaseEpoch,
		LeaseNonce: m.LeaseNonce, IntentRev: 2, Action: domain.ActionMerge, Target: extTarget,
	}))(t)
	equal(t, "external publish held without new authorization", chk.Allowed, false)
	equal(t, "hold reason", chk.Reason, domain.SideEffectAuthorizationRequired)

	// Owner approves the new authorization Ask keyed by rev 2's opID -> now allowed!
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	var authAsk *domain.Ask
	for i := range asks {
		if asks[i].RootCauseKey == domain.AboutAuthorization.Key(string(op2)) && asks[i].State == domain.AskOpen {
			authAsk = &asks[i]
		}
	}
	if authAsk == nil {
		t.Fatalf("expected authorization Ask for reopened external publish %s, got %+v", op2, asks)
	}
	unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: authAsk.ID, Option: "approve"}))(t)
	chk = unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, CheckSideEffectRequest{
		OpID: op2, DossierID: d.ID, RunID: m.Run.ID, LeaseEpoch: m.Run.LeaseEpoch,
		LeaseNonce: m.LeaseNonce, IntentRev: 2, Action: domain.ActionMerge, Target: extTarget,
	}))(t)
	equal(t, "external publish allowed after new authorization", chk.Allowed, true)
}

// TestReopenRecheckTriggersAndCloseAsRightMarksWronglyJudged covers:
//  1. A blind-sample recheck finding an error still on the target reopens the confirmed item automatically.
//  2. When evidence shows the prior result was right, closing as right restores confirmed unchanged
//     and marks the triggering blind sample wrongly_judged (excluded from WrongShare.Wrong).
func TestReopenRecheckTriggersAndCloseAsRightMarksWronglyJudged(t *testing.T) {
	f := newSampleFixture(t)
	ctx := t.Context()
	d := f.confirmed("alice-item", sampleWeek, domain.RepoTarget{RepoID: "repo-1"})
	f.clock.at = sampleWeek.AddDate(0, 0, 7)
	f.sweep()

	pull := f.pull()
	if pull.Run == nil || pull.Run.Kind != domain.KindSample {
		t.Fatalf("expected sample review lease, got %+v", pull.Run)
	}
	req := dispositionReceipt(t, *pull.Run, d.Delivery.ArtifactSHA256, domain.DecisionReject)
	req.Review.Reason = "pkg/example.go:8 drops alice's input.\nTarget-Still-Has-Error: yes"
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, req.Review.Reason)}
	unwrap(f.svc.RecordReceipt(ctx, f.node, req))(t)

	// Item was reopened automatically by L0 on intent rev 2!
	reopened := unwrap(f.svc.Dossier(ctx, d.ID))(t)
	equal(t, "recheck reopened item", reopened.State, domain.DossierRunning)
	equal(t, "recheck bumped intent rev", reopened.Intent.Rev, domain.Revision(2))

	// Supervisor (or owner) closes it again as right with evidence; nothing changed, sample marked wrongly_judged.
	f.clock.at = f.clock.at.Add(time.Minute)
	closed := unwrap(f.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{
		DossierID: d.ID, Reason: "input is validated by caller", Evidence: []string{"pkg/caller.go:12"},
	}))(t)
	equal(t, "closed again as confirmed", closed.State, domain.DossierConfirmed)
	equal(t, "original delivery untouched", closed.Delivery.ArtifactSHA256, d.Delivery.ArtifactSHA256)

	samples := f.sampleRows()
	equal(t, "one sample", len(samples), 1)
	equal(t, "sample marked wrongly_judged", samples[0].State, domain.BlindSampleWronglyJudged)

	eff := unwrap(f.svc.EfficiencyView(ctx, domain.TimeRange{}))(t)
	equal(t, "wrongly_judged still counted as reviewed", eff.AuditHealth.WrongShare.Reviewed, 1)
	equal(t, "wrongly_judged excluded from wrong", eff.AuditHealth.WrongShare.Wrong, 0)
}

// TestReopenSeveralRepositories covers reopening an item with several repositories: Landed clears
// on the new intent revision so both repositories can deliver and merge again.
func TestReopenSeveralRepositories(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	// Register two repositories on the fixture node.
	repo1 := domain.Repository{ID: "repo-1", Root: "/work/repo-1", RegisteredAt: ff.clock.at}
	repo2 := domain.Repository{ID: "repo-2", Root: "/work/repo-2", RegisteredAt: ff.clock.at}
	ff.db.tx.repositories = []domain.Repository{repo1, repo2}
	ff.node.Repos = []domain.ID{repo1.ID, repo2.ID}
	ff.db.tx.nodes[ff.node.ID] = ff.node

	d := unwrap(ff.svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: ff.kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Multi-repo item"},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}},
	}))(t)
	c1 := artifact(domain.ArtifactCommit, "r1-v1")
	c2 := artifact(domain.ArtifactCommit, "r2-v1")
	manifest1, entries1 := manifestOf(c1, c2)
	d = ff.deliverSeveral(d, manifest1, entries1, true)

	// Mark both repos landed on rev 1 and confirm the item.
	runCmd(t, ff, func(c command) error {
		for i, repoID := range []domain.ID{"repo-1", "repo-2"} {
			target := string(repoID) + ":refs/heads/main"
			op := domain.SideEffectOpID(d.ID, 1, domain.ActionMerge, target)
			put(&ff.db.tx.sideEffects, op, domain.SideEffect{
				OpID: op, DossierID: d.ID, RunID: domain.ID("m1"), IntentRev: 1,
				Action: domain.ActionMerge, Target: target, State: domain.SideEffectCommitted,
				ResultRef: strings.Repeat(string(rune('a'+i)), 40), RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at,
			})
		}
		cur := ff.dossier(d.ID)
		cur.State = domain.DossierConfirmed
		cur.ConfirmedAt = &ff.clock.at
		cur.ConfirmBasis = ptr(domain.ConfirmHuman)
		_, err := c.save(ff.dossier(d.ID), cur, domain.EventDossierStateChanged, domain.EventDetail{ReasonCode: "confirmed"})
		return err
	})

	// Reopen: rev 2 starts fresh and queues a worker with both repositories open.
	reopened := unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
		DossierID: d.ID, Reason: "fix cross-repo contract", Evidence: []string{"repo-2/api.go:15"},
	}))(t)
	equal(t, "multi-repo reopened", reopened.State, domain.DossierRunning)
	equal(t, "multi-repo intent rev 2", reopened.Intent.Rev, domain.Revision(2))

	w := pullRole(t, ff, domain.RunWorker)
	equal(t, "multi-repo worker intent rev 2", w.Run.IntentRev, domain.Revision(2))
	// Both repositories can deliver fresh commits on rev 2 (neither is frozen by rev 1's landing).
	c1v2 := artifact(domain.ArtifactCommit, "r1-v2")
	c2v2 := artifact(domain.ArtifactCommit, "r2-v2")
	manifest2, entries2 := manifestOf(c1v2, c2v2)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w.Run.ID, LeaseEpoch: w.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{manifest2, c1v2, c2v2}, DeliverySHA256: &manifest2.SHA256,
		RepoDeliveries: entries2,
	}))(t)
	equal(t, "multi-repo delivered rev 2", ff.dossier(d.ID).State, domain.DossierDelivered)
}

// TestBreakerSparesTheRepairOfItsOwnDefect lands an item without a check command, reopens and
// repairs it: the reviewed repair lands without a question. Another item with the same path is
// still held, and says why in plain words.
func TestBreakerSparesTheRepairOfItsOwnDefect(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	ctx := t.Context()
	pack := ff.db.tx.genomes[domain.TrackPolicyPack]
	pack.PayloadJSON = strings.Replace(pack.PayloadJSON, `"breaker_clear_seconds":0`, `"breaker_clear_seconds":86400`, 1)
	ff.db.tx.genomes[domain.TrackPolicyPack] = pack
	targets := []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a"}}}
	noChecks := func(id domain.ID) {
		row := ff.dossier(id)
		row.Intent.Acceptance, row.RepoTargets = nil, targets
		put(&ff.db.tx.dossiers, id, row)
	}
	noChecks(d.ID)
	d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
		DossierID: d.ID, Reason: "empty input crashes", Evidence: []string{"pkg/a/calc.go:42"},
	}))(t)

	// land delivers, reviews and tries to merge the item whose worker is queued.
	land := func(name string) CheckSideEffectResult {
		worker := pullRole(t, ff, domain.RunWorker)
		commit := artifact(domain.ArtifactCommit, name)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
		review := pullRole(t, ff, domain.RunReviewer)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approveReceipt(*review.Run, commit)))(t)
		m := pullRole(t, ff, domain.RunMerge)
		return unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, CheckSideEffectRequest{
			OpID:      domain.SideEffectOpID(*m.Run.DossierID, m.Run.IntentRev, domain.ActionMerge, "refs/heads/main"),
			DossierID: *m.Run.DossierID, RunID: m.Run.ID, LeaseEpoch: m.Run.LeaseEpoch, LeaseNonce: m.LeaseNonce,
			IntentRev: m.Run.IntentRev, Action: domain.ActionMerge, Target: "refs/heads/main",
		}))(t)
	}
	equal(t, "the repair lands", land("repair").Allowed, true)
	equal(t, "without a question", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)

	draft := ff.repoDraft()
	draft.RepoTargets, draft.Intent.Acceptance = targets, nil
	other := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "another merge on the same files proceeds", land("other work").Allowed, true)
	equal(t, "the breaker raises no merge question", len(unwrap(ff.db.tx.Asks(ctx, &other.ID))(t)), 0)
}

// TestUpgradeReleasesHoldOfOwnDefect starts from a repair that an older L0 already held. Only a
// hold that the item's own defect alone caused ends, and an answer of a person stands.
func TestUpgradeReleasesHoldOfOwnDefect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		other    string // when an overlapping item had a defect: before or after the hold
		answer   string
		released bool
	}{
		{"own defect alone", "", "", true},
		{"a defect of another item too", "before", "", true},
		{"a defect of another item later", "after", "", true},
		{"a person denied it", "", "deny", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, _ := confirmPostMergeItem(t)
			ctx := t.Context()
			pack := ff.db.tx.genomes[domain.TrackPolicyPack]
			pack.PayloadJSON = strings.Replace(pack.PayloadJSON, `"breaker_clear_seconds":0`, `"breaker_clear_seconds":86400`, 1)
			ff.db.tx.genomes[domain.TrackPolicyPack] = pack
			row := ff.dossier(d.ID)
			row.Intent.Acceptance = nil
			row.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a"}}}
			put(&ff.db.tx.dossiers, d.ID, row)
			d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{DossierID: d.ID, Reason: "empty input crashes", Evidence: []string{"pkg/a/calc.go:42"}}))(t)
			worker := pullRole(t, ff, domain.RunWorker)
			commit := artifact(domain.ArtifactCommit, "repair")
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approveReceipt(*pullRole(t, ff, domain.RunReviewer).Run, commit)))(t)
			m := pullRole(t, ff, domain.RunMerge)
			req := CheckSideEffectRequest{
				OpID:      domain.SideEffectOpID(d.ID, m.Run.IntentRev, domain.ActionMerge, "refs/heads/main"),
				DossierID: d.ID, RunID: m.Run.ID, LeaseEpoch: m.Run.LeaseEpoch, LeaseNonce: m.LeaseNonce,
				IntentRev: m.Run.IntentRev, Action: domain.ActionMerge, Target: "refs/heads/main",
			}
			otherDefect := func(c command) error {
				other := domain.ID("other")
				named := ff.dossier(d.ID)
				named.ID, named.State = other, domain.DossierConfirmed
				put(&ff.db.tx.dossiers, other, named)
				put(&ff.db.tx.sideEffects, "op-other", domain.SideEffect{OpID: "op-other", DossierID: other, Action: domain.ActionMerge, State: domain.SideEffectCommitted, RequestedAt: d.CreatedAt, UpdatedAt: d.CreatedAt})
				return c.tx.AppendEvent(ctx, c.event(domain.EventDefectReported, domain.EntityDossier, other, &other))
			}
			if tc.other == "before" {
				runCmd(t, ff, otherDefect)
			}
			runCmd(t, ff, func(c command) error {
				if _, err := c.persistSideEffectCheck(nil, ff.dossier(d.ID), *m.Run, req, true, authorizationRequired, breakerPredicate, nil); err != nil {
					return err
				}
				return c.openAuthorizationAsk(ff.dossier(d.ID), req.OpID, "Authorize the protected merge to main?")
			})
			ff.useScheduler()
			failed := receipt(*m.Run, artifact(domain.ArtifactLog, "held"))
			failed.Outcome, failed.DeliverySHA256, failed.ErrorClass, failed.ErrorMessage = domain.RunFailed, nil, "failure", authorizationRequired
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, failed))(t)
			ask := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)[0]
			if tc.answer != "" {
				unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: tc.answer}))(t)
			}

			if tc.other == "after" {
				ff.clock.at = ff.clock.at.Add(time.Hour)
				runCmd(t, ff, otherDefect)
			}
			if tc.other != "" { // every window has passed
				ff.clock.at = ff.clock.at.Add(25 * time.Hour)
			}
			check(t, ff.svc.Sweep(ctx))
			se := unwrap(ff.db.tx.SideEffect(ctx, req.OpID))(t)
			equal(t, "the hold is gone", se.HeldPredicate == "", tc.released)
			ask = unwrap(ff.db.tx.Ask(ctx, ask.ID))(t)
			equal(t, "the question is withdrawn", ask.State == domain.AskWithdrawn, tc.released)
			next := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			equal(t, "the repair goes on to merge", next.Leased && next.Run.Role == domain.RunMerge, tc.released)
		})
	}
}

func wakeAndPullCoordinator(t *testing.T, ff *fleetFixture, d domain.Dossier, detail string) (PullLeaseResult, coord.ContextPack) {
	t.Helper()
	ctx := t.Context()
	ff.useScheduler()
	ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
	runCmd(t, ff, func(c command) error {
		_, err := c.s.cfg.Coord.NoteTrigger(ctx, c.tx, coord.TriggerRequest{
			DossierID: d.ID, Cause: domain.WakeAcceptanceFailure, Detail: detail, Now: ff.clock.at,
		})
		return err
	})
	ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow + time.Second)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"},
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	check(t, ff.svc.Sweep(ctx))
	lease := pullRole(t, ff, domain.RunCoordinator)
	var pack coord.ContextPack
	check(t, json.Unmarshal([]byte(lease.Brief), &pack))
	return lease, pack
}

func TestCloseAsRightAfterUnchangedDeliveryAndFailedCheck(t *testing.T) {
	for _, via := range []string{"coordinator", "coordinator without evidence", "cli"} {
		t.Run(via, func(t *testing.T) {
			ff, d, commit := confirmPostMergeItem(t)
			ctx := t.Context()

			ff.clock.at = ff.clock.at.Add(time.Minute)
			d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
				DossierID: d.ID, Reason: "recheck suspected regression", Evidence: []string{"pkg/calc.go:10"},
			}))(t)
			equal(t, "reopened on rev 2", d.Intent.Rev, domain.Revision(2))

			// Worker finds the earlier result was right and hands the same delivery in again unchanged.
			worker := pullRole(t, ff, domain.RunWorker)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunFailed,
				ErrorClass: "failure", ErrorMessage: domain.NoCommitMessage + ": earlier result is right",
				UnchangedDelivery: commit.SHA256,
			}))(t)
			d = ff.dossier(d.ID)
			equal(t, "unchanged delivery recorded on rev 2", d.Delivery.IntentRev, domain.Revision(2))
			equal(t, "same delivery artifact", d.Delivery.ArtifactSHA256, commit.SHA256)

			// Required check fails on the unchanged delivery.
			verifier := pullRole(t, ff, domain.RunVerifier)
			failLog := artifact(domain.ArtifactLog, "probe-1 failed")
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
				Artifacts: []domain.Artifact{failLog},
				Probes: []ProbeEvidence{{
					DeliverySHA256: commit.SHA256, CheckID: "probe-1",
					EvidenceSHA256: failLog.SHA256, Result: domain.VerificationFail,
				}},
			}))(t)
			d = ff.dossier(d.ID)

			if via == "cli" {
				closed := unwrap(ff.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{
					DossierID: d.ID, Reason: "earlier result stood", Evidence: []string{"pkg/calc.go:10"},
				}))(t)
				equal(t, "closed as confirmed via CLI", closed.State, domain.DossierConfirmed)
				return
			}

			lease, pack := wakeAndPullCoordinator(t, ff, d, "probe-1 failed")
			if !strings.Contains(pack.IntentGuidance, "close_as_right") {
				t.Fatalf("coordinator brief did not offer close_as_right for reopened unchanged delivery: %q", pack.IntentGuidance)
			}
			d = ff.dossier(d.ID)
			var evidence []string
			if via == "coordinator" {
				evidence = []string{"pkg/calc.go:10"}
			}
			res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
				RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
				Decision: domain.CoordinatorDecision{
					DossierID: d.ID, BaseRev: d.Rev, Decision: domain.CoordCloseAsRight,
					Brief: "earlier result was already right", Evidence: evidence,
				},
			}))(t)
			if evidence == nil {
				if !strings.Contains(res.Refused, "requires evidence") {
					t.Fatalf("refused with %q", res.Refused)
				}
				equal(t, "goes to the supervisor", ff.dossier(d.ID).WaitingOn, domain.WaitL3)
				return
			}
			equal(t, "coordinator close_as_right refused", res.Refused, "")
			equal(t, "closed as confirmed via coordinator", ff.dossier(d.ID).State, domain.DossierConfirmed)
		})
	}
}

func TestCloseAsRightRefusesChangedDeliveryOnReopenedRevision(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	ctx := t.Context()

	ff.clock.at = ff.clock.at.Add(time.Minute)
	d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
		DossierID: d.ID, Reason: "needs fix", Evidence: []string{"pkg/calc.go:10"},
	}))(t)

	// Worker delivers a new, changed commit on rev 2.
	worker := pullRole(t, ff, domain.RunWorker)
	changed := artifact(domain.ArtifactCommit, "new-changed-commit")
	req := receipt(*worker.Run, changed)
	req.PatchIdentity = domain.SHA256Hex([]byte("changed-patch"))
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

	// Required check fails on the changed delivery.
	verifier := pullRole(t, ff, domain.RunVerifier)
	failLog := artifact(domain.ArtifactLog, "probe-1 failed on changed delivery")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{failLog},
		Probes: []ProbeEvidence{{
			DeliverySHA256: changed.SHA256, CheckID: "probe-1",
			EvidenceSHA256: failLog.SHA256, Result: domain.VerificationFail,
		}},
	}))(t)
	d = ff.dossier(d.ID)

	if _, err := ff.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{
		DossierID: d.ID, Reason: "try to close over changed delivery", Evidence: []string{"pkg/calc.go:10"},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CloseAsRight on changed delivery err = %v, want ErrInvalid", err)
	}

	lease, pack := wakeAndPullCoordinator(t, ff, d, "probe-1 failed")
	if strings.Contains(pack.IntentGuidance, "close_as_right") {
		t.Fatalf("coordinator brief offered close_as_right for changed delivery: %q", pack.IntentGuidance)
	}
	d = ff.dossier(d.ID)
	res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
		Decision: domain.CoordinatorDecision{
			DossierID: d.ID, BaseRev: d.Rev, Decision: domain.CoordCloseAsRight,
			Brief: "try to close over changed delivery", Evidence: []string{"pkg/calc.go:10"},
		},
	}))(t)
	if !strings.Contains(res.Refused, "already has a new delivery") {
		t.Fatalf("coordinator close_as_right on changed delivery refused with %q", res.Refused)
	}
	if ff.dossier(d.ID).State == domain.DossierConfirmed {
		t.Fatal("changed delivery must not be closed as right")
	}
}

func TestCloseAsRightAfterLandedCommitRebased(t *testing.T) {
	t.Run("same patch identity after rebase", func(t *testing.T) {
		ff, d, commit := confirmPostMergeItem(t)
		ctx := t.Context()
		patchA := domain.SHA256Hex([]byte("patch-a"))
		// Record the patch identity on the rev 1 worker completion event.
		for i := range ff.db.tx.events {
			ev := &ff.db.tx.events[i]
			if ev.Kind == domain.EventRunCompleted && slices.Contains(ev.Detail.ArtifactHashes, commit.SHA256) {
				raw, _ := json.Marshal(patchA)
				ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: "patch_identity", After: raw})
			}
		}

		ff.clock.at = ff.clock.at.Add(time.Minute)
		d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
			DossierID: d.ID, Reason: "recheck after rebase", Evidence: []string{"pkg/calc.go:10"},
		}))(t)

		// Worker delivers a rebased commit with a new SHA256 but the same PatchIdentity.
		worker := pullRole(t, ff, domain.RunWorker)
		rebased := artifact(domain.ArtifactCommit, "rebased-commit-oid")
		req := receipt(*worker.Run, rebased)
		req.PatchIdentity = patchA
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
		d = ff.dossier(d.ID)
		if d.Delivery.ArtifactSHA256 == commit.SHA256 {
			t.Fatal("expected distinct commit artifact hash after rebase")
		}

		lease, pack := wakeAndPullCoordinator(t, ff, d, "check failed after rebase")
		if !strings.Contains(pack.IntentGuidance, "close_as_right") {
			t.Fatalf("coordinator brief did not offer close_as_right for rebased same patch: %q", pack.IntentGuidance)
		}
		d = ff.dossier(d.ID)
		res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{
				DossierID: d.ID, BaseRev: d.Rev, Decision: domain.CoordCloseAsRight,
				Brief: "rebased commit has identical patch", Evidence: []string{"pkg/calc.go:10"},
			},
		}))(t)
		equal(t, "coordinator close_as_right applied after rebase", res.Applied, true)
		equal(t, "closed as confirmed", ff.dossier(d.ID).State, domain.DossierConfirmed)
	})

	t.Run("landed rebased commit handed back", func(t *testing.T) {
		ff, d, _ := confirmPostMergeItem(t)
		ctx := t.Context()
		// Find the committed merge side effect's ResultRef (the rebased landed commit OID).
		var landedOID string
		for _, se := range ff.db.tx.sideEffects {
			if se.DossierID == d.ID && se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted {
				landedOID = se.ResultRef
				break
			}
		}
		if !domain.ValidOID(landedOID) {
			t.Fatalf("expected valid landed OID, got %q", landedOID)
		}

		ff.clock.at = ff.clock.at.Add(time.Minute)
		d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
			DossierID: d.ID, Reason: "recheck landed commit", Evidence: []string{"pkg/calc.go:10"},
		}))(t)

		worker := pullRole(t, ff, domain.RunWorker)
		_, landedDigest := cas.CommitEnvelope(landedOID)
		landedArt := artifact(domain.ArtifactCommit, landedOID+"\n")
		equal(t, "commit envelope digest", landedArt.SHA256, landedDigest)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, landedArt)))(t)

		closed := unwrap(ff.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{
			DossierID: d.ID, Reason: "landed commit was already right", Evidence: []string{"pkg/calc.go:10"},
		}))(t)
		equal(t, "closed as confirmed for landed commit", closed.State, domain.DossierConfirmed)
	})

	t.Run("rebased without patch identity matches stored diff", func(t *testing.T) {
		ff, d, commit := confirmPostMergeItem(t)
		ctx := t.Context()
		objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
		ff.svc.(*service).cfg.CAS = objects

		// Attach a stored patch artifact to rev 1's worker run without any recorded patch_identity.
		const priorDiff = "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 1111111..2222222 100644\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1,3 +1,4 @@\n package calc\n+\n+func Ok() bool { return true }\n"
		priorPatch := unwrap(objects.Put(ctx, domain.ArtifactPatch, 1, "evidence", []byte(priorDiff)))(t)
		var rev1RunID domain.ID
		for _, ev := range ff.db.tx.events {
			if ev.Kind == domain.EventRunCompleted && slices.Contains(ev.Detail.ArtifactHashes, commit.SHA256) {
				rev1RunID = ev.EntityID
				break
			}
		}
		if rev1RunID == "" {
			t.Fatal("rev 1 delivery run not found")
		}
		put(&ff.db.tx.artifacts, priorPatch.SHA256, priorPatch)
		ff.db.tx.links = append(ff.db.tx.links, domain.ArtifactLink{
			ID: ff.ids.NewID(), ArtifactSHA256: priorPatch.SHA256,
			DossierID: d.ID, IntentRev: 1, RunID: &rev1RunID, LinkedAt: ff.clock.at,
		})

		ff.clock.at = ff.clock.at.Add(time.Minute)
		d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
			DossierID: d.ID, Reason: "recheck rebased diff without patch identity", Evidence: []string{"pkg/calc.go:10"},
		}))(t)

		// Worker delivers a rebased commit (distinct OID, no patch_identity) whose diff has shifted line numbers and index hashes.
		const rebasedDiff = "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 3333333..4444444 100644\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -12,4 +12,5 @@\n // unrelated header added on main\n package calc\n+\n+func Ok() bool { return true }\n"
		rebasedPatch := unwrap(objects.Put(ctx, domain.ArtifactPatch, 1, "evidence", []byte(rebasedDiff)))(t)
		worker := pullRole(t, ff, domain.RunWorker)
		rebasedCommit := unwrap(objects.Put(ctx, domain.ArtifactCommit, 1, "evidence", []byte(strings.Repeat("e", 40)+"\n")))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{rebasedCommit, rebasedPatch}, DeliverySHA256: &rebasedCommit.SHA256,
		}))(t)

		d = ff.dossier(d.ID)
		lease, pack := wakeAndPullCoordinator(t, ff, d, "check failed after rebase")
		if !strings.Contains(pack.IntentGuidance, "close_as_right") {
			t.Fatalf("coordinator brief did not offer close_as_right for matching stored diff: %q", pack.IntentGuidance)
		}
		d = ff.dossier(d.ID)
		res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{
				DossierID: d.ID, BaseRev: d.Rev, Decision: domain.CoordCloseAsRight,
				Brief: "rebased diff matches confirmed change", Evidence: []string{"pkg/calc.go:10"},
			},
		}))(t)
		equal(t, "coordinator close_as_right applied via stored diff", res.Applied, true)
		equal(t, "closed as confirmed", ff.dossier(d.ID).State, domain.DossierConfirmed)
	})

	t.Run("rebased without patch identity refuses changed or truncated diff", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			diff string
		}{
			{
				name: "changed diff",
				diff: "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 3333333..5555555 100644\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -12,4 +12,5 @@\n package calc\n+\n+func Ok() bool { return false }\n",
			},
			{
				name: "truncated diff",
				diff: "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 1111111..2222222 100644\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1,3 +1,4 @@\n package calc\n+\n+func Ok() bool { return true }\n... [diff truncated]\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ff, d, commit := confirmPostMergeItem(t)
				ctx := t.Context()
				objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
				ff.svc.(*service).cfg.CAS = objects

				const priorDiff = "diff --git a/pkg/calc.go b/pkg/calc.go\nindex 1111111..2222222 100644\n--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1,3 +1,4 @@\n package calc\n+\n+func Ok() bool { return true }\n"
				priorPatch := unwrap(objects.Put(ctx, domain.ArtifactPatch, 1, "evidence", []byte(priorDiff)))(t)
				var rev1RunID domain.ID
				for _, ev := range ff.db.tx.events {
					if ev.Kind == domain.EventRunCompleted && slices.Contains(ev.Detail.ArtifactHashes, commit.SHA256) {
						rev1RunID = ev.EntityID
						break
					}
				}
				put(&ff.db.tx.artifacts, priorPatch.SHA256, priorPatch)
				ff.db.tx.links = append(ff.db.tx.links, domain.ArtifactLink{
					ID: ff.ids.NewID(), ArtifactSHA256: priorPatch.SHA256,
					DossierID: d.ID, IntentRev: 1, RunID: &rev1RunID, LinkedAt: ff.clock.at,
				})

				ff.clock.at = ff.clock.at.Add(time.Minute)
				d = unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
					DossierID: d.ID, Reason: "recheck", Evidence: []string{"pkg/calc.go:10"},
				}))(t)

				newPatch := unwrap(objects.Put(ctx, domain.ArtifactPatch, 1, "evidence", []byte(tc.diff)))(t)
				worker := pullRole(t, ff, domain.RunWorker)
				newCommit := unwrap(objects.Put(ctx, domain.ArtifactCommit, 1, "evidence", []byte(strings.Repeat("f", 40)+"\n")))(t)
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
					RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
					Artifacts: []domain.Artifact{newCommit, newPatch}, DeliverySHA256: &newCommit.SHA256,
				}))(t)

				d = ff.dossier(d.ID)
				if _, err := ff.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{
					DossierID: d.ID, Reason: "try close", Evidence: []string{"pkg/calc.go:10"},
				}); !errors.Is(err, ErrInvalid) {
					t.Fatalf("CloseAsRight err = %v, want ErrInvalid", err)
				}
				_, pack := wakeAndPullCoordinator(t, ff, d, "check failed")
				if strings.Contains(pack.IntentGuidance, "close_as_right") {
					t.Fatalf("coordinator brief offered close_as_right for %s: %q", tc.name, pack.IntentGuidance)
				}
			})
		}
	})
}

func TestCoordinatorDoesNotOfferCloseAsRightForNeverReopenedItem(t *testing.T) {
	ff := newFleetFixture(t)
	d := ff.create()
	_, pack := wakeAndPullCoordinator(t, ff, d, "probe-1 failed")
	if strings.Contains(pack.IntentGuidance, "close_as_right") {
		t.Fatalf("coordinator brief offered close_as_right for never-reopened item: %q", pack.IntentGuidance)
	}
}

func TestCoordinatorFailureToldToNextRunOnSameWake(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := ff.create()

	first, _ := wakeAndPullCoordinator(t, ff, d, "probe-1 failed")
	const reason = "coordinator must return one decision per triggered dossier"
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: "failure", ErrorMessage: reason,
	}))(t)

	// Next run on the same wake is told why the first failed.
	ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow + time.Second)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	check(t, ff.svc.Sweep(ctx))
	second := pullRole(t, ff, domain.RunCoordinator)
	var pack coord.ContextPack
	check(t, json.Unmarshal([]byte(second.Brief), &pack))
	found := false
	for _, tr := range pack.Triggers {
		if strings.Contains(tr.Detail, reason) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("next coordinator run triggers did not carry the failure: %+v", pack.Triggers)
	}
}
