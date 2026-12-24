package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// reviewed records a review with these findings and returns the item and its verdicts.
func reviewed(t *testing.T, ff *fleetFixture, run domain.Run, hash domain.Hash, stated domain.Decision, found []domain.ReviewFinding) (domain.Dossier, []domain.Verdict) {
	t.Helper()
	req := dispositionReceipt(t, run, hash, stated)
	req.Review.Findings, req.Review.Reason = found, "The whole prose of the review"
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "review "+string(run.ID))}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	return ff.dossier(*run.DossierID), unwrap(ff.db.tx.Verdicts(t.Context(), *run.DossierID))(t)
}

func TestFactsDecideTheReview(t *testing.T) {
	blocking := findings("alice gets an error")
	noted := findings("bob restarts at one point")
	noted[0].Reach = domain.ReachUnusual
	for _, tc := range []struct {
		name   string
		stated domain.Decision
		found  []domain.ReviewFinding
		want   domain.Decision
	}{
		{"changes requested with only an unusual finding", domain.DecisionReject, noted, domain.DecisionApprove},
		{"approved with an ordinary failure", domain.DecisionApprove, append(noted, blocking...), domain.DecisionReject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, _, commit := reviewFixture(t, domain.ComplexityM, 250)
			d, verdicts := reviewed(t, ff, *pullReviewFixtureRole(t, ff, domain.RunReviewer).Run, commit.SHA256, tc.stated, tc.found)
			equal(t, "decision", verdicts[0].Decision, tc.want)
			equal(t, "findings kept", len(verdicts[0].Findings), len(tc.found))
			review := unwrap(dispatch.DeliveryReview(t.Context(), &ff.db.tx, d))(t)
			equal(t, "cleared", review.Cleared, tc.want == domain.DecisionApprove)
			if tc.want == domain.DecisionReject {
				equal(t, "sent back", d.State, domain.DossierRunning)
				equal(t, "only what blocks goes to the worker", d.Approach, "Reviewer requested changes:\n"+blocking[0].Text())
			}
		})
	}
}

// TestReviewWithoutFactsNeverRejects also covers a node that still sends grades.
func TestReviewWithoutFactsNeverRejects(t *testing.T) {
	ff, _, commit := reviewFixture(t, domain.ComplexityM, 250)
	probe := false
	for round := range 2 {
		pull := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		found := []domain.ReviewFinding{{Location: "pkg/example.go:1", Scenario: "alice gets an error"}}
		if round == 1 {
			found = nil
		}
		d, verdicts := reviewed(t, ff, *pull.Run, commit.SHA256, domain.DecisionReject, found)
		equal(t, "verdicts", len(verdicts), 0)
		equal(t, "state", d.State, domain.DossierDelivered)
		if !probe {
			completeReviewProbe(t, ff, *pullReviewFixtureRole(t, ff, domain.RunVerifier).Run, commit.SHA256)
			probe = true
		}
		review := unwrap(dispatch.DeliveryReview(t.Context(), &ff.db.tx, d))(t)
		equal(t, "inconclusive reviews that count", review.Inconclusive, 0)
		check(t, ff.svc.Sweep(t.Context()))
	}
	_, verdicts := reviewed(t, ff, *pullReviewFixtureRole(t, ff, domain.RunReviewer).Run, commit.SHA256, domain.DecisionApprove, nil)
	equal(t, "a later review decides", verdicts[0].Decision, domain.DecisionApprove)
}

func TestSecondReviewGetsOnlyWhatBlocked(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	if strings.Contains(first.Brief, "BEGIN EARLIER OBJECTIONS") || len(first.ReviewedSHA256s) != 0 {
		t.Fatalf("the first review is not a full one: %v\n%s", first.ReviewedSHA256s, first.Brief)
	}
	completeReviewProbe(t, ff, *pullReviewFixtureRole(t, ff, domain.RunVerifier).Run, commit.SHA256)
	found := findings("alice gets an error", "bob renames a file during a restart")
	found[1].Reach = domain.ReachUnusual
	d, _ = reviewed(t, ff, *first.Run, commit.SHA256, domain.DecisionReject, found)

	ff.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: ptr("repair it")})
	repaired := artifact(domain.ArtifactCommit, "repaired delivery")
	req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, repaired)
	req.ChangedPaths, req.FileStats = []string{"pkg/example.go"}, []domain.FileStat{{Path: "pkg/example.go", Added: 250}}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)

	// A person's objection to a later delivery that nobody reviewed is not lost behind the reviewed one.
	person := domain.Verdict{ID: "person", DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: artifact(domain.ArtifactCommit, "another").SHA256,
		Decision: domain.DecisionReject, Provenance: domain.VerdictHuman, Reason: "bob wants the old name", CreatedAt: ff.clock.at.Add(1)}
	ff.db.tx.verdicts = append(ff.db.tx.verdicts, person)

	second := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	for _, want := range []string{"Do not repeat that review.", person.Reason, found[0].Text() + " Is it settled?"} {
		if !strings.Contains(second.Brief, want) {
			t.Errorf("second brief lacks %q:\n%s", want, second.Brief)
		}
	}
	for _, leaked := range []string{found[1].Scenario, "The whole prose"} {
		if strings.Contains(second.Brief, leaked) {
			t.Errorf("second brief holds %q", leaked)
		}
	}
	equal(t, "what the node compares with", second.ReviewedSHA256s["repo-1"], commit.SHA256)
	d, _ = reviewed(t, ff, *second.Run, repaired.SHA256, domain.DecisionApprove, found[:1])
	equal(t, "an unsettled finding blocks", d.State, domain.DossierRunning)
}

// TestGradedReviewKeepsItsResult: a rejection from before the facts stands, whatever its grade.
func TestGradedReviewKeepsItsResult(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	run := pullReviewFixtureRole(t, ff, domain.RunReviewer).Run
	reviewed(t, ff, *run, commit.SHA256, domain.DecisionReject, findings("alice gets an error"))
	old := &ff.db.tx.verdicts[0]
	old.Findings, old.Severity, old.Reason, old.ProductionScenario = nil, ptr(domain.SeverityP2), "P2 pkg/example.go:1 is wrong", "alice saves"
	review := unwrap(dispatch.DeliveryReview(t.Context(), &ff.db.tx, ff.dossier(d.ID)))(t)
	equal(t, "still a rejection", review.ExplicitRejection, true)
}
