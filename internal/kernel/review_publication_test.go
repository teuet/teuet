package kernel

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

const reviewDeliveryOID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func reviewFixture(t *testing.T, tier domain.ComplexityTier, lines int, extra ...domain.Check) (*fleetFixture, domain.Dossier, domain.Artifact) {
	ff := newFleetFixture(t)
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "review-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"}, AllowedRepos: []domain.ID{"repo-1"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.ComplexityTier = &tier
	draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: tier == domain.ComplexityS}}
	draft.Intent.Acceptance = append(draft.Intent.Acceptance, extra...)
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
	check(t, ff.svc.Sweep(t.Context()))
	worker := pullRole(t, ff, domain.RunWorker)
	commit := unwrap(plugin.PutCommit(t.TempDir(), reviewDeliveryOID))(t)
	req := receipt(*worker.Run, commit)
	req.ChangedPaths = []string{"pkg/example.go"}
	req.SessionID, req.ContextTokens = "writer-session", ptr(int64(1000))
	if lines > 0 {
		req.FileStats = []domain.FileStat{{Path: "pkg/example.go", Added: lines}}
	}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	return ff, ff.dossier(d.ID), commit
}

// pullRole returns the next lease of role. The landing, checks and review of a delivery
// start together, so leases of other roles are kept for the call that asks for them.
func pullRole(t *testing.T, ff *fleetFixture, role domain.RunRole) PullLeaseResult {
	t.Helper()
	for i, kept := range ff.kept {
		if kept.Run.Role == role && ff.db.tx.runs[kept.Run.ID].EndedAt == nil {
			ff.kept = slices.Delete(ff.kept, i, i+1)
			return kept
		}
	}
	for range 8 {
		pull := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if pull.Run == nil {
			break
		}
		if pull.Run.Role == role {
			return pull
		}
		ff.kept = append(ff.kept, pull)
	}
	t.Fatalf("wanted %s, got no lease", role)
	return PullLeaseResult{}
}

func passReviewProbe(t *testing.T, ff *fleetFixture, commit domain.Hash) {
	t.Helper()
	completeReviewProbe(t, ff, *pullRole(t, ff, domain.RunVerifier).Run, commit)
}

func completeReviewProbe(t *testing.T, ff *fleetFixture, run domain.Run, commit domain.Hash) {
	t.Helper()
	evidence := artifact(domain.ArtifactLog, "synthetic passing probe")
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{DeliverySHA256: commit, CheckID: "probe-1",
			EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass}},
	}))(t)
}

// Decode the receipt wire format so the regression tests compile on the original revision.
func dispositionReceipt(t *testing.T, run domain.Run, hash domain.Hash, decision domain.Decision) RunReceipt {
	t.Helper()
	req := RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}
	raw := []byte(`{"Review":{"ArtifactSHA256":"` + string(hash) + `","Decision":"` + string(decision) + `"}}`)
	check(t, json.Unmarshal(raw, &req))
	if decision == domain.DecisionReject {
		req.Review.Findings = findings("pkg/example.go:1 is wrong")
	}
	return req
}

// findings returns one blocking finding for each scenario.
func findings(scenarios ...string) (out []domain.ReviewFinding) {
	for _, scenario := range scenarios {
		out = append(out, domain.ReviewFinding{Location: "pkg/example.go:12", Reach: domain.ReachOrdinary, Effect: domain.EffectFails, FixLines: ptr(2), Scenario: scenario})
	}
	return out
}

func TestReviewRejectionReasonReachesRework(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
	}))(t)
	passReviewProbe(t, ff, commit.SHA256)
	review := pullRole(t, ff, domain.RunReviewer)
	const facts = " (pkg/example.go:12; ordinary, fails, fix_lines 2)"
	const reason = "Alice's input is dropped" + facts + "\nThe log shows [REDACTED_EMAIL]" + facts
	req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionReject)
	req.Review.Findings = findings("Alice's input is dropped", "The log shows bob@example.invalid")
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "synthetic review transcript")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	equal(t, "same instant", view.Dossier.Delivery.DeliveredAt, view.Verdicts[0].CreatedAt)
	equal(t, "ordinary rejection leaves the delivery earlier", view.Present.DeliveryCurrent, false)
	equal(t, "earlier verdict", len(view.Present.VerdictIDs), 0)
	equal(t, "earlier checks", len(view.CurrentProbes), 0)
	equal(t, "still sent back", view.Return != nil, true)
	d = ff.dossier(d.ID)
	equal(t, "the first rejection charges one rework", domain.ReworkAttempts(d), 1)
	equal(t, "the first rejection skips the coordinator", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
	worker := pullRole(t, ff, domain.RunWorker)
	equal(t, "rework resumes the writer", worker.Run.SessionID, "writer-session")
	for _, want := range []string{reason, "leave the delivery unchanged"} {
		if !strings.Contains(worker.Run.ResumeBriefDelta, want) {
			t.Fatalf("writer delta missing %q: %s", want, worker.Run.ResumeBriefDelta)
		}
	}

	const answer = "The input is filtered as the goal requires."
	recordUnchangedRework(t, ff, worker, commit.SHA256, answer)
	d = ff.dossier(d.ID)
	equal(t, "rejected delivery stays in work", d.State, domain.DossierRunning)
	equal(t, "the answer adds no rework charge", domain.ReworkAttempts(d), 1)
	status := unwrap(dispatch.DeliveryReview(ctx, &ff.db.tx, d))(t)
	equal(t, "the rejection still stands", status.ExplicitRejection, true)
	pack := reworkWakePack(t, ff, answer)
	if !strings.Contains(pack.Triggered[0].Dossier.Approach, reason) {
		t.Fatalf("coordinator did not get the review: %+v", pack.Triggered[0])
	}
}

func TestFailedMergeQueuesWaitingReviewRework(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	draft := ff.repoDraft()
	draft.Intent.Acceptance = []domain.Check{{ID: "review", Kind: domain.CheckReview, Spec: "review", Required: true}}
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"},
		OK: true, AllowedRepos: []domain.ID{"repo-1"},
	}))(t)
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := pullRole(t, ff, domain.RunWorker)
	commit := artifact(domain.ArtifactCommit, "delivery under review")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	landing := pullRole(t, ff, domain.RunMerge)
	permit := reviewPublicationRequest(d, landing, reviewDeliveryOID)
	equal(t, "merge permit", unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, permit))(t).Allowed, true)
	review := pullRole(t, ff, domain.RunReviewer)
	reject := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionReject)
	reject.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "synthetic review transcript")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, reject))(t)
	equal(t, "rework waits for the merge", ff.dossier(d.ID).State, domain.DossierDelivered)

	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: permit.OpID, RunID: permit.RunID, LeaseEpoch: permit.LeaseEpoch, LeaseNonce: permit.LeaseNonce,
		State: domain.SideEffectFenceRejected, Reason: merge.ReasonRefTransactionRejected,
	}))(t)
	failed := RunReceipt{
		RunID: permit.RunID, LeaseEpoch: permit.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure",
	}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, failed))(t)
	equal(t, "rework starts when the merge ends", ff.dossier(d.ID).State, domain.DossierRunning)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, failed))(t)
	runs := unwrap(ff.db.tx.Runs(ctx, &d.ID))(t)
	active := slices.DeleteFunc(runs, func(run domain.Run) bool { return run.EndedAt != nil })
	equal(t, "one open rework after receipt retry", len(active), 1)
	equal(t, "the open run is a worker", active[0].Role, domain.RunWorker)
	if run := active[0]; run.Provenance == nil || *run.Provenance != domain.RunFromRework {
		t.Fatalf("worker %s was not queued for rework", run.ID)
	}
}

func TestRequiredReviewBlocksUnsafePublication(t *testing.T) {
	for _, tc := range []struct {
		name          string
		decision      domain.Decision
		staleArtifact bool
		bare          bool
	}{
		{name: "pkg/example.go:2 looks good"},
		{name: "pkg/example.go:2 P1 request changes"},
		{name: "explicit changes", decision: domain.DecisionReject},
		{name: "approval without evidence", decision: domain.DecisionApprove, bare: true},
		{name: "malformed", decision: "anything"},
		{name: "stale artifact", decision: domain.DecisionApprove, staleArtifact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
			probe := pullRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
			review := pullRole(t, ff, domain.RunReviewer)
			hash := commit.SHA256
			if tc.staleArtifact {
				hash = artifact(domain.ArtifactCommit, "previous delivery").SHA256
			}
			req := RunReceipt{RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded}
			if tc.decision != "" {
				req = dispositionReceipt(t, *review.Run, hash, tc.decision)
			}
			if !tc.bare {
				req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, tc.name)}
			}
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
			progress, err := dispatch.DeliveryProgress(t.Context(), &ff.db.tx, ff.dossier(d.ID))
			check(t, err)
			pull := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if progress.Cleared || pull.Run != nil && pull.Run.Role == domain.RunMerge {
				t.Fatalf("unsafe review advanced publication: reviewed=%v run=%+v", progress.Cleared, pull.Run)
			}
			if tc.decision == domain.DecisionReject {
				equal(t, "review rejection enters rework", ff.dossier(d.ID).State, domain.DossierRunning)
			} else {
				equal(t, "missing conclusion keeps delivery pending", ff.dossier(d.ID).State, domain.DossierDelivered)
			}
		})
	}
	for _, tc := range []struct {
		stage  string
		change bool
	}{
		{stage: "pending merge"}, {stage: "merge lease"}, {stage: "protected publication"},
		{stage: "pending merge", change: true},
		{stage: "merge lease", change: true}, {stage: "protected publication", change: true},
	} {
		stage, name := tc.stage, "denied"
		if tc.change {
			name = "contradicted"
		}
		t.Run(name+" after "+stage, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
			passReviewProbe(t, ff, commit.SHA256)
			review := pullRole(t, ff, domain.RunReviewer)
			req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
			req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			stale := req
			stale.LeaseEpoch++
			_, err := ff.svc.RecordReceipt(t.Context(), ff.nodeAct, stale)
			equal(t, "stale epoch", errors.Is(err, ErrStaleEpoch), true)
			_, err = ff.svc.RecordReceipt(t.Context(), owner, req)
			equal(t, "foreign principal", errors.Is(err, ErrForbidden), true)
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
			_, err = ff.svc.RecordReceipt(t.Context(), ff.nodeAct,
				dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionReject))
			equal(t, "changed receipt conflicts", errors.Is(err, store.ErrConflict), true)

			var publish CheckSideEffectRequest
			if stage == "merge lease" || stage == "protected publication" {
				publish = reviewPublicationRequest(d, pullRole(t, ff, domain.RunMerge), commit.SHA256)
			}
			if stage == "protected publication" {
				permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, publish))(t)
				equal(t, "initial permit", permit.Allowed, true)
				unwrap(ff.svc.RecordSideEffect(t.Context(), ff.nodeAct, RecordSideEffectRequest{
					OpID: publish.OpID, RunID: publish.RunID, LeaseEpoch: publish.LeaseEpoch, LeaseNonce: publish.LeaseNonce,
					State: domain.SideEffectCommitted, ResultRef: string(commit.SHA256),
				}))(t)
			}

			// Keep the candidate live so each gate is exercised before reconciliation.
			verdicts := unwrap(ff.db.tx.Verdicts(t.Context(), d.ID))(t)
			equal(t, "one bound verdict", len(verdicts), 1)
			if tc.change {
				v := domain.Verdict{
					ID: ff.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
					Principal: actorFor(*review.Run), Provenance: domain.VerdictAgent, Decision: domain.DecisionModify,
					Severity: ptr(domain.SeverityP1), ProductionScenario: "valid input is rejected",
					IdempotencyKey: "contradiction", CreatedAt: ff.clock.at,
				}
				ev := processorEvent(ff.ids, domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID, ff.clock.at)
				check(t, ff.db.tx.InsertVerdict(t.Context(), v, ev))
			} else {
				ev := processorEvent(ff.ids, domain.EventVerdictDenied, domain.EntityVerdict, verdicts[0].ID, &d.ID, ff.clock.at)
				check(t, ff.db.tx.DenyVerdict(t.Context(), verdicts[0].ID, ff.clock.at, ev))
			}
			switch stage {
			case "pending merge":
				pull := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
				equal(t, "pending merge held", pull.Leased, false)
			case "merge lease":
				permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, publish))(t)
				equal(t, "permit denied", permit.Allowed, false)
				publish.Publish = nil
				permit = unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, publish))(t)
				equal(t, "bare permit denied", permit.Allowed, false)
			case "protected publication":
				unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{
					RunID: publish.RunID, LeaseEpoch: publish.LeaseEpoch, Outcome: domain.RunSucceeded,
				}))(t)
				equal(t, "confirmation held", ff.dossier(d.ID).State, domain.DossierRunning)
			}
		})
	}

	t.Run("changes requested after enqueue", func(t *testing.T) {
		ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
		passReviewProbe(t, ff, commit.SHA256)
		review := pullRole(t, ff, domain.RunReviewer)
		req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
		unwrap(ff.svc.RecordVerdict(t.Context(), actorFor(*review.Run), VerdictRequest{
			DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
			Decision: domain.DecisionModify, Reason: "the synthetic input reaches the affected branch",
			Provenance: domain.VerdictAgent, IdempotencyKey: "late-request",
		}))(t)
		writer := pullRole(t, ff, domain.RunWorker)
		if !strings.Contains(writer.Run.ResumeBriefDelta, "the synthetic input reaches the affected branch") {
			t.Fatalf("writer delta missing the change request: %q", writer.Run.ResumeBriefDelta)
		}
		equal(t, "review finding enters rework", ff.dossier(d.ID).State, domain.DossierRunning)
	})

}

func TestApprovedAndExemptDeliveryPublication(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tier   domain.ComplexityTier
		lines  int
		review bool
	}{
		{"approved", domain.ComplexityM, 250, true},
		{"missing stats requires review", domain.ComplexityS, 0, true},
		{"small", domain.ComplexityS, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, tc.tier, tc.lines)
			probe := pullRole(t, ff, domain.RunVerifier)
			noMerge := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if noMerge.Leased {
				t.Fatalf("leased before required probe completed: %+v", noMerge.Run)
			}
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
			if tc.review {
				review := pullRole(t, ff, domain.RunReviewer)
				req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
				req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
				unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
				unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
				v := unwrap(ff.db.tx.Verdicts(t.Context(), d.ID))(t)
				if len(v) != 1 || v[0].Principal.ID != review.Run.ID || v[0].Decision != domain.DecisionApprove {
					t.Fatalf("review verdicts = %+v", v)
				}
				// A remark beside the review's own conclusion blocks nothing, whatever its grade.
				unwrap(ff.svc.RecordVerdict(t.Context(), actorFor(*review.Run), VerdictRequest{
					DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
					Decision: domain.DecisionReject, Severity: ptr(domain.SeverityP1), ProductionScenario: "a synthetic production case",
					Provenance: domain.VerdictAgent, IdempotencyKey: "remark",
				}))(t)
			}

			merge := pullRole(t, ff, domain.RunMerge)
			req := reviewPublicationRequest(d, merge, domain.Hash(reviewDeliveryOID))
			permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t)
			if !permit.Allowed {
				t.Fatalf("publication blocked: %s", permit.Reason)
			}
			unwrap(ff.svc.RecordSideEffect(t.Context(), ff.nodeAct, RecordSideEffectRequest{
				OpID: req.OpID, RunID: req.RunID, LeaseEpoch: req.LeaseEpoch, LeaseNonce: req.LeaseNonce,
				State: domain.SideEffectCommitted, ResultRef: reviewDeliveryOID,
			}))(t)
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{
				RunID: req.RunID, LeaseEpoch: req.LeaseEpoch, Outcome: domain.RunSucceeded,
			}))(t)
			equal(t, "confirmed", ff.dossier(d.ID).State, domain.DossierConfirmed)
		})
	}
}

func reviewPublicationRequest(d domain.Dossier, run PullLeaseResult, hash domain.Hash) CheckSideEffectRequest {
	const ref = "refs/heads/main"
	return CheckSideEffectRequest{
		OpID: domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, ref), DossierID: d.ID,
		RunID: run.Run.ID, LeaseEpoch: run.Run.LeaseEpoch, LeaseNonce: run.LeaseNonce, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: ref,
		Publish: &MergeRefUpdate{RepoID: "repo-1", NewOID: string(hash)},
	}
}

func TestSameIntentReplacementNeedsFreshReview(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	probe := pullRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
	review := pullRole(t, ff, domain.RunReviewer)
	req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	lease := pullRole(t, ff, domain.RunMerge)

	next := artifact(domain.ArtifactCommit, "replacement delivery")
	ff.observeCommit(ff.dossier(d.ID), next)
	current := ff.dossier(d.ID)
	equal(t, "same intent", current.Intent.Rev, d.Intent.Rev)
	equal(t, "replacement artifact", current.Delivery.ArtifactSHA256, next.SHA256)
	old := reviewPublicationRequest(d, lease, commit.SHA256)
	permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, old))(t)
	equal(t, "prior merge held", permit.Allowed, false)
	progress, err := dispatch.DeliveryProgress(t.Context(), &ff.db.tx, current)
	check(t, err)
	equal(t, "prior review does not clear replacement", progress.Cleared, false)
	passReviewProbe(t, ff, next.SHA256)
	fresh := pullRole(t, ff, domain.RunReviewer)
	equal(t, "fresh review is a different run", fresh.Run.ID == review.Run.ID, false)
}

func TestRetryAtReworkCapKeepsReviewFindings(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
	times := domain.WakeRules[domain.WakeReviewBlock].Times
	d = ff.dossier(d.ID)
	d.ReworkCount, d.Attempts = times, countedAttempts(d, times)
	put(&ff.db.tx.dossiers, d.ID, d)
	probe := pullRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
	review := pullRole(t, ff, domain.RunReviewer)
	req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionReject)
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "synthetic review transcript")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

	ask := openAskFor(t, ff.svc, ctx, d.ID)
	unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry", Reason: "Fix only this."}))(t)
	worker := pullRole(t, ff, domain.RunWorker)
	for _, want := range []string{"Approach: Reviewer requested changes:\npkg/example.go:1 is wrong", ask.Question, "Reason given with retry: Fix only this."} {
		if !strings.Contains(worker.Brief, want) {
			t.Errorf("retry brief lacks %q: %s", want, worker.Brief)
		}
	}
}
