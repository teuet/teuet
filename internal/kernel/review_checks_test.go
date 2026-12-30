package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestReviewStartsBesideRequiredChecks(t *testing.T) {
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
			worker := pullRole(t, ff, domain.RunWorker)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *worker.Run, "work")))(t)
			d = ff.dossier(d.ID)

			pull := func(role domain.RunRole) PullLeaseResult {
				return unwrap(ff.svc.PullLease(ctx, ff.nodeAct, acceptancePull(ff.node.ID, d, role)))(t)
			}
			review := pull(domain.RunReviewer)
			if !review.Leased {
				t.Fatal("the review did not start with the delivery")
			}
			if name == "no checks" {
				return
			}
			if !strings.Contains(review.Reference.Text, "- check: pending") {
				t.Fatalf("the review does not say that its checks are pending: %+v", review.Reference)
			}

			verifier := pull(domain.RunVerifier)
			if !verifier.Leased {
				t.Fatal("required check did not lease")
			}
			if name == "fail" {
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeFailReceipt(*verifier.Run, d, "first failure")))(t)
				if run := ff.db.tx.runs[review.Run.ID]; run.EndedAt == nil {
					t.Fatal("the review went on after a required check failed")
				}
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
			second := pull(domain.RunVerifier)
			if !second.Leased {
				t.Fatal("remaining required check did not lease")
			}
			secondReceipt := probeReceipt(*second.Run, d, domain.VerificationPass)
			secondReceipt.Probes[0].CheckID = "second"
			objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
			ff.svc.(*service).cfg.CAS = objects
			secondReceipt.Artifacts[0] = casArtifact(t, objects, domain.ArtifactAcceptanceReceipt, `{"result":"pass"}`)
			secondReceipt.Probes[0].EvidenceSHA256 = secondReceipt.Artifacts[0].SHA256
			const skipped = "red on the base already, skipped: example.invalid/alice.TestAlice"
			scoped := casArtifact(t, objects, domain.ArtifactAcceptanceReceipt,
				`{"result":"pass","exit_code":1,"scoped":{"skipped_broken_base":["example.invalid/alice"],"reason":"`+skipped+`"}}`)
			secondReceipt.Artifacts = append(secondReceipt.Artifacts, scoped)
			secondReceipt.Probes = append(secondReceipt.Probes, ProbeEvidence{
				DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: domain.ScopedCheckID,
				EvidenceSHA256: scoped.SHA256, Result: domain.VerificationPass,
			})
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, secondReceipt))(t)
			view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
			if !slices.ContainsFunc(view.ProbeResults, func(p domain.ProbeResult) bool { return view.ProbeFailures[p.ID] == skipped }) {
				t.Fatalf("show did not include the skipped test: %+v", view.ProbeFailures)
			}
			if brief := unwrap(coord.CheckBrief(ctx, &ff.db.tx, d))(t); !strings.Contains(brief, skipped) {
				t.Fatalf("coordinator did not get the skipped test: %q", brief)
			}
			if failed := unwrap(coord.FailedChecks(ctx, &ff.db.tx, d))(t); failed != "" {
				t.Fatalf("skipped test was treated as a failed check: %q", failed)
			}
			ref := dispatch.Reference{}
			check(t, dispatch.AddReviewChecks(ctx, &ff.db.tx, d, &ref))
			if !strings.Contains(ref.Text, "- check: pass") ||
				!strings.Contains(ref.Text, string(req.Probes[0].EvidenceSHA256)) ||
				!strings.Contains(ref.Text, "- review: awaiting this review") ||
				!strings.Contains(ref.Text, "Search nowhere else") ||
				!strings.Contains(ref.Text, skipped) ||
				!slices.Contains(ref.CheckOutputs, scoped.SHA256) {
				t.Fatalf("a review after the checks does not get their output location: %+v", ref)
			}
		})
	}
}

func TestReviewWaitShowsWhatHoldsTheCheck(t *testing.T) {
	start := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	svc, db, kr, _, node := newSteerReachFixture(t, start)
	ctx := t.Context()
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Check the change",
			Acceptance: []domain.Check{{ID: "smoke", Kind: domain.CheckProbe, Required: true, Spec: "go test"}}},
	}))(t)
	d = DeliverForTest(t, db, svc, d, start)

	show := func(t *testing.T, token, cause string) {
		t.Helper()
		view := unwrap(svc.DossierView(ctx, d.ID))(t)
		if view.Wait == nil || view.Wait.Detail == nil {
			t.Fatal("item has no wait")
		}
		equal(t, "item wait", view.Wait.Detail.Token, token)
		now := unwrap(svc.Now(ctx, owner.ID))(t)
		i := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID == d.ID })
		if i < 0 || now.Status[i].Detail == nil {
			t.Fatal("status has no item wait")
		}
		equal(t, "status wait", now.Status[i].Detail.Token, token)
		brief := unwrap(svc.L3Brief(ctx, owner, owner.ID))(t)
		for _, shortage := range []*domain.CapacityShortages{now.Shortages, brief.Shortages} {
			if cause == "" {
				if shortage != nil {
					t.Fatalf("shortage = %+v, want none", shortage)
				}
			} else if shortage == nil || len(shortage.Waiting) != 1 || shortage.Waiting[0].Cause != cause || shortage.Waiting[0].Items != 1 {
				t.Fatalf("shortage = %+v, want one %s wait", shortage, cause)
			}
		}
	}
	beat := func(places int, memoryLimited bool, reason string) {
		t.Helper()
		unwrap(svc.Heartbeat(ctx, node, HeartbeatRequest{NodeID: node.ID,
			Capacity: &domain.NodeCapacity{More: 2, Verifiers: places, CheckMemoryLimited: memoryLimited, Reason: reason}}))(t)
	}
	beat(0, true, "memory")
	check(t, svc.Sweep(ctx))
	t.Run("memory", func(t *testing.T) {
		show(t, "waiting for verification on "+string(node.ID), domain.WaitMemory)
	})
	t.Run("routing rules", func(t *testing.T) {
		const block = dispatch.RoutingBlockPrefix + "review under the current rules"
		blocks := map[domain.RunRole]string{
			domain.RunReviewer: block,
			domain.RunVerifier: dispatch.RoutingBlockPrefix + "check under the current rules",
		}
		check(t, db.View(ctx, func(r store.Reader) error {
			for _, detail := range []*domain.WaitDetail{nil, {Token: domain.AcceptanceReview}} {
				wait := unwrap(routingWait(ctx, r, d, nil, blocks, domain.DossierWait{Detail: detail}))(t)
				if wait.Detail == nil {
					t.Fatal("item has no routing wait")
				}
				equal(t, "routing wait", wait.Detail.Token, block)
			}
			return nil
		}))
	})
	for _, tc := range []struct{ reason, cause string }{
		{"memory (1.5 GiB available)", domain.WaitMemory},
		{"CPU pressure (58.00% some stalls over one minute)", domain.WaitPressure},
		{"memory pressure (11.00% full stalls over one minute)", domain.WaitPressure},
		{"given limit (1 runs at once)", domain.WaitLimit},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			beat(0, tc.cause == domain.WaitMemory, "automatic"+domain.CheckCapacitySeparator+tc.reason)
			show(t, "waiting for "+tc.reason+" on "+string(node.ID)+" (verification)", tc.cause)
		})
	}
}

// A verifier explicitly queued again can return while the review is still live.
func TestRequiredCheckFailureRevokesLiveReview(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	completeReviewProbe(t, ff, *pullCurrentVerifier(t, ff, d).Run, commit.SHA256)
	review := pullRole(t, ff, domain.RunReviewer)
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
	retry := pullRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *retry.Run, commit.SHA256)
	pullRole(t, ff, domain.RunReviewer)
}

func TestReworkReviewUsesApprovedPatch(t *testing.T) {
	ff, d, approved := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	completeReviewProbe(t, ff, *pullCurrentVerifier(t, ff, d).Run, approved.SHA256)
	_, _ = reviewed(t, ff, *pullRole(t, ff, domain.RunReviewer).Run, approved.SHA256, domain.DecisionApprove, nil)
	failRepeatedReviewCheck(t, ff, d)
	failRepeatedReviewCheck(t, ff, d)
	ff.steer(ff.dossier(d.ID), domain.SteerApproach, domain.SteerPayload{Approach: ptr("Repair the failing check")})

	changed := artifact(domain.ArtifactCommit, "changed delivery")
	worker := pullRole(t, ff, domain.RunWorker)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, changed)))(t)
	completeReviewProbe(t, ff, *pullCurrentVerifier(t, ff, d).Run, changed.SHA256)
	review := pullRole(t, ff, domain.RunReviewer)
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
