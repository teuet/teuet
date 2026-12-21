package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestInconclusiveRetrySchedulesVerifier covers requirement 1 of the dossier goal: a required
// probe fails once (a flake check, not rework: SPEC §4.5), L0's free retry comes back
// Inconclusive (its command could not run, e.g. exit 127) rather than Fail or Pass, and the run
// that saw it still completes successfully as a run. Completeness must come from the latest
// applicable result per required check for this delivery and stage, not from whether some one
// matching run "completed" -- so the Inconclusive retry, being the latest result on the required
// check, must still owe the dossier a fresh verifier instead of stranding it delivered with no
// scheduled work.
func TestInconclusiveRetrySchedulesVerifier(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.draft()
	draft.Weight = domain.WeightLight
	draft.Intent.Acceptance = []domain.Check{
		{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true},
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, artifact(domain.ArtifactCommit, "work"))))(t)
	for _, ask := range unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) {
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "acknowledge"}))(t)
	}

	verifiers := func() int {
		n := 0
		for _, run := range unwrap(ff.svc.DossierView(ctx, d.ID))(t).Runs {
			if run.Role == domain.RunVerifier {
				n++
			}
		}
		return n
	}

	first := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "leased role", first.Run.Role, domain.RunVerifier)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*first.Run, ff.dossier(d.ID), domain.VerificationFail)))(t)
	equal(t, "first failure retries, not reworked", ff.dossier(d.ID).State, domain.DossierDelivered)
	equal(t, "a second verifier queued for the free retry", verifiers(), 2)

	second := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "leased role", second.Run.Role, domain.RunVerifier)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*second.Run, ff.dossier(d.ID), domain.VerificationInconclusive)))(t)
	equal(t, "an inconclusive retry still leaves the item delivered, not confirmed", ff.dossier(d.ID).State, domain.DossierDelivered)

	// The old behaviour: the first verifier's own run-level success, or the historical
	// pass/fail bookkeeping, masked the Inconclusive retry and no third verifier was ever
	// scheduled. The environment backoff still applies (this is a real inconclusive
	// signal), so advance past it before the next sweep.
	ff.clock.at = ff.clock.at.Add(environmentRetryBackoff[0])
	check(t, ff.svc.Sweep(ctx))
	equal(t, "a third verifier queued after the inconclusive retry", verifiers(), 3)

	third := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "leased role", third.Run.Role, domain.RunVerifier)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*third.Run, ff.dossier(d.ID), domain.VerificationPass)))(t)
	equal(t, "proceeds to confirmation once a later verifier actually passes", ff.dossier(d.ID).State, domain.DossierConfirmed)
}

// TestOptionalInconclusiveProbeDoesNotBlockMerge covers requirement 2 of the dossier goal: an
// optional (required:false) command check landing Inconclusive must not affect a verifier's
// completeness or its environment-retry eligibility (SPEC K7). Only required evidence decides
// whether the dossier may proceed, so a required probe that passes alongside an optional check
// that comes back Inconclusive must merge and confirm on the very first verifier round, never
// loop into an environment hold over a result nothing requires.
func TestOptionalInconclusiveProbeDoesNotBlockMerge(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.Acceptance = []domain.Check{
		{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
		{ID: "mut-1", Kind: domain.CheckMutation, Required: false, Spec: `{"command":"go test ./...","assertion":"boom"}`},
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "optional-inconclusive-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "reviewer leased before the pre-merge verifier", review.Run.Role, domain.RunReviewer)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "pre-merge verifier gates the merge", verifier.Run.Role, domain.RunVerifier)
	evProbe := artifact(domain.ArtifactLog, "probe-pass")
	evMutation := artifact(domain.ArtifactLog, "mutation-inconclusive")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evProbe, evMutation},
		Probes: []ProbeEvidence{
			{DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: evProbe.SHA256, Result: domain.VerificationPass},
			{DeliverySHA256: commit.SHA256, CheckID: "mut-1", EvidenceSHA256: evMutation.SHA256, Result: domain.VerificationInconclusive},
		},
	}))(t)

	// All required evidence passed on the very first verifier round; the optional check's
	// Inconclusive result must not block merge or schedule another verifier round.
	merge := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "merge leased once required evidence passes, despite the optional inconclusive", merge.Run.Role, domain.RunMerge)

	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: d.ID, RunID: merge.Run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: merge.Run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: merge.Run.ID, LeaseEpoch: 1, LeaseNonce: merge.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)

	// The post-merge verifier still proves the required check against the published commit;
	// the optional check's earlier Inconclusive result neither held the node nor is needed
	// again (it is never re-sent for a check that no longer gates anything post-merge).
	oid := strings.Repeat("a", 40)
	published := ff.leasePublishedVerifier(oid)
	evPublished := artifact(domain.ArtifactLog, "probe-pass-published")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(published, commit, evPublished, domain.VerificationPass)))(t)

	equal(t, "confirmed once required evidence passes post-merge too", ff.dossier(d.ID).State, domain.DossierConfirmed)
	equal(t, "optional inconclusive never held the node", ff.dossier(d.ID).WaitingOn == domain.WaitNode, false)
}

// TestMissingBaseExemptionOnlyPostMerge covers requirement 3 of the dossier goal: the
// failOnBaseMissingMergeBase exemption (internal/kernel/node_hold.go) must apply only to an
// identified post-merge, no-recorded-base fail_on_base receipt (see
// TestPostMergeMissingBaseNeverHoldsNode), never to an Inconclusive caused by the probe itself on
// a pre-merge run. A pre-merge fail_on_base check always carries a base (renderLeaseBrief falls
// back to the protected ref), so an Inconclusive there is a real environment signal and must
// still go through the ordinary bounded backoff and node hold, the same as any other
// environment-inconclusive probe.
func TestMissingBaseExemptionOnlyPostMerge(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.Acceptance = []domain.Check{
		{ID: "check", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true},
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "pre-merge-fail-on-base-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "reviewer leased before the pre-merge verifier", review.Run.Role, domain.RunReviewer)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	rounds := []string{"round-0", "round-1", "round-2"}
	inconclusive := func(content string) {
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "leased role", lease.Run.Role, domain.RunVerifier)
		ev := artifact(domain.ArtifactLog, content)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{ev},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit.SHA256, CheckID: "check", EvidenceSHA256: ev.SHA256, Result: domain.VerificationInconclusive,
			}},
		}))(t)
	}
	advance := func(by time.Duration) {
		ff.clock.at = ff.clock.at.Add(by)
		check(t, ff.svc.Sweep(ctx))
	}

	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Build: "old"}))(t)
	for round, backoff := range environmentRetryBackoff {
		inconclusive(rounds[round])
		if round < len(environmentRetryBackoff)-1 {
			equal(t, "not held before the backoff is exhausted", ff.dossier(d.ID).WaitingOn == domain.WaitNode, false)
			advance(backoff)
		}
	}
	// Unlike the post-merge, no-recorded-base case, a pre-merge fail_on_base Inconclusive
	// never qualifies for the missing-base exemption: three consecutive rounds still
	// escalate to an ordinary node hold.
	equal(t, "held on the node like any other environment-inconclusive probe", ff.dossier(d.ID).WaitingOn, domain.WaitNode)
}
