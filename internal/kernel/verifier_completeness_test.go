package kernel

import (
	"strings"
	"testing"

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
	draft.Intent.Acceptance = []domain.Check{
		{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true},
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *worker.Run, "work")))(t)
	ff.passReview()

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

	equal(t, "confirmed with pre-merge evidence", ff.dossier(d.ID).State, domain.DossierConfirmed)
	equal(t, "optional inconclusive never held the node", ff.dossier(d.ID).WaitingOn == domain.WaitNode, false)
}
