package kernel

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func reviewFixture(t *testing.T, tier domain.ComplexityTier, weight domain.Weight, lines int) (*fleetFixture, domain.Dossier, domain.Artifact) {
	ff := newFleetFixture(t)
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "review-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"}, AllowedRepos: []domain.ID{"repo-1"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.ComplexityTier, draft.Weight = &tier, weight
	draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
	check(t, ff.svc.Sweep(t.Context()))
	worker := pullReviewFixtureRole(t, ff, domain.RunWorker)
	commit := artifact(domain.ArtifactCommit, "synthetic delivery")
	req := receipt(*worker.Run, commit)
	req.ChangedPaths = []string{"pkg/example.go"}
	if lines > 0 {
		req.FileStats = []domain.FileStat{{Path: "pkg/example.go", Added: lines}}
	}
	if weight == domain.WeightLight {
		// Observed deliveries keep their original weight under SPEC 4.4.
		req.Artifacts, req.DeliverySHA256 = nil, nil
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
		ff.claimObservedCommit(d, commit)
	} else {
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	}
	return ff, ff.dossier(d.ID), commit
}

func pullReviewFixtureRole(t *testing.T, ff *fleetFixture, role domain.RunRole) PullLeaseResult {
	t.Helper()
	pull := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if pull.Run == nil || pull.Run.Role != role {
		t.Fatalf("wanted %s, got %+v", role, pull.Run)
	}
	return pull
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
	return req
}

func TestReviewRejectionReasonReachesRework(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	ctx := t.Context()
	ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
	}))(t)
	review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	const reason = "pkg/example.go:12 drops alice's input.\npkg/example.go:24 logs bob@example.invalid."
	const findings = "pkg/example.go:12 drops alice's input.\npkg/example.go:24 logs [REDACTED_EMAIL]."
	req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionReject)
	req.Review.Reason = reason
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "synthetic review transcript")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
	d = ff.dossier(d.ID)
	equal(t, "review block waits on L2", d.WaitingOn, domain.WaitL2)
	equal(t, "redacted reject reason in approach", d.Approach, "Reviewer requested changes:\n"+findings)

	ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
	check(t, ff.svc.Sweep(ctx))
	coordinator := pullReviewFixtureRole(t, ff, domain.RunCoordinator)
	var pack coord.ContextPack
	check(t, json.Unmarshal([]byte(coordinator.Brief), &pack))
	equal(t, "one triggered dossier", len(pack.Triggered), 1)
	equal(t, "approach in coordinator pack", pack.Triggered[0].Dossier.Approach, d.Approach)
	equal(t, "review wake cause", pack.Triggers[0].Cause, domain.WakeReviewBlock)

	res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
		RunID: coordinator.Run.ID, LeaseEpoch: coordinator.Run.LeaseEpoch,
		Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: d.Rev, Decision: domain.CoordPatch, Brief: findings},
	}))(t)
	equal(t, "coordinator decision applied", res.Applied, true)
	check(t, ff.svc.Sweep(ctx))
	worker := pullReviewFixtureRole(t, ff, domain.RunWorker)
	if !strings.Contains(worker.Brief, findings) {
		t.Fatalf("worker brief missing findings: %q", worker.Brief)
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
			ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
			review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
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
			reviewed, _, err := dispatch.DeliveryProgress(t.Context(), &ff.db.tx, ff.dossier(d.ID))
			check(t, err)
			pull := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if reviewed || pull.Run != nil && pull.Run.Role == domain.RunMerge {
				t.Fatalf("unsafe review advanced publication: reviewed=%v run=%+v", reviewed, pull.Run)
			}
			if tc.decision == domain.DecisionReject {
				equal(t, "review rejection enters rework", ff.dossier(d.ID).State, domain.DossierRunning)
			} else {
				equal(t, "missing conclusion keeps delivery pending", ff.dossier(d.ID).State, domain.DossierDelivered)
			}
			equal(t, "receipt without reason keeps approach", ff.dossier(d.ID).Approach, d.Approach)
		})
	}
	for _, tc := range []struct {
		stage  string
		change bool
	}{
		{stage: "enqueue"}, {stage: "pending merge"}, {stage: "merge lease"}, {stage: "protected publication"},
		{stage: "enqueue", change: true}, {stage: "pending merge", change: true},
		{stage: "merge lease", change: true}, {stage: "protected publication", change: true},
	} {
		stage, name := tc.stage, "denied"
		if tc.change {
			name = "contradicted"
		}
		t.Run(name+" after "+stage, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
			review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			if stage != "enqueue" {
				completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
			}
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
				publish = reviewPublicationRequest(d, pullReviewFixtureRole(t, ff, domain.RunMerge), commit.SHA256)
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
			case "enqueue":
				completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
				for _, run := range ff.db.tx.runs {
					if run.Role == domain.RunMerge {
						t.Fatalf("denied approval queued merge: %+v", run)
					}
				}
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

	t.Run("blocking finding after enqueue", func(t *testing.T) {
		ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
		review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
		probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
		completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
		unwrap(ff.svc.RecordVerdict(t.Context(), actorFor(*review.Run), VerdictRequest{
			DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
			Decision: domain.DecisionReject, Severity: ptr(domain.SeverityP1),
			ProductionScenario: "the synthetic input reaches the affected branch",
			Provenance:         domain.VerdictAgent, IdempotencyKey: "late-finding",
		}))(t)
		pull := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "pending merge held", pull.Leased, false)
		equal(t, "review finding enters rework", ff.dossier(d.ID).State, domain.DossierRunning)
	})

}

func TestApprovedAndExemptDeliveryPublication(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tier   domain.ComplexityTier
		weight domain.Weight
		lines  int
		review bool
	}{
		{"approved", domain.ComplexityM, domain.WeightStandard, 250, true},
		{"missing stats requires review", domain.ComplexityS, domain.WeightStandard, 0, true},
		{"small", domain.ComplexityS, domain.WeightStandard, 200, false},
		{"light", domain.ComplexityM, domain.WeightLight, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, tc.tier, tc.weight, tc.lines)
			if tc.review {
				review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
				req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
				req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
				unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
				unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
				v := unwrap(ff.db.tx.Verdicts(t.Context(), d.ID))(t)
				if len(v) != 1 || v[0].Principal.ID != review.Run.ID || v[0].Decision != domain.DecisionApprove {
					t.Fatalf("review verdicts = %+v", v)
				}
				// Concrete P2/P3 findings and a P1 without a scenario remain advisory.
				for _, severity := range []*domain.Severity{ptr(domain.SeverityP2), ptr(domain.SeverityP3), ptr(domain.SeverityP1), nil} {
					scenario := "a synthetic production case"
					key := "no-severity"
					if severity != nil {
						key = string(*severity)
						if *severity == domain.SeverityP1 {
							scenario = ""
						}
					}
					unwrap(ff.svc.RecordVerdict(t.Context(), actorFor(*review.Run), VerdictRequest{
						DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
						Decision: domain.DecisionReject, Severity: severity, ProductionScenario: scenario,
						Provenance: domain.VerdictAgent, IdempotencyKey: key,
					}))(t)
				}
			}
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			noMerge := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if noMerge.Leased {
				t.Fatalf("leased before required probe completed: %+v", noMerge.Run)
			}
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
			merge := pullReviewFixtureRole(t, ff, domain.RunMerge)
			req := reviewPublicationRequest(d, merge, commit.SHA256)
			permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t)
			if !permit.Allowed {
				t.Fatalf("publication blocked: %s", permit.Reason)
			}
			unwrap(ff.svc.RecordSideEffect(t.Context(), ff.nodeAct, RecordSideEffectRequest{
				OpID: req.OpID, RunID: req.RunID, LeaseEpoch: req.LeaseEpoch, LeaseNonce: req.LeaseNonce,
				State: domain.SideEffectCommitted, ResultRef: string(commit.SHA256),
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
		Publish: &MergeRefUpdate{RepoID: "repo-1", OldOID: strings.Repeat("a", 40), NewOID: string(hash)},
	}
}

func TestSameIntentReplacementNeedsFreshReview(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
	req := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionApprove)
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	lease := pullReviewFixtureRole(t, ff, domain.RunMerge)

	next := artifact(domain.ArtifactCommit, "replacement delivery")
	ff.claimObservedCommit(ff.dossier(d.ID), next)
	current := ff.dossier(d.ID)
	equal(t, "same intent", current.Intent.Rev, d.Intent.Rev)
	equal(t, "replacement artifact", current.Delivery.ArtifactSHA256, next.SHA256)
	old := reviewPublicationRequest(d, lease, commit.SHA256)
	permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, old))(t)
	equal(t, "prior merge held", permit.Allowed, false)
	reviewed, _, err := dispatch.DeliveryProgress(t.Context(), &ff.db.tx, current)
	check(t, err)
	equal(t, "prior review does not clear replacement", reviewed, false)
	fresh := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	equal(t, "fresh review is a different run", fresh.Run.ID == review.Run.ID, false)
}
