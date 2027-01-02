package integration

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// ruleFleet is a fleet of two nodes that could both take the one item with a required check.
type ruleFleet struct {
	*fleet
	d domain.Dossier
}

const alice, bob = domain.ID("node-alice"), domain.ID("node-bob")

func newRuleFleet(t *testing.T) ruleFleet {
	t.Helper()
	f := ruleFleet{fleet: newFleet(t)}
	f.setCap(1000)
	g, _, _ := protectableRepo(t)
	repo := f.registerRepo(g)
	for _, node := range []domain.ID{alice, bob} {
		f.registerNode(node, []domain.ID{repo.ID})
		f.reportProbe(node, "pool-"+string(node), 8, true, "", nil)
		f.heartbeat(node, nil)
	}
	f.d = f.openDossier("Change the fixture", []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
		[]domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"delivery.txt"}}}, nil)
	f.sweep()
	return f
}

// restart replaces L0 by a new process on the same ledger.
func (f ruleFleet) restart() {
	f.t.Helper()
	check(f.t, f.db.Close())
	f.db = openTestLedger(f.t, f.path)
	f.configure(kernel.Config{})
}

// lease pulls one run of role on node, or reports that there is none.
func (f ruleFleet) lease(node domain.ID, role domain.RunRole) (kernel.PullLeaseResult, bool) {
	f.t.Helper()
	req := kernel.PullLeaseRequest{NodeID: node}
	if role == domain.RunReviewer {
		if d := f.dossier(f.d.ID); d.Delivery != nil {
			req.Target = &dispatch.AcceptanceTarget{Role: role, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256}
		}
	}
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), req)
	check(f.t, err)
	if res.Leased {
		equal(f.t, "leased role", res.Run.Role, role)
		f.nonces[res.Run.ID] = res.LeaseNonce
	}
	return res, res.Leased
}

func (f ruleFleet) mustLease(node domain.ID, role domain.RunRole) kernel.PullLeaseResult {
	f.t.Helper()
	res, ok := f.lease(node, role)
	if !ok {
		f.t.Fatalf("no %s run for %s", role, node)
	}
	return res
}

const lastMessage = "I need the name of the new flag"

// stop ends a worker run without a delivery receipt, with the commits it left behind.
func (f ruleFleet) stop(node domain.ID, run domain.Run, commits ...domain.Artifact) {
	f.t.Helper()
	f.receipt(node, run, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "failure", ErrorMessage: lastMessage,
		SessionID: "session-alice", ContextTokens: new(int64(1000)), Artifacts: commits, ChangedPaths: []string{"delivery.txt"}})
}

func (f ruleFleet) probe(node domain.ID, result domain.VerificationResult) {
	f.t.Helper()
	d := f.dossier(f.d.ID)
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), kernel.PullLeaseRequest{NodeID: node, Target: &dispatch.AcceptanceTarget{Role: domain.RunVerifier, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256}})
	check(f.t, err)
	if !res.Leased {
		f.t.Fatal("no verifier run")
	}
	run := res.Run
	evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "probe "+string(run.ID))
	f.succeed(node, *run, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
		DeliverySHA256: f.dossier(f.d.ID).Delivery.ArtifactSHA256, CheckID: "probe", EvidenceSHA256: evidence.SHA256, Result: result,
	}}, 0)
}

func (f ruleFleet) rules(id domain.ID) (out []string) {
	f.t.Helper()
	for _, row := range f.audit() {
		if row.Kind == domain.EventRuleApplied && row.EntityID == id {
			out = append(out, row.Detail.ReasonCode)
		}
	}
	return out
}

func (f ruleFleet) wantRules(want ...string) {
	f.t.Helper()
	if got := f.rules(f.d.ID); !slices.Equal(got, want) {
		f.t.Fatalf("rules applied = %q, want %q", got, want)
	}
}

// wake closes the window and returns the coordinator run with the detail of its one trigger.
func (f ruleFleet) wake(node domain.ID) (domain.Run, domain.WakeTrigger) {
	f.t.Helper()
	f.advance(coord.CoalesceWindow)
	f.heartbeat(node, nil)
	f.sweep()
	res := f.mustLease(node, domain.RunCoordinator)
	var pack coord.ContextPack
	check(f.t, json.Unmarshal([]byte(res.Brief), &pack))
	equal(f.t, "triggers", len(pack.Triggers), 1)
	return *res.Run, pack.Triggers[0]
}

func (f ruleFleet) decide(node domain.ID, run domain.Run, decision domain.CoordinatorAction) {
	f.t.Helper()
	res, err := f.l0.ApplyCoordinatorDecision(f.ctx(), nodePrincipal(node), kernel.ApplyCoordinatorDecisionRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
		Decision: domain.CoordinatorDecision{DossierID: f.d.ID, BaseRev: f.dossier(f.d.ID).Rev, Decision: decision, Brief: "Take the other way"},
	})
	check(f.t, err)
	equal(f.t, "decision applied", res.Applied, true)
	f.succeed(node, run, nil, nil, nil, 0)
}

func (f ruleFleet) cancel(actor domain.Principal, id domain.ID) {
	f.t.Helper()
	d := f.dossier(id)
	_, err := f.l0.ApplySteer(f.ctx(), actor, steer.Request{DossierID: id, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel})
	check(f.t, err)
}

func (f ruleFleet) triggers() (out []domain.WakeTrigger) {
	f.view(func(r store.Reader) (err error) { out, err = r.WakeTriggers(f.ctx(), "", false); return err })
	return out
}

func TestStoppedWorkerCommitThatPassesIsTheDelivery(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	worker := f.mustLease(alice, domain.RunWorker).Run
	commit := fixtureArtifact(domain.ArtifactCommit, "left behind")
	f.stop(alice, *worker, commit)
	f.restart()
	f.sweep()
	f.wantRules("worker_stopped:checks_queued")
	for _, run := range f.runs(f.d.ID) {
		if run.Role == domain.RunReviewer && run.EndedAt == nil {
			t.Fatal("the review must wait for the checks")
		}
	}
	if _, ok := f.lease(bob, domain.RunVerifier); ok {
		t.Fatal("only the node with the commit may check it")
	}
	f.probe(alice, domain.VerificationPass)
	d := f.dossier(f.d.ID)
	equal(t, "state", d.State, domain.DossierDelivered)
	equal(t, "delivery", d.Delivery.ArtifactSHA256, commit.SHA256)
	f.approveReview(alice, *f.mustLease(alice, domain.RunReviewer).Run, commit.SHA256, nil)
	if brief := f.mustLease(alice, domain.RunMerge).Brief; !strings.Contains(brief, string(worker.ID)) {
		t.Fatalf("merge brief %q does not name the branch of the stopped run", brief)
	}
	equal(t, "wakes", len(f.triggers()), 0)
}

func TestStoppedWorkerCommitThatFailsResumesTheSession(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	worker := f.mustLease(alice, domain.RunWorker).Run
	f.stop(alice, *worker, fixtureArtifact(domain.ArtifactCommit, "left behind"))
	f.probe(alice, domain.VerificationFail)
	f.restart()
	f.sweep()
	f.wantRules("worker_stopped:checks_queued", "worker_stopped:resumed")
	if _, ok := f.lease(bob, domain.RunWorker); ok {
		t.Fatal("only the node with the commit may continue it")
	}
	next := f.mustLease(alice, domain.RunWorker).Run
	equal(t, "session", next.SessionID, "session-alice")
	equal(t, "continues", next.ResumeRunID, worker.ID)
	for _, want := range []string{"check probe: true", lastMessage} {
		if !strings.Contains(next.ResumeBriefDelta, want) {
			t.Fatalf("brief %q lacks %q", next.ResumeBriefDelta, want)
		}
	}
	// A second commit does not get a second trial.
	f.stop(alice, *next, fixtureArtifact(domain.ArtifactCommit, "left behind again"))
	equal(t, "second stop", f.dossier(f.d.ID).WaitingOn, domain.WaitL2)
}

// The commit a stopped worker left behind lands only after its checks have passed.
func TestStoppedWorkerCommitLandsAfterItsChecks(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	f.stop(alice, *f.mustLease(alice, domain.RunWorker).Run, fixtureArtifact(domain.ArtifactCommit, "left behind"))
	landing := func() bool {
		return slices.ContainsFunc(f.runs(f.d.ID), func(run domain.Run) bool { return run.Role == domain.RunMerge })
	}
	f.restart()
	f.sweep()
	equal(t, "landing before the checks", landing(), false)
	f.probe(alice, domain.VerificationPass)
	equal(t, "landing after the checks", landing(), true)
	equal(t, "not confirmed", f.dossier(f.d.ID).State, domain.DossierDelivered)
}

// The continued worker finds the commit right: its failed check runs once more, on the same node.
func TestStoppedWorkerCommitIsCheckedAgainWithoutChange(t *testing.T) {
	t.Parallel()
	for _, result := range []domain.VerificationResult{domain.VerificationPass, domain.VerificationFail} {
		t.Run(string(result), func(t *testing.T) {
			t.Parallel()
			f := newRuleFleet(t)
			commit := fixtureArtifact(domain.ArtifactCommit, "left behind")
			f.stop(alice, *f.mustLease(alice, domain.RunWorker).Run, commit)
			f.probe(alice, domain.VerificationFail)
			const answer = "the check is wrong"
			f.receipt(alice, *f.mustLease(alice, domain.RunWorker).Run, kernel.RunReceipt{Outcome: domain.RunFailed,
				ErrorClass: "failure", ErrorMessage: domain.NoCommitMessage + ": " + answer, SessionID: "session-alice",
				UnchangedDelivery: commit.SHA256})
			f.restart()
			f.sweep()
			equal(t, "delivery stands again", f.dossier(f.d.ID).State, domain.DossierDelivered)
			f.probe(alice, result)
			d := f.dossier(f.d.ID)
			equal(t, "delivery", d.Delivery.ArtifactSHA256, commit.SHA256)
			if result == domain.VerificationPass {
				f.mustLease(alice, domain.RunReviewer)
				return
			}
			equal(t, "the item stops", d.State, domain.DossierRunning)
			equal(t, "no rework budget spent", domain.ReworkAttempts(d), 0)
			equal(t, "waits on L2", d.WaitingOn, domain.WaitL2)
			f.sweep()
			if _, leased := f.lease(alice, domain.RunWorker); leased {
				t.Fatal("another correction started before L2 answered")
			}
			_, trigger := f.wake(alice)
			equal(t, "wake cause", trigger.Cause, domain.WakeWorkerStopped)
			if !strings.Contains(trigger.Detail, answer) {
				t.Fatalf("wake detail %q lacks the unchanged answer", trigger.Detail)
			}
		})
	}
}

func TestSecondStopWakesL2(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	worker := f.mustLease(alice, domain.RunWorker).Run
	f.stop(alice, *worker)
	f.restart()
	f.sweep()
	next := f.mustLease(alice, domain.RunWorker).Run
	equal(t, "session", next.SessionID, "session-alice")
	if !strings.Contains(next.ResumeBriefDelta, lastMessage) {
		t.Fatalf("brief %q lacks the last message", next.ResumeBriefDelta)
	}
	f.stop(alice, *next)
	f.restart()
	f.wantRules("worker_stopped:resumed", "worker_stopped:woke_l2")
	run, trigger := f.wake(alice)
	equal(t, "cause", trigger.Cause, domain.WakeWorkerStopped)
	if !strings.Contains(trigger.Detail, lastMessage) {
		t.Fatalf("detail %q lacks the last message", trigger.Detail)
	}
	f.decide(alice, run, domain.CoordPatch)
	f.sweep()
	if brief := f.mustLease(alice, domain.RunWorker).Brief; !strings.Contains(brief, "Take the other way") {
		t.Fatalf("worker brief %q lacks the decision", brief)
	}
}

func TestStoppedCommitOnLostNodeStartsAgain(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	f.stop(alice, *f.mustLease(alice, domain.RunWorker).Run, fixtureArtifact(domain.ArtifactCommit, "left behind"))
	f.advance(dispatch.LeaseTTL)
	f.heartbeat(bob, nil)
	f.restart()
	f.sweep()
	f.wantRules("worker_stopped:checks_queued", "worker_stopped:restarted", "worker_stopped:woke_l2")
	equal(t, "waiting on", f.dossier(f.d.ID).WaitingOn, domain.WaitL2)
	lease := f.mustLease(bob, domain.RunWorker)
	equal(t, "no session", lease.Run.SessionID, "")
	if !strings.Contains(lease.Brief, lastMessage) {
		t.Fatalf("brief %q lacks the last message", lease.Brief)
	}
	f.sweep()
	equal(t, "handled once", len(f.rules(f.d.ID)), 3)
}

// A node that has the commit but cannot run its checks does not hold the item for ever.
func TestStoppedCommitThatCannotBeCheckedStartsAgain(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	f.stop(alice, *f.mustLease(alice, domain.RunWorker).Run, fixtureArtifact(domain.ArtifactCommit, "left behind"))
	for range 3 {
		f.probe(alice, domain.VerificationInconclusive)
		f.advance(15 * time.Minute)
		f.heartbeat(alice, nil)
		f.heartbeat(bob, nil)
		f.sweep()
	}
	f.wantRules("worker_stopped:checks_queued", "worker_stopped:restarted", "worker_stopped:woke_l2")
	equal(t, "state", f.dossier(f.d.ID).State, domain.DossierRunning)
	f.mustLease(bob, domain.RunWorker)
}

func TestSilentRunAsksItsNode(t *testing.T) {
	t.Parallel()
	for _, gone := range []bool{true, false} {
		t.Run(map[bool]string{true: "dead", false: "alive"}[gone], func(t *testing.T) {
			f := newRuleFleet(t)
			worker := f.mustLease(alice, domain.RunWorker).Run
			lease := domain.LeaseHeartbeat{RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, SessionID: "session-alice", ProcessGone: gone}
			for waited := dispatch.LeaseTTL / 2; waited <= audit.RunSilentAfter; waited += dispatch.LeaseTTL / 2 {
				f.sweep()
				f.advance(dispatch.LeaseTTL / 2)
				f.heartbeat(alice, []domain.LeaseHeartbeat{lease})
				f.heartbeat(bob, nil)
			}
			f.restart()
			f.sweep()
			f.wantRules() // the new process has not heard from the node yet
			f.heartbeat(alice, []domain.LeaseHeartbeat{lease})
			f.sweep()
			f.sweep()
			if gone {
				runs := f.runs(f.d.ID)
				old := runs[slices.IndexFunc(runs, func(r domain.Run) bool { return r.ID == worker.ID })]
				equal(t, "outcome", *old.Outcome, domain.RunLeaseLost)
				lease := f.mustLease(alice, domain.RunWorker)
				equal(t, "continues", lease.Run.ResumeRunID, worker.ID)
				equal(t, "fresh session", lease.Run.SessionID, "")
				equal(t, "transfer reason", lease.Transfer.Reason, "previous run ended for silence")
				equal(t, "wakes", len(f.triggers()), 0)
				return
			}
			f.wantRules("run_silent:woke_l2")
			f.advance(coord.CoalesceWindow)
			f.heartbeat(alice, []domain.LeaseHeartbeat{lease})
			f.sweep()
			f.decide(bob, *f.mustLease(bob, domain.RunCoordinator).Run, domain.CoordPatch)
			next := f.mustLease(alice, domain.RunWorker)
			equal(t, "the decision replaces the silent run", next.Run.ResumeRunID, worker.ID)
			equal(t, "fresh session", next.Run.SessionID, "")
			equal(t, "transfer reason", next.Transfer.Reason, "previous run ended for silence")
		})
	}
}

// A silence wake alone does not mark the run as ended for silence: if the worker reports fresh
// activity and later loses its lease in the ordinary way, the replacement keeps its worktree. The size
// of the lost session is unknown, so a new one starts.
func TestSilentRunRecoveredThenLeaseExpiresKeepsWorktree(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	worker := f.mustLease(alice, domain.RunWorker).Run
	lease := domain.LeaseHeartbeat{RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, SessionID: "session-alice"}
	for waited := dispatch.LeaseTTL / 2; waited <= audit.RunSilentAfter; waited += dispatch.LeaseTTL / 2 {
		f.sweep()
		f.advance(dispatch.LeaseTTL / 2)
		f.heartbeat(alice, []domain.LeaseHeartbeat{lease})
		f.heartbeat(bob, nil)
	}
	f.sweep()
	f.wantRules("run_silent:woke_l2")

	// The worker recovers and reports fresh activity before any coordinator decision.
	f.advance(dispatch.LeaseTTL / 2)
	lease.LastEventAt = f.clock.Now()
	_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(alice), kernel.HeartbeatRequest{
		NodeID: alice, NodeNow: f.clock.Now(), Leases: []domain.LeaseHeartbeat{lease},
	})
	check(t, err)
	f.sweep()

	// Later its lease expires in the ordinary way (node stops heartbeating the lease).
	f.advanceWithSweeps(f.clock.at.Add(dispatch.LeaseTTL + time.Second))
	f.heartbeat(alice, nil)
	f.sweep()
	// The coordinator run of the silence wake is handed out first; then the worker follows.
	f.mustLease(alice, domain.RunCoordinator)
	next := f.mustLease(alice, domain.RunWorker)
	equal(t, "keeps worktree", next.Run.ResumeRunID, worker.ID)
	equal(t, "new session", next.Run.SessionID, "")
	equal(t, "transfer reason", next.Transfer.Reason, "lease_expired")
}

// A worker that finishes its round on an earlier goal can fall silent too: the decision ends it.
func TestSilentRunOnAnEarlierGoalIsReplaced(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	worker := f.mustLease(alice, domain.RunWorker).Run
	d := f.dossier(f.d.ID)
	_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating,
		Scope: domain.SteerGoalAcceptance, Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Another goal"}}})
	check(t, err)
	lease := []domain.LeaseHeartbeat{{RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, SessionID: "session-alice"}}
	for waited := dispatch.LeaseTTL / 2; waited <= audit.RunSilentAfter; waited += dispatch.LeaseTTL / 2 {
		f.sweep()
		f.advance(dispatch.LeaseTTL / 2)
		f.heartbeat(alice, lease)
	}
	f.sweep()
	f.advance(coord.CoalesceWindow)
	f.heartbeat(alice, lease)
	f.sweep()
	f.decide(alice, *f.mustLease(alice, domain.RunCoordinator).Run, domain.CoordPatch)
	next := f.mustLease(alice, domain.RunWorker)
	equal(t, "continues", next.Run.ResumeRunID, worker.ID)
	equal(t, "fresh session", next.Run.SessionID, "")
	for _, want := range []string{"Another goal", "Take the other way"} {
		if !strings.Contains(next.Brief, want) {
			t.Fatalf("brief %q lacks %q", next.Brief, want)
		}
	}
}

func TestSilentRunThatDeliversEndsItsWake(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	worker := f.mustLease(alice, domain.RunWorker).Run
	f.restart()
	for waited := dispatch.LeaseTTL / 2; waited <= audit.RunSilentAfter; waited += dispatch.LeaseTTL / 2 {
		f.sweep()
		f.advance(dispatch.LeaseTTL / 2)
		f.heartbeat(alice, []domain.LeaseHeartbeat{{RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch}})
	}
	f.sweep()
	equal(t, "waiting on", f.dossier(f.d.ID).WaitingOn, domain.WaitL2)
	commit := fixtureArtifact(domain.ArtifactCommit, "late")
	f.succeed(alice, *worker, []domain.Artifact{commit}, &commit.SHA256, nil, 0)
	equal(t, "waiting on", f.dossier(f.d.ID).WaitingOn, domain.WaitNone)
	f.advance(coord.CoalesceWindow)
	f.heartbeat(alice, nil)
	f.sweep()
	if len(f.triggers()) != 0 {
		t.Fatal("the wake must end with the delivery")
	}
	f.probe(alice, domain.VerificationPass)
	f.mustLease(alice, domain.RunReviewer)
}

// land delivers, checks and approves the item and ends its merge run with outcome.
func (f ruleFleet) land(round string, state domain.SideEffectState, tip string) {
	f.t.Helper()
	worker := f.mustLease(alice, domain.RunWorker).Run
	commit := fixtureArtifact(domain.ArtifactCommit, "work "+round)
	f.succeed(alice, *worker, []domain.Artifact{commit}, &commit.SHA256, nil, 0)
	f.probe(alice, domain.VerificationPass)
	f.approveReview(alice, *f.mustLease(alice, domain.RunReviewer).Run, commit.SHA256, nil)
	run := f.pullRole(alice, domain.RunMerge)
	op := domain.SideEffectOpID(f.d.ID, f.d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	key := "side_effect_authorization:" + string(op)
	if !slices.ContainsFunc(f.asks(&f.d.ID), func(ask domain.Ask) bool { return ask.RootCauseKey == key }) {
		ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
			Kind: domain.AskAuthorization, DossierIDs: []domain.ID{f.d.ID}, RootCauseKey: key,
			Question: "Approve fixture publication?", Options: []string{"approve", "deny"},
		})
		check(f.t, err)
		_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
		check(f.t, err)
	}
	permit := f.sideEffect(nodePrincipal(alice), run, f.d, run.LeaseEpoch)
	equal(f.t, "publication allowed "+permit.Reason, permit.Allowed, true)
	req := kernel.RecordSideEffectRequest{OpID: op, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: f.nonces[run.ID], State: state, ResultRef: tip}
	if state == domain.SideEffectFenceRejected {
		req.Reason = merge.ReasonRebaseConflict
	}
	_, err := f.l0.RecordSideEffect(f.ctx(), nodePrincipal(alice), req)
	check(f.t, err)
	if state == domain.SideEffectCommitted {
		f.succeed(alice, run, nil, nil, nil, 0)
		return
	}
	f.receipt(alice, run, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "failure", ErrorMessage: "conflict"})
}

func branchTip(n int) string { return strings.Repeat(string(rune('a'+n)), 40) }

func (f ruleFleet) wantNoHold(when string) {
	f.t.Helper()
	equal(f.t, "waiting "+when, f.dossier(f.d.ID).WaitingOn, domain.WaitNone)
	for _, ask := range f.asks(&f.d.ID) {
		if ask.State == domain.AskOpen {
			f.t.Fatalf("a question is open %s: %+v", when, ask)
		}
	}
}

func TestConflictsOnMovingTipsNeverStopTheItem(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	for n := range 5 {
		f.land("conflict "+branchTip(n), domain.SideEffectFenceRejected, branchTip(n))
		f.restart()
		f.sweep()
		f.wantNoHold("after a conflict")
	}
	f.land("landing", domain.SideEffectCommitted, branchTip(5))
	d := f.dossier(f.d.ID)
	equal(t, "the item lands", d.State, domain.DossierConfirmed)
	equal(t, "rework budget used", domain.ReworkAttempts(d), 0)
}

func TestSecondConflictOnTheSameTipGoesToTheSupervisor(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	f.land("one", domain.SideEffectFenceRejected, branchTip(0))
	f.land("two", domain.SideEffectFenceRejected, branchTip(0))
	f.restart()
	f.sweep()
	f.wantRules("merge_conflict:replayed", "merge_conflict:escalated")
	equal(t, "waits on the supervisor", f.dossier(f.d.ID).WaitingOn, domain.WaitL3)
}

func TestWorkerThatCannotKeepBothSidesGoesToTheSupervisor(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	f.land("one", domain.SideEffectFenceRejected, branchTip(0))
	pull := f.mustLease(alice, domain.RunWorker)
	const line = "Rebase: cannot keep both sides"
	if !strings.Contains(pull.Brief, line) {
		t.Fatalf("brief lacks %q:\n%s", line, pull.Brief)
	}
	// Also when the earlier delivery still stands in its worktree, it is not offered again.
	f.receipt(alice, *pull.Run, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "failure",
		UnchangedDelivery: f.dossier(f.d.ID).Delivery.ArtifactSHA256,
		ErrorMessage:      domain.NoCommitMessage + ": Main removed the flag this change extends.\n" + line + "\nCompared tip a with earlier delivery b"})
	f.restart()
	f.sweep()
	d := f.dossier(f.d.ID)
	equal(t, "waits on the supervisor", d.WaitingOn, domain.WaitL3)
	equal(t, "rework budget used", domain.ReworkAttempts(d), 0)
	asks := slices.DeleteFunc(f.asks(&f.d.ID), func(ask domain.Ask) bool { return ask.State != domain.AskOpen })
	if len(asks) != 1 || !asks[0].Is(domain.AboutMergeConflict) || !strings.Contains(asks[0].Question, "Main removed the flag") {
		t.Fatalf("open questions = %+v", asks)
	}
}

func TestConflictsBetweenFailuresLeaveTheReworkCap(t *testing.T) {
	t.Parallel()
	for _, conflicts := range []bool{false, true} {
		f := newRuleFleet(t)
		tip := 0
		conflict := func() {
			if conflicts {
				f.land("conflict "+branchTip(tip), domain.SideEffectFenceRejected, branchTip(tip))
				tip++
				f.wantNoHold("after a conflict")
			}
		}
		failCheck := func(round string) {
			t.Helper()
			commit := fixtureArtifact(domain.ArtifactCommit, round)
			f.succeed(alice, *f.mustLease(alice, domain.RunWorker).Run, []domain.Artifact{commit}, &commit.SHA256, nil, 0)
			f.probe(alice, domain.VerificationFail)
			f.probe(alice, domain.VerificationFail)
		}
		conflict()
		failCheck("first")
		conflict()
		failCheck("second")
		run, trigger := f.wake(alice)
		equal(t, "second failure wakes L2", trigger.Cause, domain.WakeAcceptanceFailure)
		f.decide(alice, run, domain.CoordPatch)
		f.sweep()
		equal(t, "rework budget used", domain.ReworkAttempts(f.dossier(f.d.ID)), 2)
		conflict()
		conflict()
		conflict()
		failCheck("third")
		equal(t, "the cap holds on the supervisor", f.dossier(f.d.ID).WaitingOn, domain.WaitL3)
		asks := slices.DeleteFunc(f.asks(&f.d.ID), func(ask domain.Ask) bool { return ask.State != domain.AskOpen })
		if len(asks) != 1 || !asks[0].Is(domain.AboutReworkCap) {
			t.Fatalf("conflicts %v: open questions = %+v", conflicts, asks)
		}
	}
}

func TestUpstreamChangeIsRecordedOnDirectDependents(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	dependent := func(goal string, on ...domain.ID) domain.ID {
		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{KRID: f.kr(), Owner: owner.ID,
			Intent: domain.IntentDraft{Goal: goal}, DependsOn: on})
		check(t, err)
		return d.ID
	}
	direct, second := dependent("Direct", f.d.ID), dependent("Second", f.d.ID)
	indirect, finished := dependent("Indirect", direct), dependent("Finished", f.d.ID)
	f.cancel(owner, finished)
	commit := fixtureArtifact(domain.ArtifactCommit, "work")
	f.succeed(alice, *f.mustLease(alice, domain.RunWorker).Run, []domain.Artifact{commit}, &commit.SHA256, nil, 0)
	f.probe(alice, domain.VerificationFail)
	f.probe(alice, domain.VerificationFail)
	d := f.dossier(f.d.ID)
	_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating,
		Scope: domain.SteerGoalAcceptance, Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Another goal"}}})
	check(t, err)
	_, err = park(f.ctx(), f.l0, f.dossier(f.d.ID))
	check(t, err)
	f.restart()
	f.cancel(owner, f.d.ID)
	want := []string{"upstream_changed:rework", "upstream_changed:new_goal", "upstream_changed:held", "upstream_changed:cancelled"}
	for _, id := range []domain.ID{direct, second} {
		if got := f.rules(id); !slices.Equal(got, want) {
			t.Fatalf("events on %s = %q, want %q", id, got, want)
		}
	}
	equal(t, "indirect dependent", len(f.rules(indirect)), 0)
	equal(t, "finished dependent", len(f.rules(finished)), 0)
}

func TestCancelledItemTriggersNoRule(t *testing.T) {
	t.Parallel()
	f := newRuleFleet(t)
	f.mustLease(alice, domain.RunWorker)
	supervisor := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
	issueTeamToken(t, f.l0, supervisor, owner.ID, "l3-alice-token", domain.TokenScope{})
	f.cancel(supervisor, f.d.ID)
	f.restart()
	f.sweep()
	f.wantRules()
	equal(t, "wakes", len(f.triggers()), 0)
	if _, ok := f.lease(alice, domain.RunWorker); ok {
		t.Fatal("a cancelled item must not run again")
	}
}
