package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// postMergeFixture builds a repo-targeted, standard-weight dossier with one required probe
// check, carries it through worker delivery, review, a passing pre-merge verifier, and a
// committed merge, and returns the dossier and the delivered commit's hash. VerifierBeforeMerge
// is true throughout (SPEC §3.4), so every required probe check from here on is judged against
// the published (post-merge) verifier only.
func postMergeFixture(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff, d, commit := postMergeFixtureChecks(t, "probe-1")
	// Older ledgers could still have a delivered item after publication.
	d.State, d.ConfirmedAt, d.ConfirmBasis = domain.DossierDelivered, nil, nil
	put(&ff.db.tx.dossiers, d.ID, d)
	return ff, d, commit
}

// postMergeFixtureChecks is postMergeFixture with one required probe check per id.
func postMergeFixtureChecks(t *testing.T, ids ...domain.ID) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	for _, id := range ids {
		draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{ID: id, Kind: domain.CheckProbe, Spec: "go test ./...", Required: true})
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "post-merge-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "reviewer leased before the pre-merge verifier", review.Run.Role, domain.RunReviewer)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	verifier1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "pre-merge verifier gates the merge", verifier1.Run.Role, domain.RunVerifier)
	evidence1 := artifact(domain.ArtifactLog, "pre-merge-probe-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier1.Run.ID, LeaseEpoch: verifier1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence1},
		Probes:    probesFor(commit, evidence1, domain.VerificationPass, ids...),
	}))(t)

	merge := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "merge leased once the probe passes", merge.Run.Role, domain.RunMerge)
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

	return ff, ff.dossier(d.ID), commit
}

func probesFor(commit, evidence domain.Artifact, result domain.VerificationResult, ids ...domain.ID) []ProbeEvidence {
	var probes []ProbeEvidence
	for _, id := range ids {
		probes = append(probes, ProbeEvidence{DeliverySHA256: commit.SHA256, CheckID: id, EvidenceSHA256: evidence.SHA256, Result: result})
	}
	return probes
}

func publishedProbeReceipt(lease PullLeaseResult, commit, evidence domain.Artifact, result domain.VerificationResult) RunReceipt {
	return RunReceipt{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{
			DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: evidence.SHA256, Result: result,
		}},
	}
}
