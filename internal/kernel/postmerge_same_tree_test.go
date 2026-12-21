package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestPostMergeVerifierSkippedOnSameTree covers dossier goal #2: the post-merge verifier is
// skipped when the merge published the exact same tree the pre-merge verifier already checked
// (a fast-forward with no rebase and no multi-candidate batch, SPEC §4.9) -- here modeled by the
// merge side effect's published commit being identical to the delivery's own artifact hash. The
// dossier proceeds straight to confirmation on the pre-merge verifier's own passing result,
// with no fresh post-merge verifier ever queued.
func TestPostMergeVerifierSkippedOnSameTree(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "same-tree-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "reviewer role", review.Run.Role, domain.RunReviewer)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "pre-merge verifier role", verifier.Run.Role, domain.RunVerifier)
	evidence := artifact(domain.ArtifactLog, "pre-merge-probe-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{
			DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
		}},
	}))(t)

	merge := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "merge role", merge.Run.Role, domain.RunMerge)
	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: d.ID, RunID: merge.Run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: merge.Run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	// The merge fast-forwarded straight to the delivered commit: the published ref is the
	// delivery's own artifact hash, not a rebased or replayed commit.
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: merge.Run.ID, LeaseEpoch: 1, LeaseNonce: merge.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: string(commit.SHA256),
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)

	after := ff.dossier(d.ID)
	equal(t, "confirms without a post-merge verifier", after.State, domain.DossierConfirmed)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if len(view.CurrentProbes) != 1 || view.CurrentProbes[0].RunID != verifier.Run.ID {
		t.Fatalf("same published tree must keep its pre-merge probe: %+v", view.CurrentProbes)
	}

	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunVerifier && run.ID != verifier.Run.ID {
			t.Fatalf("an extra verifier run was queued: %+v", run)
		}
	}

	rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierTouched}}))(t)
	found := false
	for _, row := range rows {
		if row.Detail.ReasonCode == reasonPostMergeVerifierSkippedSameTree {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a noted %q decision, got rows = %+v", reasonPostMergeVerifierSkippedSameTree, rows)
	}
}
