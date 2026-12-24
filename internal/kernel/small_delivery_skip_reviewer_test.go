package kernel

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func hasDecisionReason(t *testing.T, ff *fleetFixture, id domain.ID, want string) bool {
	t.Helper()
	rows := unwrap(ff.db.tx.Audit(t.Context(), store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{domain.EventDossierTouched}}))(t)
	return slices.ContainsFunc(rows, func(row domain.AuditRow) bool { return row.Detail.ReasonCode == want })
}

func hasRoleRun(ff *fleetFixture, id domain.ID, role domain.RunRole) bool {
	for _, r := range ff.db.tx.runs {
		if r.DossierID != nil && *r.DossierID == id && r.Role == role {
			return true
		}
	}
	return false
}

func setupSmallS(t *testing.T, checks []domain.Check, added int) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "review-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-low", "fake-mid"}, AllowedRepos: []domain.ID{"repo-1"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.ComplexityTier = ptr(domain.ComplexityS)
	draft.Intent.Acceptance = checks
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "small-s-work")
	req := receipt(*worker.Run, commit)
	req.FileStats = []domain.FileStat{{Path: "pkg/login.go", Added: added, Deleted: 0}}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
	return ff, d, commit
}

// TestSmallSDeliveryReviewPolicy covers SPEC §4.4: a small (complexity S, <=200 lines) item is
// reviewed by default and skips review only when a required fail_on_base check proves the change.
func TestSmallSDeliveryReviewPolicy(t *testing.T) {
	t.Run("check true is reviewed", func(t *testing.T) {
		ff, d, _ := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true}}, 5)
		equal(t, "reviewer queued", hasRoleRun(ff, d.ID, domain.RunReviewer), true)
		equal(t, "reason noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliveryNoFailOnBase), true)
		equal(t, "skip not noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliverySkipsReviewer), false)
	})

	t.Run("check without fail_on_base is reviewed", func(t *testing.T) {
		ff, d, _ := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}, 15)
		equal(t, "reviewer queued", hasRoleRun(ff, d.ID, domain.RunReviewer), true)
		equal(t, "reason noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliveryNoFailOnBase), true)
	})

	t.Run("fail_on_base passes skips review", func(t *testing.T) {
		ff, d, commit := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}}, 15)
		equal(t, "no reviewer while fail_on_base pending", hasRoleRun(ff, d.ID, domain.RunReviewer), false)
		equal(t, "skip not noted before check passes", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliverySkipsReviewer), false)

		verifier := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "verifier leased first", verifier.Run.Role, domain.RunVerifier)
		evidence := artifact(domain.ArtifactLog, "fob-pass")
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evidence},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit.SHA256, CheckID: "c1", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
			}},
		}))(t)

		equal(t, "no reviewer queued after pass", hasRoleRun(ff, d.ID, domain.RunReviewer), false)
		equal(t, "merge queued", hasRoleRun(ff, d.ID, domain.RunMerge), true)
		equal(t, "skip reason noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliverySkipsReviewer), true)
	})

	for _, tc := range []struct {
		name   string
		result domain.VerificationResult
	}{
		{"fail_on_base passes on base (fail) makes up review before merge", domain.VerificationFail},
		{"fail_on_base inconclusive makes up review before merge", domain.VerificationInconclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true, FailOnBase: true}}, 15)
			equal(t, "no reviewer before verifier runs", hasRoleRun(ff, d.ID, domain.RunReviewer), false)

			verifier := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			equal(t, "verifier leased", verifier.Run.Role, domain.RunVerifier)
			evidence := artifact(domain.ArtifactLog, "fob-"+string(tc.result))
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{
				RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
				Artifacts: []domain.Artifact{evidence},
				Probes: []ProbeEvidence{{
					DeliverySHA256: commit.SHA256, CheckID: "c1", EvidenceSHA256: evidence.SHA256, Result: tc.result,
				}},
			}))(t)

			equal(t, "reviewer queued after unproven check", hasRoleRun(ff, d.ID, domain.RunReviewer), true)
			equal(t, "no merge queued", hasRoleRun(ff, d.ID, domain.RunMerge), false)
			equal(t, "unproven reason noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliveryFailOnBaseUnproven), true)
			equal(t, "skip not noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliverySkipsReviewer), false)
		})
	}

	t.Run("two checks of which one proves it skips review", func(t *testing.T) {
		checks := []domain.Check{
			{ID: "plain", Kind: domain.CheckProbe, Spec: "true", Required: true},
			{ID: "proves", Kind: domain.CheckProbe, Spec: "go test -run TestLogin", Required: true, FailOnBase: true},
		}
		ff, d, commit := setupSmallS(t, checks, 20)
		verifier := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "verifier leased", verifier.Run.Role, domain.RunVerifier)
		ev1, ev2 := artifact(domain.ArtifactLog, "plain-pass"), artifact(domain.ArtifactLog, "proves-pass")
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{ev1, ev2},
			Probes: []ProbeEvidence{
				{DeliverySHA256: commit.SHA256, CheckID: "plain", EvidenceSHA256: ev1.SHA256, Result: domain.VerificationPass},
				{DeliverySHA256: commit.SHA256, CheckID: "proves", EvidenceSHA256: ev2.SHA256, Result: domain.VerificationPass},
			},
		}))(t)

		equal(t, "no reviewer queued", hasRoleRun(ff, d.ID, domain.RunReviewer), false)
		equal(t, "merge queued", hasRoleRun(ff, d.ID, domain.RunMerge), true)
		equal(t, "skip reason noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliverySkipsReviewer), true)
	})

	t.Run("more than 200 lines is reviewed even with fail_on_base", func(t *testing.T) {
		ff, d, _ := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}}, dispatch.SmallDeliveryMaxChangedLines+1)
		equal(t, "reviewer queued", hasRoleRun(ff, d.ID, domain.RunReviewer), true)
		equal(t, "over-limit reason noted", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliveryOverLineLimit), true)
	})

	t.Run("rework of a small item must prove fail_on_base on the new delivery", func(t *testing.T) {
		ctx := t.Context()
		ff, d, commit1 := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}}, 10)
		pullRole := func(want domain.RunRole) PullLeaseResult {
			t.Helper()
			for range 4 {
				res := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
				if res.Run != nil && res.Run.Role == want {
					return res
				}
			}
			t.Fatalf("did not pull a %s lease (state=%s waiting=%s)", want, ff.dossier(d.ID).State, ff.dossier(d.ID).WaitingOn)
			return PullLeaseResult{}
		}
		// First delivery fails fail_on_base once -> retry verifier and reviewer are queued;
		// reviewer requests changes -> rework.
		v1 := pullRole(domain.RunVerifier)
		evFail := artifact(domain.ArtifactLog, "fail-1")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: v1.Run.ID, LeaseEpoch: v1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evFail},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit1.SHA256, CheckID: "c1", EvidenceSHA256: evFail.SHA256, Result: domain.VerificationFail,
			}},
		}))(t)
		equal(t, "unproven noted on first delivery", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliveryFailOnBaseUnproven), true)
		var rev PullLeaseResult
		for range 4 {
			res := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if res.Run == nil {
				break
			}
			if res.Run.Role == domain.RunReviewer {
				rev = res
				break
			}
			// Complete the queued retry verifier so it is not left leased across rework.
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: res.Run.ID, LeaseEpoch: res.Run.LeaseEpoch, Outcome: domain.RunCancelled,
			}))(t)
		}
		if rev.Run == nil {
			t.Fatal("expected reviewer lease after unproven fail_on_base")
		}
		revReq := dispositionReceipt(t, *rev.Run, commit1.SHA256, domain.DecisionModify)
		revReq.Review.Reason = "pkg/login.go:1 needs the actual login fix"
		revReq.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/login.go:1 review")}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, revReq))(t)

		// Rework: steer approach to start a new worker run, then deliver a second small commit.
		reviewsBefore := 0
		for _, r := range ff.db.tx.runs {
			if r.Role == domain.RunReviewer {
				reviewsBefore++
			}
		}
		cur := ff.dossier(d.ID)
		cur.WaitingOn = domain.WaitL2
		put(&ff.db.tx.dossiers, cur.ID, cur)
		ff.steer(cur, domain.SteerApproach, domain.SteerPayload{Approach: ptr("fix the login check")})
		check(t, ff.svc.Sweep(ctx))
		worker2 := pullRole(domain.RunWorker)
		commit2 := artifact(domain.ArtifactCommit, "small-s-rework")
		req2 := receipt(*worker2.Run, commit2)
		req2.FileStats = []domain.FileStat{{Path: "pkg/login.go", Added: 12, Deleted: 2}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req2))(t)

		reviewsAfterDeliver := 0
		for _, r := range ff.db.tx.runs {
			if r.Role == domain.RunReviewer {
				reviewsAfterDeliver++
			}
		}
		equal(t, "no new reviewer while rework fail_on_base pending", reviewsAfterDeliver, reviewsBefore)
		equal(t, "rework not cleared before verifier runs", unwrap(dispatch.DeliveryReview(ctx, &ff.db.tx, ff.dossier(d.ID)))(t).Cleared, false)

		// Rework's fail_on_base check passes -> skips review and queues merge.
		v2 := pullRole(domain.RunVerifier)
		evPass := artifact(domain.ArtifactLog, "rework-pass")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: v2.Run.ID, LeaseEpoch: v2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evPass},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit2.SHA256, CheckID: "c1", EvidenceSHA256: evPass.SHA256, Result: domain.VerificationPass,
			}},
		}))(t)

		equal(t, "merge queued after rework proves change", hasRoleRun(ff, d.ID, domain.RunMerge), true)
		equal(t, "skip reason noted after rework proves change", hasDecisionReason(t, ff, d.ID, dispatch.ReasonSmallDeliverySkipsReviewer), true)
	})
}

// TestSmallSFallbackReviewNotBypassedByPassingRetry pins the P1 rule in SPEC §4.4: once a
// fallback review is required for a delivery (inconclusive or missing base probe result), a later
// passing verification retry while the review is open must not bypass review or lease a merge.
// Only an approval of that delivery clears it, while a rework with a new hash starts fresh.
func TestSmallSFallbackReviewNotBypassedByPassingRetry(t *testing.T) {
	checks := []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}}

	pullByRole := func(t *testing.T, ff *fleetFixture) (rev, ver PullLeaseResult) {
		t.Helper()
		// Advance past environmentRetryBackoff before pulling so both the queued reviewer
		// and the retry verifier are leased with fresh TTLs.
		ff.clock.at = ff.clock.at.Add(environmentRetryBackoff[0])
		check(t, ff.svc.Sweep(t.Context()))
		for range 4 {
			res := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if res.Run == nil {
				break
			}
			switch res.Run.Role {
			case domain.RunReviewer:
				rev = res
			case domain.RunVerifier:
				ver = res
			default:
				t.Fatalf("unexpected leased role %s while fallback review is open", res.Run.Role)
			}
		}
		if rev.Run == nil || ver.Run == nil {
			t.Fatalf("expected both reviewer and retry verifier leased, got rev=%v ver=%v", rev.Run != nil, ver.Run != nil)
		}
		return rev, ver
	}

	for _, tc := range []struct {
		name     string
		firstRec func(run domain.Run, commit domain.Artifact) RunReceipt
	}{
		{
			name: "inconclusive then passing retry while review open",
			firstRec: func(run domain.Run, commit domain.Artifact) RunReceipt {
				ev := artifact(domain.ArtifactLog, "fob-inconclusive")
				return RunReceipt{
					RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
					Artifacts: []domain.Artifact{ev},
					Probes: []ProbeEvidence{{
						DeliverySHA256: commit.SHA256, CheckID: "c1", EvidenceSHA256: ev.SHA256, Result: domain.VerificationInconclusive,
					}},
				}
			},
		},
		{
			name: "empty verifier receipt then passing retry while review open",
			firstRec: func(run domain.Run, _ domain.Artifact) RunReceipt {
				return RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, commit := setupSmallS(t, checks, 12)
			v1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			equal(t, "first lease is verifier", v1.Run.Role, domain.RunVerifier)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, tc.firstRec(*v1.Run, commit)))(t)

			equal(t, "reviewer queued after unproven first verifier", hasRoleRun(ff, d.ID, domain.RunReviewer), true)
			equal(t, "no merge queued after unproven first verifier", hasRoleRun(ff, d.ID, domain.RunMerge), false)

			rev, v2 := pullByRole(t, ff)

			// Verification retry passes while the reviewer is still open.
			evPass := artifact(domain.ArtifactLog, "fob-retry-pass")
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: v2.Run.ID, LeaseEpoch: v2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
				Artifacts: []domain.Artifact{evPass},
				Probes: []ProbeEvidence{{
					DeliverySHA256: commit.SHA256, CheckID: "c1", EvidenceSHA256: evPass.SHA256, Result: domain.VerificationPass,
				}},
			}))(t)

			equal(t, "no merge queued while fallback review is open", hasRoleRun(ff, d.ID, domain.RunMerge), false)
			if leased := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t); leased.Run != nil {
				t.Fatalf("expected no lease while fallback review is open, got %s", leased.Run.Role)
			}

			// Approve the delivery: now the merge is leased.
			approve := dispositionReceipt(t, *rev.Run, commit.SHA256, domain.DecisionApprove)
			approve.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "review-approve")}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approve))(t)

			mergeLease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if mergeLease.Run == nil || mergeLease.Run.Role != domain.RunMerge {
				t.Fatalf("expected merge lease after approval, got %+v", mergeLease.Run)
			}
		})
	}

	t.Run("rework with new hash skips review when its own check proves the change", func(t *testing.T) {
		ctx := t.Context()
		ff, d, commit1 := setupSmallS(t, checks, 12)
		v1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		evInc := artifact(domain.ArtifactLog, "fob-inc-rework")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: v1.Run.ID, LeaseEpoch: v1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evInc},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit1.SHA256, CheckID: "c1", EvidenceSHA256: evInc.SHA256, Result: domain.VerificationInconclusive,
			}},
		}))(t)

		rev, v2 := pullByRole(t, ff)
		evPass1 := artifact(domain.ArtifactLog, "fob-pass-1")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: v2.Run.ID, LeaseEpoch: v2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evPass1},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit1.SHA256, CheckID: "c1", EvidenceSHA256: evPass1.SHA256, Result: domain.VerificationPass,
			}},
		}))(t)
		equal(t, "no merge before reviewer decides", hasRoleRun(ff, d.ID, domain.RunMerge), false)

		mod := dispositionReceipt(t, *rev.Run, commit1.SHA256, domain.DecisionReject)
		mod.Review.Reason = "pkg/login.go:1 fix edge case"
		mod.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "review-reject")}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, mod))(t)

		cur := ff.dossier(d.ID)
		cur.WaitingOn = domain.WaitL2
		put(&ff.db.tx.dossiers, cur.ID, cur)
		ff.steer(cur, domain.SteerApproach, domain.SteerPayload{Approach: ptr("handle edge case")})
		check(t, ff.svc.Sweep(ctx))

		worker2 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "rework worker leased", worker2.Run.Role, domain.RunWorker)
		commit2 := artifact(domain.ArtifactCommit, "small-s-rework-2")
		req2 := receipt(*worker2.Run, commit2)
		req2.FileStats = []domain.FileStat{{Path: "pkg/login.go", Added: 8, Deleted: 1}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req2))(t)

		v3 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "rework verifier leased", v3.Run.Role, domain.RunVerifier)
		evPass2 := artifact(domain.ArtifactLog, "fob-pass-2")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: v3.Run.ID, LeaseEpoch: v3.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evPass2},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit2.SHA256, CheckID: "c1", EvidenceSHA256: evPass2.SHA256, Result: domain.VerificationPass,
			}},
		}))(t)

		mergeLease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if mergeLease.Run == nil || mergeLease.Run.Role != domain.RunMerge {
			t.Fatalf("expected merge lease on rework skip, got %+v", mergeLease.Run)
		}
	})
}

// TestSmallSReasonPerDeliveryAndReviewStage verifies that review decision reasons are recorded
// per delivery artifact hash (not suppressed across reworks) and that the Review pipeline stage
// distinguishes a check-proven skip from an item that landed before the stage.
func TestSmallSReasonPerDeliveryAndReviewStage(t *testing.T) {
	t.Run("reason recorded again for second delivery with same outcome", func(t *testing.T) {
		ctx := t.Context()
		ff, d, commit1 := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true}}, 10)
		// Sweeping again on the same delivery must not duplicate the reason.
		check(t, ff.svc.Sweep(ctx))

		var rev PullLeaseResult
		for range 4 {
			res := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if res.Run == nil {
				break
			}
			if res.Run.Role == domain.RunReviewer {
				rev = res
				break
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: res.Run.ID, LeaseEpoch: res.Run.LeaseEpoch, Outcome: domain.RunCancelled,
			}))(t)
		}
		mod := dispositionReceipt(t, *rev.Run, commit1.SHA256, domain.DecisionReject)
		mod.Review.Reason = "pkg/login.go:1 revise"
		mod.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "review-reject")}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, mod))(t)

		cur := ff.dossier(d.ID)
		cur.WaitingOn = domain.WaitL2
		put(&ff.db.tx.dossiers, cur.ID, cur)
		ff.steer(cur, domain.SteerApproach, domain.SteerPayload{Approach: ptr("revise login")})
		check(t, ff.svc.Sweep(ctx))

		var worker2 PullLeaseResult
		for range 4 {
			res := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if res.Run == nil {
				break
			}
			if res.Run.Role == domain.RunWorker {
				worker2 = res
				break
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: res.Run.ID, LeaseEpoch: res.Run.LeaseEpoch, Outcome: domain.RunCancelled,
			}))(t)
		}
		if worker2.Run == nil {
			t.Fatal("expected rework worker lease")
		}
		commit2 := artifact(domain.ArtifactCommit, "small-s-plain-rework")
		req2 := receipt(*worker2.Run, commit2)
		req2.FileStats = []domain.FileStat{{Path: "pkg/login.go", Added: 6, Deleted: 0}}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req2))(t)

		rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierTouched}}))(t)
		var hashes []domain.Hash
		for _, row := range rows {
			if row.Detail.ReasonCode == dispatch.ReasonSmallDeliveryNoFailOnBase {
				if len(row.Detail.ArtifactHashes) != 1 {
					t.Fatalf("expected 1 artifact hash on reason row, got %v", row.Detail.ArtifactHashes)
				}
				hashes = append(hashes, row.Detail.ArtifactHashes[0])
			}
		}
		equal(t, "reason recorded once per delivery", len(hashes), 2)
		equal(t, "first delivery hash", hashes[0], commit1.SHA256)
		equal(t, "second delivery hash", hashes[1], commit2.SHA256)
	})

	t.Run("review stage reports check-proven skip vs landed before stage", func(t *testing.T) {
		ctx := t.Context()
		ff, d, commit := setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}}, 12)
		v1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		evPass := artifact(domain.ArtifactLog, "fob-pass-stage")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: v1.Run.ID, LeaseEpoch: v1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{evPass},
			Probes: []ProbeEvidence{{
				DeliverySHA256: commit.SHA256, CheckID: "c1", EvidenceSHA256: evPass.SHA256, Result: domain.VerificationPass,
			}},
		}))(t)

		// Confirm the check-proven item (simulating landed after merge).
		confirmed := ff.dossier(d.ID)
		confirmed.State = domain.DossierConfirmed
		put(&ff.db.tx.dossiers, confirmed.ID, confirmed)

		// Second item confirmed directly without review or check-proven skip.
		draft2 := ff.draft()
		draft2.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		d2 := unwrap(ff.svc.CreateDossier(ctx, owner, draft2))(t)
		d2.State = domain.DossierConfirmed
		put(&ff.db.tx.dossiers, d2.ID, d2)

		dossiers := []domain.Dossier{confirmed, d2}
		runs := unwrap(ff.db.tx.Runs(ctx, nil))(t)
		facts, err := collectFacts(ctx, &ff.db.tx, dossiers, runs)
		check(t, err)

		reviewOf := func(d domain.Dossier) domain.PipelineStep {
			for _, st := range pipeline(d.State, d.WaitingOn, facts[d.ID]) {
				if st.Stage == domain.StageReview {
					return st
				}
			}
			t.Fatalf("no review stage for %s", d.ID)
			return domain.PipelineStep{}
		}

		r1 := reviewOf(confirmed)
		equal(t, "check-proven review status", r1.Status, domain.PipelineSkipped)
		equal(t, "check-proven review skip reason", r1.SkipReason, dispatch.ReasonSmallDeliverySkipsReviewer)

		r2 := reviewOf(d2)
		equal(t, "landed-before-stage review status", r2.Status, domain.PipelineSkipped)
		equal(t, "landed-before-stage review skip reason", r2.SkipReason, "landed_before_stage")
	})
}

func stageOnBoard(t *testing.T, svc Service, id domain.ID, stage domain.PipelineStage) domain.PipelineStep {
	t.Helper()
	for _, lane := range unwrap(svc.BoardView(t.Context(), owner.ID))(t).Lanes {
		for _, kr := range lane.KeyResults {
			for _, cell := range kr.Rows {
				for _, st := range cell.Pipeline {
					if cell.DossierID == id && st.Stage == stage {
						return st
					}
				}
			}
		}
	}
	t.Fatalf("no %s stage for %s", stage, id)
	return domain.PipelineStep{}
}

// TestReviewStageShowsTheEffectiveDecision replays the receipts of a small delivery whose proof is
// lost when its verifier runs again: the skip turns into a review, whose approval is then shown.
func TestReviewStageShowsTheEffectiveDecision(t *testing.T) {
	ctx := t.Context()
	ff, d, commit := setupSmallS(t, []domain.Check{
		{ID: "plain", Kind: domain.CheckProbe, Spec: "go vet ./...", Required: true},
		{ID: "proves", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true},
	}, 12)
	pull := func(role domain.RunRole) domain.Run {
		t.Helper()
		for range 4 {
			res := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if res.Run != nil && res.Run.Role == role {
				return *res.Run
			}
			ff.clock.at = ff.clock.at.Add(environmentRetryBackoff[0])
			check(t, ff.svc.Sweep(ctx))
		}
		t.Fatalf("no %s to lease", role)
		return domain.Run{}
	}
	verified := func(run domain.Run, name string, plain, proves domain.VerificationResult) {
		t.Helper()
		log := artifact(domain.ArtifactLog, name)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{log},
			Probes: []ProbeEvidence{
				{DeliverySHA256: commit.SHA256, CheckID: "plain", EvidenceSHA256: log.SHA256, Result: plain},
				{DeliverySHA256: commit.SHA256, CheckID: "proves", EvidenceSHA256: log.SHA256, Result: proves},
			},
		}))(t)
	}
	verified(pull(domain.RunVerifier), "first", domain.VerificationInconclusive, domain.VerificationPass)
	st := stageOnBoard(t, ff.svc, d.ID, domain.StageReview)
	equal(t, "status after the proof", st.Status, domain.PipelineSkipped)
	equal(t, "skip reason after the proof", st.SkipReason, dispatch.ReasonSmallDeliverySkipsReviewer)

	verified(pull(domain.RunVerifier), "second", domain.VerificationPass, domain.VerificationInconclusive)
	st = stageOnBoard(t, ff.svc, d.ID, domain.StageReview)
	equal(t, "status without the proof", st.Status, domain.PipelinePending)
	equal(t, "reason of the review", st.ReviewReason, dispatch.ReasonSmallDeliveryFailOnBaseUnproven)

	approve := dispositionReceipt(t, pull(domain.RunReviewer), commit.SHA256, domain.DecisionApprove)
	approve.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "review")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approve))(t)
	st = stageOnBoard(t, ff.svc, d.ID, domain.StageReview)
	equal(t, "status after the approval", st.Status, domain.PipelinePassed)
	equal(t, "decision", st.ReviewDecision, domain.DecisionApprove)

	ff, d, _ = setupSmallS(t, []domain.Check{{ID: "c1", Kind: domain.CheckProbe, Spec: "true", Required: true}}, 5)
	equal(t, "reason of a review required from the start", stageOnBoard(t, ff.svc, d.ID, domain.StageReview).ReviewReason, dispatch.ReasonSmallDeliveryNoFailOnBase)
}

func TestReviewStageIsAboutTheCurrentDelivery(t *testing.T) {
	verdict := func(hash domain.Hash, decision domain.Decision) []domain.Verdict {
		return []domain.Verdict{{ArtifactSHA256: hash, Decision: decision, Provenance: domain.VerdictAgent}}
	}
	queued := []domain.Run{{ID: "review-2", Role: domain.RunReviewer}}
	for _, tc := range []struct {
		name  string
		facts dossierFacts
		want  domain.PipelineStatus
	}{
		{"rejected", dossierFacts{delivery: "new", verdicts: verdict("new", domain.DecisionReject)}, domain.PipelineFailed},
		{"the rejection was of an earlier delivery", dossierFacts{delivery: "new", verdicts: verdict("old", domain.DecisionReject)}, domain.PipelinePending},
		{"an approval kept through a rebase", dossierFacts{delivery: "new", verdicts: verdict("old", domain.DecisionApprove)}, domain.PipelinePassed},
		{"a new review is queued", dossierFacts{delivery: "new", verdicts: verdict("old", domain.DecisionApprove), runs: queued}, domain.PipelinePending},
	} {
		equal(t, tc.name, reviewStep(&tc.facts).Status, tc.want)
	}
}
