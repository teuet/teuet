package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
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

func TestConflictReviewGetsOnlyConflictDelta(t *testing.T) {
	ctx := t.Context()
	patchA := domain.SHA256Hex([]byte("patch-a"))
	patchB := domain.SHA256Hex([]byte("patch-b"))

	setupApprovedWithPatch := func(t *testing.T, priorReject bool) (*fleetFixture, domain.Dossier, domain.Artifact) {
		t.Helper()
		ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
		// Ensure the first worker delivery carries a patch identity (reviewFixture leaves it empty).
		if priorReject {
			first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			completeReviewProbe(t, ff, *pullReviewFixtureRole(t, ff, domain.RunVerifier).Run, commit.SHA256)
			d, _ = reviewed(t, ff, *first.Run, commit.SHA256, domain.DecisionReject, findings("alice gets an error"))
			ff.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: ptr("fix it")})
			commit = artifact(domain.ArtifactCommit, "fixed delivery")
			req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, commit)
			req.PatchIdentity = patchA
			req.ChangedPaths, req.FileStats = []string{"pkg/conflict.go"}, []domain.FileStat{{Path: "pkg/conflict.go", Added: 250}}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
		} else {
			// Re-record patch identity on the initial delivery's completion event as real nodes do.
			for i := range ff.db.tx.events {
				ev := &ff.db.tx.events[i]
				if ev.Kind == domain.EventRunCompleted && len(ev.Detail.ArtifactHashes) > 0 && ev.Detail.ArtifactHashes[0] == commit.SHA256 {
					ev.Detail.Changes = append(ev.Detail.Changes, domain.FieldChange{Field: dispatch.PatchIdentityField, After: []byte(`"` + string(patchA) + `"`)})
				}
			}
		}
		rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		completeReviewProbe(t, ff, *pullReviewFixtureRole(t, ff, domain.RunVerifier).Run, commit.SHA256)
		d, _ = reviewed(t, ff, *rev.Run, commit.SHA256, domain.DecisionApprove, nil)
		return ff, d, commit
	}

	failMerge := func(t *testing.T, ff *fleetFixture, d domain.Dossier, reason string, paths []string) {
		t.Helper()
		mergePull := pullReviewFixtureRole(t, ff, domain.RunMerge)
		opID := domain.Hash(strings.Repeat("e", 64))
		put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: mergePull.Run.ID, LeaseEpoch: mergePull.Run.LeaseEpoch, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: mergePull.Run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: opID, RunID: mergePull.Run.ID, LeaseEpoch: mergePull.Run.LeaseEpoch, LeaseNonce: mergePull.LeaseNonce,
			State: domain.SideEffectFenceRejected, ResultRef: strings.Repeat("b", 40), Reason: reason,
			ConflictPaths: paths,
		}))(t)
	}

	t.Run("changed patch after git conflict gets conflict-only review", func(t *testing.T) {
		ff, d, approved := setupApprovedWithPatch(t, false)
		failMerge(t, ff, d, merge.ReasonRebaseConflict, []string{"pkg/conflict.go"})

		rebased := artifact(domain.ArtifactCommit, "rebased delivery changed")
		req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, rebased)
		req.PatchIdentity = patchB
		req.ChangedPaths, req.FileStats = []string{"pkg/conflict.go"}, []domain.FileStat{{Path: "pkg/conflict.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		equal(t, "conflict review flag", rev.ConflictReview, true)
		equal(t, "compares against approved delivery", rev.ReviewedSHA256s["repo-1"], approved.SHA256)
		for _, want := range []string{
			"--- BEGIN EARLIER APPROVAL ---",
			"Do not repeat that review or judge the rest of the delivery again.",
			string(approved.SHA256),
			"- Earlier approval: approved (verdict ",
			`Git reports conflicts in "pkg/conflict.go"`,
		} {
			if !strings.Contains(rev.Brief, want) {
				t.Errorf("conflict review brief lacks %q:\n%s", want, rev.Brief)
			}
		}
		for _, forbid := range []string{
			"BEGIN EARLIER OBJECTIONS",
			"For each acceptance criterion, follow the real path",
		} {
			if strings.Contains(rev.Brief, forbid) {
				t.Errorf("conflict review brief should not contain %q:\n%s", forbid, rev.Brief)
			}
		}
	})

	t.Run("identical patch after git conflict retains approval and item shows it", func(t *testing.T) {
		ff, d, approved := setupApprovedWithPatch(t, false)
		failMerge(t, ff, d, merge.ReasonRebaseConflict, []string{"pkg/conflict.go"})

		rebased := artifact(domain.ArtifactCommit, "rebased delivery identical")
		req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, rebased)
		req.PatchIdentity = patchA
		req.ChangedPaths, req.FileStats = []string{"pkg/conflict.go"}, []domain.FileStat{{Path: "pkg/conflict.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		review := unwrap(dispatch.DeliveryReview(ctx, &ff.db.tx, ff.dossier(d.ID)))(t)
		equal(t, "cleared without new review", review.Cleared, true)
		equal(t, "retained from approved delivery", review.RetainedFrom, approved.SHA256)
		// No new reviewer run should be queued.
		for _, r := range ff.db.tx.runs {
			if r.Role == domain.RunReviewer && r.EndedAt == nil {
				t.Fatalf("unexpected open reviewer run %s for identical patch", r.ID)
			}
		}
		view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
		equal(t, "item view shows retained approval", view.ReviewRetainedFrom, approved.SHA256)
	})

	t.Run("earlier rejection before approval does not override conflict review", func(t *testing.T) {
		ff, d, approved := setupApprovedWithPatch(t, true)
		failMerge(t, ff, d, merge.ReasonRebaseConflict, []string{"pkg/conflict.go"})

		rebased := artifact(domain.ArtifactCommit, "rebased after prior reject")
		req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, rebased)
		req.PatchIdentity = patchB
		req.ChangedPaths, req.FileStats = []string{"pkg/conflict.go"}, []domain.FileStat{{Path: "pkg/conflict.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		equal(t, "conflict review flag", rev.ConflictReview, true)
		equal(t, "compares against approved delivery", rev.ReviewedSHA256s["repo-1"], approved.SHA256)
		if strings.Contains(rev.Brief, "BEGIN EARLIER OBJECTIONS") {
			t.Errorf("brief should not repeat settled objections:\n%s", rev.Brief)
		}
	})

	t.Run("combined failure gets full review", func(t *testing.T) {
		ff, d, _ := setupApprovedWithPatch(t, false)
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "review-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid", "fake-high"},
			ModelCapabilities: []domain.ModelCapability{
				{Name: "fake-mid", Tier: domain.TierMid},
				{Name: "fake-high", Tier: domain.TierHigh},
			},
			AllowedRepos: []domain.ID{"repo-1"},
			OK:           true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
		}))(t)
		combined := (&merge.CombinedFailure{Tip: strings.Repeat("b", 40), Failures: []string{"test-check"}}).Reason()
		failMerge(t, ff, d, combined, nil)

		reworked := artifact(domain.ArtifactCommit, "combined failure fix")
		req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, reworked)
		req.PatchIdentity = patchB
		req.ChangedPaths, req.FileStats = []string{"pkg/conflict.go"}, []domain.FileStat{{Path: "pkg/conflict.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		equal(t, "not a conflict-only review", rev.ConflictReview, false)
		if strings.Contains(rev.Brief, "BEGIN EARLIER APPROVAL") {
			t.Errorf("combined failure should get full review:\n%s", rev.Brief)
		}
	})

	t.Run("changed goal in between gets full review", func(t *testing.T) {
		ff, d, _ := setupApprovedWithPatch(t, false)
		failMerge(t, ff, d, merge.ReasonRebaseConflict, []string{"pkg/conflict.go"})

		// Goal changes before the new delivery lands.
		ff.steer(ff.dossier(d.ID), domain.SteerGoalAcceptance, domain.SteerPayload{
			Intent: &domain.IntentDraft{Goal: "revised goal after conflict"},
		})

		reworked := artifact(domain.ArtifactCommit, "new goal delivery")
		req := receipt(*pullReviewFixtureRole(t, ff, domain.RunWorker).Run, reworked)
		req.PatchIdentity = patchB
		req.ChangedPaths, req.FileStats = []string{"pkg/conflict.go"}, []domain.FileStat{{Path: "pkg/conflict.go", Added: 250}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		equal(t, "not a conflict-only review", rev.ConflictReview, false)
		if strings.Contains(rev.Brief, "BEGIN EARLIER APPROVAL") {
			t.Errorf("changed goal should get full review:\n%s", rev.Brief)
		}
	})
}
