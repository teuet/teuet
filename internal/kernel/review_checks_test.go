package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

func TestReviewWaitsForRequiredChecks(t *testing.T) {
	for _, name := range []string{"pass", "fail", "no checks"} {
		t.Run(name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
			pool := func() {
				unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
					PoolID: "review-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"},
					OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
				}))(t)
			}
			pool()

			draft := ff.draft()
			if name != "no checks" {
				draft.Intent.Acceptance = []domain.Check{
					{ID: "check", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."},
					{ID: "review", Kind: domain.CheckReview, Required: true, Spec: "Review the delivery"},
				}
			}
			if name == "pass" {
				draft.Intent.Acceptance = append(draft.Intent.Acceptance,
					domain.Check{ID: "second", Kind: domain.CheckProbe, Required: true, Spec: "true"})
			}
			d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
			check(t, ff.svc.Sweep(ctx))
			worker := pullReviewFixtureRole(t, ff, domain.RunWorker)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *worker.Run, "work")))(t)
			d = ff.dossier(d.ID)

			pull := func(role domain.RunRole) PullLeaseResult {
				return unwrap(ff.svc.PullLease(ctx, ff.nodeAct, acceptancePull(ff.node.ID, d, role)))(t)
			}
			if name == "no checks" {
				if !pull(domain.RunReviewer).Leased {
					t.Fatal("delivery without checks did not lease its review")
				}
				return
			}
			if res := pull(domain.RunReviewer); res.Leased {
				t.Fatal("review leased before the required check passed")
			}
			ff.clock.at = ff.clock.at.Add(16 * time.Minute)
			pool()
			check(t, ff.svc.Sweep(ctx))
			for _, alert := range ff.db.tx.alerts {
				if alert.RootCauseKey == "dispatch_stall:reviewer" {
					t.Fatal("review waiting for a required check raised dispatch_stall")
				}
			}
			const wait = "review is waiting for required checks"
			view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
			if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Token != wait {
				t.Fatalf("show wait = %+v", view.Wait)
			}
			found := false
			for _, line := range unwrap(ff.svc.Now(ctx, owner.ID))(t).Status {
				if line.DossierID == d.ID {
					found = line.Detail != nil && line.Detail.Token == wait
					break
				}
			}
			if !found {
				t.Fatal("status omitted the review wait")
			}

			verifier := pull(domain.RunVerifier)
			if !verifier.Leased {
				t.Fatal("required check did not lease")
			}
			if name == "fail" {
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeFailReceipt(*verifier.Run, d, "first failure")))(t)
				if pull(domain.RunReviewer).Leased {
					t.Fatal("review leased after the first failure while the check was owed again")
				}
				retry := pull(domain.RunVerifier)
				if !retry.Leased {
					t.Fatal("required check did not retry")
				}
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeFailReceipt(*retry.Run, d, "second failure")))(t)
				if res := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t); res.Leased && res.Run.Role == domain.RunReviewer {
					t.Fatal("review leased on a delivery rejected by its checks")
				}
				return
			}
			req := probeReceipt(*verifier.Run, d, domain.VerificationPass)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			if pull(domain.RunReviewer).Leased {
				t.Fatal("review leased with a required check still pending")
			}
			second := pull(domain.RunVerifier)
			if !second.Leased {
				t.Fatal("remaining required check did not lease")
			}
			secondReceipt := probeReceipt(*second.Run, d, domain.VerificationPass)
			secondReceipt.Probes[0].CheckID = "second"
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, secondReceipt))(t)
			review := pull(domain.RunReviewer)
			if !review.Leased || !strings.Contains(review.Reference.Text, "- check: pass") ||
				!strings.Contains(review.Reference.Text, string(req.Probes[0].EvidenceSHA256)) ||
				!strings.Contains(review.Reference.Text, "- review: awaiting this review") ||
				!strings.Contains(review.Reference.Text, "Search nowhere else") {
				t.Fatalf("review after the checks did not get its output location: %+v", review.Reference)
			}
		})
	}
}

// A verifier explicitly queued again can return while the review is still live.
func TestRequiredCheckFailureRevokesLiveReview(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	completeReviewProbe(t, ff, *pullCurrentVerifier(t, ff, d).Run, commit.SHA256)
	review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	failRepeatedReviewCheck(t, ff, d)

	late := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
	if _, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, late); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("late review receipt returned %v, want stale epoch", err)
	}
	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	for _, run := range view.Runs {
		if run.ID == review.Run.ID && (run.Outcome == nil || *run.Outcome != domain.RunCancelled) {
			t.Fatalf("review outcome = %v, want cancelled", run.Outcome)
		}
	}
	equal(t, "first failure leaves the delivery awaiting retry", ff.dossier(d.ID).State, domain.DossierDelivered)
	retry := pullReviewFixtureRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *retry.Run, commit.SHA256)
	pullReviewFixtureRole(t, ff, domain.RunReviewer)
}

func TestReworkReviewUsesApprovedPatch(t *testing.T) {
	ff, d, approved := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	completeReviewProbe(t, ff, *pullCurrentVerifier(t, ff, d).Run, approved.SHA256)
	_, _ = reviewed(t, ff, *pullReviewFixtureRole(t, ff, domain.RunReviewer).Run, approved.SHA256, domain.DecisionApprove, nil)
	failRepeatedReviewCheck(t, ff, d)
	failRepeatedReviewCheck(t, ff, d)
	ff.steer(ff.dossier(d.ID), domain.SteerApproach, domain.SteerPayload{Approach: ptr("Repair the failing check")})

	changed := artifact(domain.ArtifactCommit, "changed delivery")
	worker := pullReviewFixtureRole(t, ff, domain.RunWorker)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, changed)))(t)
	completeReviewProbe(t, ff, *pullCurrentVerifier(t, ff, d).Run, changed.SHA256)
	review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	equal(t, "patch comparison", review.ConflictReview, true)
	equal(t, "previously approved commit", review.ReviewedSHA256s["repo-1"], approved.SHA256)
	if !strings.Contains(review.Brief, "Judge only what changed since the approved delivery.") {
		t.Fatalf("review brief does not limit the review to the approved patch delta: %s", review.Brief)
	}
}

func failRepeatedReviewCheck(t *testing.T, ff *fleetFixture, d domain.Dossier) {
	t.Helper()
	ctx := t.Context()
	check(t, ff.svc.(*service).update(ctx, l0, func(c command) error { return c.scheduleProbeRetry(d) }))
	verifier := pullCurrentVerifier(t, ff, d)
	req := probeFailReceipt(*verifier.Run, d, "failed in "+string(verifier.Run.ID))
	req.Probes[0].CheckID = "probe-1"
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
}

func pullCurrentVerifier(t *testing.T, ff *fleetFixture, d domain.Dossier) PullLeaseResult {
	t.Helper()
	d = ff.dossier(d.ID)
	got := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, acceptancePull(ff.node.ID, d, domain.RunVerifier)))(t)
	if !got.Leased {
		t.Fatal("required check did not lease")
	}
	return got
}
