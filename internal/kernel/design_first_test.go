package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
)

func designFixture(t *testing.T, twoVendors bool) (*fleetFixture, cas.Store) {
	t.Helper()
	ff := newFleetFixture(t)
	objects, err := cas.NewLocal(cas.LocalConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("new local cas: %v", err)
	}
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ff.svc.(*service).cfg.CAS = objects
	runtimes := []string{"claude"}
	if twoVendors {
		runtimes = []string{"claude", "codex"}
	}
	unwrap(ff.svc.SyncNodeDeclaration(t.Context(), ff.nodeAct, SyncNodeDeclarationRequest{
		NodeID: ff.node.ID, Repos: []domain.ID{"repo-1"}, Runtimes: runtimes,
	}))(t)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "claude", Vendor: "vendor-a",
		Models: []string{"claude-mid"}, AllowedRepos: []domain.ID{"repo-1"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	if twoVendors {
		unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-b", NodeID: ff.node.ID, Runtime: "codex", Vendor: "vendor-b",
			Models: []string{"codex-mid"}, AllowedRepos: []domain.ID{"repo-1"},
			OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
		}))(t)
	}
	return ff, objects
}

func putCASArtifact(t *testing.T, objects cas.Store, kind domain.ArtifactType, body string) domain.Artifact {
	t.Helper()
	art, err := objects.Put(t.Context(), kind, 1, "evidence", []byte(body))
	if err != nil {
		t.Fatalf("cas put %s: %v", kind, err)
	}
	return art
}

func designStepOf(t *testing.T, ff *fleetFixture, id domain.ID) (domain.PipelineStep, bool) {
	t.Helper()
	board := unwrap(ff.svc.BoardView(t.Context(), owner.ID))(t)
	for _, lane := range board.Lanes {
		for _, kr := range lane.KeyResults {
			for _, cell := range kr.Rows {
				if cell.DossierID == id {
					if i := slices.IndexFunc(cell.Pipeline, func(s domain.PipelineStep) bool { return s.Stage == domain.StageDesign }); i >= 0 {
						return cell.Pipeline[i], true
					}
					return domain.PipelineStep{}, false
				}
			}
		}
	}
	t.Fatalf("dossier %s not found on board", id)
	return domain.PipelineStep{}, false
}

func TestDesignFirstApprovalAndCodeReview(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.DesignFirst = true
	draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	// Before worker pulls, Design stage is pending and attributed to supervisor.
	st, ok := designStepOf(t, ff, d.ID)
	equal(t, "design stage present", ok, true)
	equal(t, "design status pending", st.Status, domain.PipelinePending)
	equal(t, "design by supervisor", st.DesignBy, "supervisor")

	check(t, ff.svc.Sweep(ctx))
	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "design run flag", w1.DesignRun, true)
	if !strings.Contains(w1.Brief, "one-page design") || !strings.Contains(w1.Brief, dispatch.DesignReviewRequestLine) {
		t.Fatalf("design-first brief missing instructions: %q", w1.Brief)
	}

	// Worker completes design run without a commit; succeeds and adds no attempt.
	const designText = "Approach: keep one pure helper in dispatch. Delete nothing. Risk: none."
	designArt := putCASArtifact(t, objects, domain.ArtifactDesign, designText)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		SessionID: "sess-alice-1", ContextTokens: ptr(int64(1000)), Artifacts: []domain.Artifact{designArt},
	}))(t)

	d = ff.dossier(d.ID)
	equal(t, "still running after design", d.State, domain.DossierRunning)
	equal(t, "no delivery after design", d.Delivery == nil, true)
	equal(t, "design run is not an attempt", len(d.Attempts), 0)

	// L0 queued one cross-vendor design review carrying the design text.
	rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	equal(t, "design review flag", rev.DesignReview, true)
	equal(t, "design review artifact", rev.ReviewArtifact, designArt.SHA256)
	equal(t, "cross-vendor design review", rev.Run.ReviewerIndependence, domain.ReviewerCrossVendor)
	if rev.Run.Runtime == w1.Run.Runtime {
		t.Fatalf("expected other vendor for design review, got same runtime %q", rev.Run.Runtime)
	}
	if !strings.Contains(rev.Brief, designText) {
		t.Fatalf("design review brief missing design text: %q", rev.Brief)
	}

	// Reviewer approves the design; worker resumes in the same session to write code.
	revLog := putCASArtifact(t, objects, domain.ArtifactLog, "Approach is simple and meets the goal.")
	revReq := dispositionReceipt(t, *rev.Run, designArt.SHA256, domain.DecisionApprove)
	revReq.Artifacts = []domain.Artifact{revLog}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, revReq))(t)

	// Design stage now shows passed, approve, supervisor, and artifact hash.
	st, ok = designStepOf(t, ff, d.ID)
	equal(t, "design stage after approval", ok, true)
	equal(t, "design status passed", st.Status, domain.PipelinePassed)
	equal(t, "design decision approve", st.ReviewDecision, domain.DecisionApprove)
	equal(t, "design by supervisor", st.DesignBy, "supervisor")
	equal(t, "design artifact hash", len(st.Artifacts) == 1 && st.Artifacts[0] == designArt.SHA256, true)

	// Continuation worker carries resume hint from design run and design text in brief.
	w2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "code run not design-only", w2.DesignRun, false)
	equal(t, "resumes design session", w2.Run.SessionID, "sess-alice-1")
	equal(t, "resumes design run", w2.Run.ResumeRunID, w1.Run.ID)
	equal(t, "resumes design node", w2.Run.ResumeNodeID, w1.Run.NodeID)
	if !strings.Contains(w2.Brief, designText) {
		t.Fatalf("code worker brief missing design text: %q", w2.Brief)
	}

	// Worker delivers code; code review sees the design and asks about departures.
	const gitOID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	commit := putCASArtifact(t, objects, domain.ArtifactCommit, gitOID+"\n")
	w2Req := receipt(*w2.Run, commit)
	w2Req.ChangedPaths = []string{"internal/dispatch/design.go"}
	w2Req.FileStats = []domain.FileStat{{Path: "internal/dispatch/design.go", Added: 250}}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, w2Req))(t)

	// Pass the required probe before leasing the code review.
	passProbe := func(run domain.Run) {
		ev := putCASArtifact(t, objects, domain.ArtifactLog, "probe passed "+string(run.ID))
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{ev},
			Probes:    []ProbeEvidence{{DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: ev.SHA256, Result: domain.VerificationPass}},
		}))(t)
	}
	preVerifier := pullReviewFixtureRole(t, ff, domain.RunVerifier)
	passProbe(*preVerifier.Run)
	codeRev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	equal(t, "code review not design review", codeRev.DesignReview, false)
	if !strings.Contains(codeRev.Brief, designText) || !strings.Contains(codeRev.Brief, "departs from this design") {
		t.Fatalf("code review brief missing design reference: %q", codeRev.Brief)
	}

	// Approve the code review before merging.
	codeLog := putCASArtifact(t, objects, domain.ArtifactLog, "internal/dispatch/design.go:1 matches design.")
	codeRevReq := dispositionReceipt(t, *codeRev.Run, commit.SHA256, domain.DecisionApprove)
	codeRevReq.Artifacts = []domain.Artifact{codeLog}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, codeRevReq))(t)

	mergePull := pullReviewFixtureRole(t, ff, domain.RunMerge)
	pubReq := reviewPublicationRequest(ff.dossier(d.ID), mergePull, domain.Hash(gitOID))
	permit := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, pubReq))(t)
	equal(t, "merge permitted", permit.Allowed, true)
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: pubReq.OpID, RunID: pubReq.RunID, LeaseEpoch: pubReq.LeaseEpoch, LeaseNonce: pubReq.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: gitOID,
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: mergePull.Run.ID, LeaseEpoch: mergePull.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)
	if ff.dossier(d.ID).State != domain.DossierConfirmed {
		postVerifier := pullReviewFixtureRole(t, ff, domain.RunVerifier)
		passProbe(*postVerifier.Run)
	}
	equal(t, "confirmed after probe", ff.dossier(d.ID).State, domain.DossierConfirmed)

	runs, err := ff.db.tx.Runs(ctx, &d.ID)
	check(t, err)
	passes, err := metrics.WorkerFirstPass(ctx, &ff.db.tx, runs, ff.clock.at.Add(time.Minute))
	check(t, err)
	if _, countedDesign := passes[w1.Run.ID]; countedDesign {
		t.Fatalf("design run %s was counted in first-pass rate", w1.Run.ID)
	}
	if passed, countedCode := passes[w2.Run.ID]; !countedCode || !passed {
		t.Fatalf("code run %s first-pass = (%v, %v), want (true, true)", w2.Run.ID, passed, countedCode)
	}
}

func TestDesignFirstRequestedChangesAndNoLoop(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.DesignFirst = true
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	designArt := putCASArtifact(t, objects, domain.ArtifactDesign, "Initial design by alice.")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		SessionID: "sess-1", ContextTokens: ptr(int64(1000)), Artifacts: []domain.Artifact{designArt},
	}))(t)

	rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	const findings = "Drop the extra helper and reuse the existing parser."
	revReq := dispositionReceipt(t, *rev.Run, designArt.SHA256, domain.DecisionReject)
	revReq.Review.Reason = findings
	revReq.Artifacts = []domain.Artifact{putCASArtifact(t, objects, domain.ArtifactLog, findings)}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, revReq))(t)

	st, ok := designStepOf(t, ff, d.ID)
	equal(t, "design stage present", ok, true)
	equal(t, "design status flagged", st.Status, domain.PipelineFlagged)
	equal(t, "design decision reject", st.ReviewDecision, domain.DecisionReject)
	equal(t, "design review reason", st.ReviewReason, findings)

	// Worker continues in the same session with findings in both delta and full brief.
	w2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "resumes design session", w2.Run.SessionID, "sess-1")
	if !strings.Contains(w2.Run.ResumeBriefDelta, findings) {
		t.Fatalf("resume delta missing findings: %q", w2.Run.ResumeBriefDelta)
	}
	if !strings.Contains(w2.Brief, findings) {
		t.Fatalf("code brief missing findings: %q", w2.Brief)
	}

	// A repeated design without a commit on the same goal revision is only a note:
	// it stays RunSucceeded, does not fail or wake L2, and queues no second design review.
	designArt2 := putCASArtifact(t, objects, domain.ArtifactDesign, "Second design attempt.")
	gotRun := unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w2.Run.ID, LeaseEpoch: w2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{designArt2},
	}))(t)
	equal(t, "repeated design stays succeeded as a note", *gotRun.Outcome, domain.RunSucceeded)
	wakes, err := ff.db.tx.WakeTriggers(ctx, "", false)
	check(t, err)
	equal(t, "repeated design does not wake L2", len(wakes), 0)
	pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "no second design review queued", pull.Leased, false)
	links, err := ff.db.tx.ArtifactLinks(ctx, d.ID)
	check(t, err)
	if !slices.ContainsFunc(links, func(l domain.ArtifactLink) bool { return l.ArtifactSHA256 == designArt2.SHA256 }) {
		t.Fatalf("repeated design artifact not linked as note")
	}
}

func TestDesignFirstRejectsCodeDeliveryOnDesignLease(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.DesignFirst = true
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "design run flag", w1.DesignRun, true)

	commit := putCASArtifact(t, objects, domain.ArtifactCommit, "premature-commit")
	_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*w1.Run, commit))
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("RecordReceipt on design-only lease with commit: err = %v, want ErrInvalid", err)
	}
	got := ff.dossier(d.ID)
	equal(t, "dossier not delivered", got.State, domain.DossierRunning)
	if got.Delivery != nil {
		t.Fatalf("expected nil delivery, got %+v", got.Delivery)
	}
}

func TestDesignFirstLateDesignAfterFailedFirstRunIsOnlyNote(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	// First worker run fails without committing or designing.
	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: "environment", ErrorMessage: "transient setup error",
	}))(t)
	check(t, ff.svc.Sweep(ctx))

	// Second worker run on the same goal revision tries to submit a design artifact.
	w2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	designArt := putCASArtifact(t, objects, domain.ArtifactDesign, "Late design by bob.")
	gotRun := unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w2.Run.ID, LeaseEpoch: w2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{designArt},
	}))(t)
	equal(t, "late design stays succeeded as a note", *gotRun.Outcome, domain.RunSucceeded)
	wakes, err := ff.db.tx.WakeTriggers(ctx, "", false)
	check(t, err)
	equal(t, "late design does not wake L2", len(wakes), 0)

	// Sweep must NOT queue a design review for the late design note.
	check(t, ff.svc.Sweep(ctx))
	pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if pull.Leased && pull.Run.Role == domain.RunReviewer {
		t.Fatalf("late design after failed first run must not queue a design review")
	}
	links, err := ff.db.tx.ArtifactLinks(ctx, d.ID)
	check(t, err)
	if !slices.ContainsFunc(links, func(l domain.ArtifactLink) bool { return l.ArtifactSHA256 == designArt.SHA256 }) {
		t.Fatalf("late design artifact not linked as note")
	}
}

func TestDesignFirstGoalWrongEscalatesToSupervisor(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	draft := ff.draft()
	draft.Intent.Title, draft.Intent.Goal = "Ship the change", questionTestGoal
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.DesignFirst = true
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	designArt := putCASArtifact(t, objects, domain.ArtifactDesign, "Cannot satisfy both checks.")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{designArt},
	}))(t)

	rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	const finding = "Requirement 1 and requirement 2 contradict each other."
	revReq := dispositionReceipt(t, *rev.Run, designArt.SHA256, domain.DecisionModify)
	revReq.Review.Reason = finding
	revReq.Artifacts = []domain.Artifact{putCASArtifact(t, objects, domain.ArtifactLog, finding)}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, revReq))(t)

	d = ff.dossier(d.ID)
	equal(t, "waiting on supervisor L3", d.WaitingOn, domain.WaitL3)
	asks, err := ff.db.tx.Asks(ctx, &d.ID)
	check(t, err)
	if len(asks) != 1 || !asks[0].Is(domain.AboutEscalation) || !strings.Contains(asks[0].Question, finding) {
		t.Fatalf("expected escalate_intent Ask with finding, got %+v", asks)
	}
	checkItemQuestion(t, d, asks[0].Question, "Design review found the goal wrong or contradictory")
	st, ok := designStepOf(t, ff, d.ID)
	equal(t, "design stage present", ok, true)
	equal(t, "design status failed", st.Status, domain.PipelineFailed)
	equal(t, "design decision modify", st.ReviewDecision, domain.DecisionModify)

	// Sweep must not enqueue a worker while goal is wrong.
	check(t, ff.svc.Sweep(ctx))
	pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "no worker leased while goal wrong", pull.Leased, false)
}

func TestDesignFirstWorkerOwnChoiceAndSingleVendor(t *testing.T) {
	ff, objects := designFixture(t, false) // only one vendor available
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	// DesignFirst is false: worker chooses design itself on first run.
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "normal brief without switch", w1.DesignRun, false)

	designArt := putCASArtifact(t, objects, domain.ArtifactDesign, "Worker-chosen design by bob.")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		SessionID: "sess-bob", Artifacts: []domain.Artifact{designArt},
	}))(t)

	d = ff.dossier(d.ID)
	equal(t, "still running", d.State, domain.DossierRunning)
	equal(t, "0 attempts", len(d.Attempts), 0)

	// With only one vendor, design review falls back to session_only.
	rev := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	equal(t, "design review flag", rev.DesignReview, true)
	equal(t, "single vendor session_only", rev.Run.ReviewerIndependence, domain.ReviewerSessionOnly)

	revReq := dispositionReceipt(t, *rev.Run, designArt.SHA256, domain.DecisionApprove)
	revReq.Artifacts = []domain.Artifact{putCASArtifact(t, objects, domain.ArtifactLog, "Looks good.")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, revReq))(t)

	st, ok := designStepOf(t, ff, d.ID)
	equal(t, "design stage present", ok, true)
	equal(t, "design by worker", st.DesignBy, "worker")
	equal(t, "design approved", st.ReviewDecision, domain.DecisionApprove)
}

func TestDesignFirstLostLeaseDuringDesignAndReview(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.DesignFirst = true
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	// Lose lease during design run after recording a session via heartbeat ->
	// requeued worker still gets the full design-first brief without a resume-only delta.
	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "first design run", w1.DesignRun, true)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
		NodeID: ff.node.ID,
		Leases: []domain.LeaseHeartbeat{{RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, SessionID: "sess-design-1"}},
	}))(t)
	ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	check(t, ff.svc.Sweep(ctx))

	w2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "requeued design run", w2.DesignRun, true)
	equal(t, "requeued design run starts without stale session", w2.Run.SessionID, "")
	equal(t, "requeued design run has no resume delta", w2.Run.ResumeBriefDelta, "")
	if !strings.Contains(w2.Brief, "one-page design") || !strings.Contains(w2.Brief, dispatch.DesignReviewRequestLine) {
		t.Fatalf("requeued design brief missing instructions: %q", w2.Brief)
	}
	designArt := putCASArtifact(t, objects, domain.ArtifactDesign, "Design after lease loss.")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: w2.Run.ID, LeaseEpoch: w2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{designArt},
	}))(t)

	// Lose lease during design review -> requeued reviewer still gets design review.
	r1 := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	equal(t, "first design review", r1.DesignReview, true)
	ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	check(t, ff.svc.Sweep(ctx))

	r2 := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	equal(t, "requeued design review", r2.DesignReview, true)
	equal(t, "same design artifact", r2.ReviewArtifact, designArt.SHA256)
	revReq := dispositionReceipt(t, *r2.Run, designArt.SHA256, domain.DecisionApprove)
	revReq.Artifacts = []domain.Artifact{putCASArtifact(t, objects, domain.ArtifactLog, "Approved.")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, revReq))(t)

	w3 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "code run after recovered review", w3.DesignRun, false)
	equal(t, "resumes design run", w3.Run.ResumeRunID, w2.Run.ID)
	_ = d
}

func TestDesignFirstNewGoalRevisionAndDefaultBehavior(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	// Without --design-first: no design step, normal code run immediately.
	plainDraft := ff.draft()
	plainDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	plain := unwrap(ff.svc.CreateDossier(ctx, owner, plainDraft))(t)
	_, hasDesign := designStepOf(t, ff, plain.ID)
	equal(t, "no design stage without switch", hasDesign, false)
	check(t, ff.svc.Sweep(ctx))
	pw := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "plain worker not design run", pw.DesignRun, false)
	// Finish plain worker so queue is empty.
	commit := putCASArtifact(t, objects, domain.ArtifactCommit, "plain-commit")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*pw.Run, commit)))(t)

	// Create item WITH --design-first, then revise goal WITHOUT --design-first.
	ff, objects = designFixture(t, true)
	dfDraft := ff.draft()
	dfDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	dfDraft.Intent.DesignFirst = true
	d := unwrap(ff.svc.CreateDossier(ctx, owner, dfDraft))(t)
	unwrap(ff.svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		BaseRev: &d.Rev,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal without switch"}},
	}))(t)
	rev2 := ff.dossier(d.ID)
	equal(t, "new rev resets design_first", rev2.Intent.DesignFirst, false)

	// Now revise goal WITH --design-first on an item that has ALREADY run with a session ->
	// must NOT resume the prior code session with a delta that hides the design instructions.
	check(t, ff.svc.Sweep(ctx))
	wRev2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "rev2 is code run", wRev2.DesignRun, false)
	commit2 := putCASArtifact(t, objects, domain.ArtifactCommit, "rev2-commit")
	rcpt2 := receipt(*wRev2.Run, commit2)
	rcpt2.SessionID = "sess-code-rev2"
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, rcpt2))(t)
	rev2 = ff.dossier(d.ID)

	unwrap(ff.svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		BaseRev: &rev2.Rev,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal with switch", DesignFirst: true}},
	}))(t)
	rev3 := ff.dossier(d.ID)
	equal(t, "new rev sets design_first when given", rev3.Intent.DesignFirst, true)

	check(t, ff.svc.Sweep(ctx))
	w := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "rev3 leased", w.Leased, true)
	equal(t, "rev3 asks for design", w.DesignRun, true)
	equal(t, "rev3 intent rev", w.Run.IntentRev, domain.Revision(3))
	equal(t, "rev3 does not reuse prior code session", w.Run.SessionID, "")
	equal(t, "rev3 has no resume delta hiding design instructions", w.Run.ResumeBriefDelta, "")
	if !strings.Contains(w.Brief, "one-page design") || !strings.Contains(w.Brief, dispatch.DesignReviewRequestLine) {
		t.Fatalf("rev3 design-first brief missing instructions: %q", w.Brief)
	}
}

func TestDesignFirstFailedReceiptCommitNotPromoted(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.DesignFirst = true
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	w1 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "design lease", w1.DesignRun, true)

	// A failed receipt carrying a commit artifact without DeliverySHA256 must NOT
	// be promoted to a delivery by the stopped-worker rule on a design-only lease.
	commitArt := putCASArtifact(t, objects, domain.ArtifactCommit, "premature-commit")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID:        w1.Run.ID,
		LeaseEpoch:   w1.Run.LeaseEpoch,
		Outcome:      domain.RunFailed,
		ErrorClass:   "failure",
		ErrorMessage: "worker touched repository",
		SessionID:    "sess-design-failed",
		Artifacts:    []domain.Artifact{commitArt},
	}))(t)

	got := ff.dossier(d.ID)
	equal(t, "item stays running", got.State, domain.DossierRunning)
	if got.Delivery != nil {
		t.Fatalf("expected no delivery on failed design-only lease, got %+v", got.Delivery)
	}

	w2 := pullReviewFixtureRole(t, ff, domain.RunWorker)
	equal(t, "retried lease is still design run", w2.DesignRun, true)
	equal(t, "retried design run has no resume delta", w2.Run.ResumeBriefDelta, "")
	if !strings.Contains(w2.Brief, "one-page design") || !strings.Contains(w2.Brief, dispatch.DesignReviewRequestLine) {
		t.Fatalf("retried design brief missing instructions: %q", w2.Brief)
	}
}

func TestUnfinishedDesignReviewRetriesThenAsksOwner(t *testing.T) {
	ff, objects := designFixture(t, true)
	ctx := t.Context()
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	draft.Intent.DesignFirst = true
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	worker := pullReviewFixtureRole(t, ff, domain.RunWorker)
	design := putCASArtifact(t, objects, domain.ArtifactDesign, "A design to review.")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{design},
	}))(t)

	for failure := 1; failure <= 2; failure++ {
		reviewer := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: reviewer.Run.ID, LeaseEpoch: reviewer.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: "failure",
		}))(t)
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		if failure == 1 {
			equal(t, "asks before retry", len(asks), 0)
			continue
		}
		equal(t, "asks after retry", len(asks), 1)
		equal(t, "ask addressee", asks[0].Addressee, d.Owner)
		equal(t, "escalation ask", asks[0].Is(domain.AboutEscalation), true)
		equal(t, "waiting on L3", ff.dossier(d.ID).WaitingOn, domain.WaitL3)
		total, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunReviewer)
		equal(t, "reviewer runs", total, 2)
		equal(t, "queued reviewer runs", queued, 0)
	}
}
