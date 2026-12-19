package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestSmallSDeliverySkipsReviewer covers dossier goal #3: a complexity-S delivery with a small
// diff (<=200 changed lines) whose required probe already passes skips the LLM reviewer round
// entirely -- the auditor still runs, and the dossier proceeds to confirmation on the verifier's
// own passing result, with no reviewer run ever queued.
func TestSmallSDeliverySkipsReviewer(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.ComplexityTier = ptr(domain.ComplexityS)
	draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "small-s-work")
	req := receipt(*worker.Run, commit)
	req.FileStats = []domain.FileStat{{Path: "pkg/a.go", Added: 10, Deleted: 5}}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

	verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "verifier role, no reviewer queued for a qualifying small-S delivery", verifier.Run.Role, domain.RunVerifier)
	evidence := artifact(domain.ArtifactLog, "small-s-probe-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{
			DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
		}},
	}))(t)

	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunReviewer {
			t.Fatalf("a reviewer run was queued for a qualifying small-S delivery: %+v", run)
		}
	}

	rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierTouched}}))(t)
	found := false
	for _, row := range rows {
		if row.Detail.ReasonCode == reasonSmallDeliverySkipsReviewer {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a noted %q decision, got rows = %+v", reasonSmallDeliverySkipsReviewer, rows)
	}
}
