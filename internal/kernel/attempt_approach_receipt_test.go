package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestAttemptApproachRecordedFromWorkerReceipt proves L0 records the worker receipt's approach
// text as the belonging attempt's Approach field for both a later-pass and a later-fail required
// probe result, not only when the attempt happens to verify clean (dossier id-VEGFAQMLCZ7O5LV4ROHU7NL64Z).
func TestAttemptApproachRecordedFromWorkerReceipt(t *testing.T) {
	t.Run("recorded on the attempt whose required probe later passes", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := ff.t.Context()
		draft := ff.draft()
		draft.Weight = domain.WeightLight
		draft.Intent.Acceptance = []domain.Check{{ID: "suite", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		commit := artifact(domain.ArtifactCommit, "approach-pass-work")
		req := receipt(*worker.Run, commit)
		req.Approach = "Mapped requirement 1 by adding X; verified with go test."
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		suiteArtifact, suiteProbe := probeArtifactAndEvidence(commit.SHA256, "suite", domain.VerificationPass)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{suiteArtifact}, Probes: []ProbeEvidence{suiteProbe},
		}))(t)

		d = ff.dossier(d.ID)
		equal(t, "one attempt", len(d.Attempts), 1)
		equal(t, "pass verification", d.Attempts[0].Verification.Result, domain.VerificationPass)
		equal(t, "approach is the worker's receipt text", d.Attempts[0].Approach, req.Approach)
	})

	t.Run("recorded on the attempt whose required probe later fails", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := ff.t.Context()
		draft := ff.draft()
		draft.Weight = domain.WeightLight
		draft.Intent.Acceptance = []domain.Check{{ID: "suite", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		commit := artifact(domain.ArtifactCommit, "approach-fail-work")
		req := receipt(*worker.Run, commit)
		req.Approach = "Mapped requirement 1 by adding X; go test failed on Y."
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		suiteArtifact, suiteProbe := probeArtifactAndEvidence(commit.SHA256, "suite", domain.VerificationFail)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{suiteArtifact}, Probes: []ProbeEvidence{suiteProbe},
		}))(t)

		d = ff.dossier(d.ID)
		equal(t, "one attempt", len(d.Attempts), 1)
		equal(t, "fail verification", d.Attempts[0].Verification.Result, domain.VerificationFail)
		equal(t, "approach is the worker's receipt text even though verification failed", d.Attempts[0].Approach, req.Approach)
	})
}
