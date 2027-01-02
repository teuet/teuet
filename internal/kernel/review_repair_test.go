package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil"
)

func changed(path string, added int) domain.FileStat {
	return domain.FileStat{Path: path, Added: added}
}

// repairReceipt is the receipt of a reviewer that rejects a delivery and repairs it itself.
func repairReceipt(t *testing.T, run domain.Run, judged, repair domain.Artifact, found []domain.ReviewFinding, files ...domain.FileStat) RunReceipt {
	t.Helper()
	req := dispositionReceipt(t, run, judged.SHA256, domain.DecisionReject)
	req.Review.Findings, req.Review.Repair = found, files
	req.Artifacts, req.DeliverySHA256 = []domain.Artifact{artifact(domain.ArtifactLog, "review"), repair}, &repair.SHA256
	req.DeliveryBases = testutil.DeliveryBases(domain.Dossier{RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}}})
	return req
}

func TestReviewerRepairLandsWithoutAnotherReview(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250,
		requiredProbe("probe-2"), requiredProbe("probe-3"), requiredProbe("probe-4"), requiredProbe("probe-5"))
	ff.answerChecks(commit, "", domain.VerificationPass)
	review := pullRole(t, ff, domain.RunReviewer)
	ff.clock.at = ff.clock.at.Add(time.Second)
	equal(t, "the lease allows a repair", review.MayRepair, true)
	repair := artifact(domain.ArtifactCommit, "repair")
	files := []domain.FileStat{changed("pkg/example.go", domain.RepairMaxLines), changed("pkg/example_test.go", 80)}
	firstEvent := len(ff.db.tx.events)
	reads := ff.db.tx.acceptanceReads
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, repairReceipt(t, *review.Run, commit, repair, findings("alice gets an error"), files...)))(t)
	events := ff.db.tx.events[firstEvent:]
	equal(t, "one repair delivery event", countAuditRows(events, func(row domain.AuditRow) bool {
		return dispatch.DeliveryEvent(row) && slices.Contains(row.Detail.ArtifactHashes, repair.SHA256)
	}), 1)
	equal(t, "a check and a landing queued for the repair", countAuditRows(events, func(row domain.AuditRow) bool {
		return row.Kind == domain.EventRunQueued && row.DossierID != nil && *row.DossierID == d.ID
	}), 2)
	// Saving the delivery and updating its wait each read acceptance; settlement adds one read.
	equal(t, "repair acceptance ledger reads", ff.db.tx.acceptanceReads-reads, 3)

	d = ff.dossier(d.ID)
	equal(t, "state", d.State, domain.DossierDelivered)
	equal(t, "delivery", d.Delivery.ArtifactSHA256, repair.SHA256)
	ff.answerChecks(repair, "", domain.VerificationPass)
	merge := pullRole(t, ff, domain.RunMerge)
	if !strings.Contains(merge.Brief, string(repair.SHA256)) || !strings.Contains(merge.Brief, "/"+domain.FleetPathSegment(string(review.Run.ID))) {
		t.Errorf("the merge does not name the repair and its branch:\n%s", merge.Brief)
	}

	view := unwrap(ff.svc.DossierView(t.Context(), d.ID))(t)
	if view.Return != nil {
		t.Error("repair still shows as sent back before landing")
	}
	landLease(t, ff.svc, ff.nodeAct, merge, "refs/heads/main", landedCommit)
	view = unwrap(ff.svc.DossierView(t.Context(), d.ID))(t)
	equal(t, "confirmed", view.Dossier.State, domain.DossierConfirmed)
	equal(t, "same instant", view.Dossier.Delivery.DeliveredAt, view.Verdicts[0].CreatedAt)
	if !view.Present.DeliveryCurrent || len(view.CurrentProbes) != 5 {
		t.Errorf("confirmed repair: delivery_current=%t, current checks=%d of %d", view.Present.DeliveryCurrent, len(view.CurrentProbes), len(view.ProbeResults))
	}
	equal(t, "current verdict", slices.Equal(view.Present.VerdictIDs, []domain.ID{view.Verdicts[0].ID}), true)
	equal(t, "repair author", view.Present.RepairRunID, review.Run.ID)
	equal(t, "reviewer's files are current", slices.Contains(view.Present.RunIDs, review.Run.ID), true)
	equal(t, "all checks", len(view.ProbeResults), 10)
	for _, p := range view.CurrentProbes {
		equal(t, "checked repair", p.DeliverySHA256, repair.SHA256)
		equal(t, "pass", p.Result, domain.VerificationPass)
	}
	for _, stage := range []domain.PipelineStage{domain.StageWork, domain.StageVerify, domain.StageReview, domain.StageMerge, domain.StageConfirm} {
		equal(t, string(stage), stageOnBoard(t, ff.svc, d.ID, stage).Status, domain.PipelinePassed)
	}
	got := view.Verdicts[0].Repair
	if got == nil {
		t.Fatal("the item does not say that the reviewer repaired it")
	}
	equal(t, "note", got.Text(), review.Run.ModelName()+" wrote pkg/example.go +50 -0, pkg/example_test.go +80 -0; no second vendor has seen these lines")

	other := d
	other.RepoTargets = append(other.RepoTargets, domain.RepoTarget{RepoID: "repo-2"})
	unchecked := d
	unchecked.Intent.Acceptance = nil
	for name, item := range map[string]domain.Dossier{"several repositories": other, "no check before the merge": unchecked} {
		equal(t, name, unwrap(dispatch.MayRepair(t.Context(), &ff.db.tx, item))(t), false)
	}
	put(&ff.db.tx.sideEffects, "op", domain.SideEffect{OpID: "op", DossierID: d.ID, Action: "deploy", State: domain.SideEffectCommitted})
	equal(t, "an item that cannot be undone", unwrap(dispatch.MayRepair(t.Context(), &ff.db.tx, d))(t), false)
}

func TestReviewerRepairGoesBackToTheAuthor(t *testing.T) {
	source, test := changed("pkg/example.go", 2), changed("pkg/example_test.go", 9)
	for _, tc := range []struct {
		name  string
		files []domain.FileStat
	}{
		{"51 lines", []domain.FileStat{changed("pkg/example.go", 26), changed("pkg/other.go", 25), test}},
		{"a behaviour without a test", []domain.FileStat{source}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
			passReviewProbe(t, ff, commit.SHA256)
			run := pullRole(t, ff, domain.RunReviewer).Run
			found := findings("alice gets an error")
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, repairReceipt(t, *run, commit, artifact(domain.ArtifactCommit, "repair"), found, tc.files...)))(t)
			d = ff.dossier(d.ID)
			equal(t, "state", d.State, domain.DossierRunning)
			equal(t, "delivery", d.Delivery.ArtifactSHA256, commit.SHA256)
			equal(t, "findings", d.Approach, "Reviewer requested changes:\n"+found[0].Text())
		})
	}

	t.Run("a failing check", func(t *testing.T) {
		ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
		passReviewProbe(t, ff, commit.SHA256)
		run := pullRole(t, ff, domain.RunReviewer).Run
		repair, found := artifact(domain.ArtifactCommit, "repair"), findings("alice gets an error")
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, repairReceipt(t, *run, commit, repair, found, source, test)))(t)
		for range 2 { // the first failure is repeated once, like every check before the merge
			equal(t, "state", ff.dossier(d.ID).State, domain.DossierDelivered)
			verifier := pullRole(t, ff, domain.RunVerifier).Run
			evidence := artifact(domain.ArtifactLog, "failed "+string(verifier.ID))
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{
				RunID: verifier.ID, LeaseEpoch: verifier.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{evidence},
				Probes: []ProbeEvidence{{DeliverySHA256: repair.SHA256, CheckID: "probe-1", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationFail}},
			}))(t)
		}
		d = ff.dossier(d.ID)
		equal(t, "state", d.State, domain.DossierRunning)
		if !strings.Contains(d.Approach, found[0].Text()) || !strings.Contains(d.Approach, "failed a required check") {
			t.Errorf("the author does not get the findings: %q", d.Approach)
		}
	})

	t.Run("a lost reviewer", func(t *testing.T) {
		ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
		passReviewProbe(t, ff, commit.SHA256)
		run := pullRole(t, ff, domain.RunReviewer).Run
		ff.clock.advanceWithSweeps(t, ff.svc, run.LeaseExpiresAt.Add(1))
		req := repairReceipt(t, *run, commit, artifact(domain.ArtifactCommit, "repair"), findings("alice gets an error"), source, test)
		_, err := ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req)
		equal(t, "the late receipt is refused", errors.Is(err, ErrStaleEpoch), true)
		equal(t, "delivery", ff.dossier(d.ID).Delivery.ArtifactSHA256, commit.SHA256)
		equal(t, "verdicts", len(unwrap(ff.db.tx.Verdicts(t.Context(), d.ID))(t)), 0)
	})
}
