package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

func TestReviewWaitsForMeasuredChecks(t *testing.T) {
	for _, tc := range []struct {
		name         string
		durations    []float64
		wait         bool
		rejectChecks bool
	}{
		{name: "equal estimates", durations: []float64{20_000, 30_000, 90_000}, wait: true},
		{name: "failed checks", durations: []float64{10_000}, wait: true, rejectChecks: true},
		{name: "long checks", durations: []float64{60_000}},
		{name: "no data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
			ff.db.tx.reviewDurations, ff.db.tx.checkDurations = []float64{30_000}, tc.durations
			pool := func() {
				unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
					PoolID: "review-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"},
					OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
				}))(t)
			}
			pool()

			draft := ff.draft()
			draft.Intent.Acceptance = []domain.Check{
				{ID: "check", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."},
				{ID: "review", Kind: domain.CheckReview, Required: true, Spec: "Review the delivery"},
			}
			d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
			check(t, ff.svc.Sweep(ctx))
			worker := pullReviewFixtureRole(t, ff, domain.RunWorker)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *worker.Run, "work")))(t)
			d = ff.dossier(d.ID)

			pull := func(role domain.RunRole) PullLeaseResult {
				return unwrap(ff.svc.PullLease(ctx, ff.nodeAct, acceptancePull(ff.node.ID, d, role)))(t)
			}
			if tc.wait {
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
			}

			verifier := pull(domain.RunVerifier)
			if !verifier.Leased {
				t.Fatal("required check did not lease")
			}
			if !tc.wait {
				review := pull(domain.RunReviewer)
				if !review.Leased || !strings.Contains(review.Reference.Text, "- check: running") {
					t.Fatalf("parallel review did not see the running check: %+v", review.Reference)
				}
				return
			}
			if tc.rejectChecks {
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeFailReceipt(*verifier.Run, d, "first failure")))(t)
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
