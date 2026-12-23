package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

func TestM2LeaseExpiryRecovery(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	git := newGitRepo(t)
	git.commit("baseline")
	repo := f.registerRepo(git)

	// 1. Auditor lease expiry: stale writes fail before and after sweep; sweep marks
	// lease_lost without adding dossier attempts and re-enqueues a replacement auditor.
	dAud := f.delivered(f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Audit delivered dossier"},
		Tags:   []string{"service"}, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
	}), domain.DossierDelivered)
	f.completedWorker(dAud, "router-v1", m1Runtime, true, 50)
	f.registerRuntime("exec-node", m1Runtime, repo.ID)
	f.agent("exec-node", m1Runtime, map[domain.ID]string{repo.ID: git.root}, &observedRuntimeHost{Host: plugin.NewHost(), t: t})
	var instructionDigest string
	f.view(func(r store.Reader) error {
		pool, err := r.Pool(f.ctx(), "exec-node-pool")
		instructionDigest = pool.InstructionSurfaceDigest
		return err
	})
	f.registerRuntime("audit-node", auditRuntime, repo.ID)
	_, err := f.l0.ReportProbe(f.ctx(), nodePrincipal("audit-node"), kernel.ReportProbeRequest{
		PoolID: "audit-pool", NodeID: "audit-node", Runtime: auditRuntime, InstructionSurfaceDigest: instructionDigest,
		ModelCapabilities: fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh, domain.TierStrong), AllowedRepos: []domain.ID{repo.ID},
		OK: true, RemainingUnits: new(50), CapacityUnits: new(50),
	})
	check(t, err)
	f.heartbeat("exec-node", nil)
	f.heartbeat("audit-node", nil)

	f.sweep()
	firstAud := mustPull(t, f.fleet, "audit-node")
	equal(t, "pulled auditor run", firstAud.Role, domain.RunAuditor)
	equal(t, "initial auditor epoch", firstAud.LeaseEpoch, int64(1))

	f.advance(dispatch.LeaseTTL + time.Second)
	f.heartbeat("exec-node", nil)
	f.heartbeat("audit-node", nil)

	audFinding := audit.FindingDraft{
		DossierID: dAud.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
		RecommendedAction: "Trim extra files", EvidenceRefs: []string{"lease:stale"},
	}
	_, err = f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal("audit-node"), kernel.SubmitAuditFindingsRequest{
		RunID: firstAud.ID, LeaseEpoch: firstAud.LeaseEpoch, Findings: []audit.FindingDraft{audFinding},
	})
	expectError(t, err, kernel.ErrStaleEpoch)
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal("audit-node"), kernel.RunReceipt{
		RunID: firstAud.ID, LeaseEpoch: firstAud.LeaseEpoch, Outcome: domain.RunSucceeded,
	})
	expectError(t, err, kernel.ErrStaleEpoch)
	equal(t, "stale pre-sweep finding rejected", len(f.findings(dAud.ID)), 0)

	f.sweep()
	reclaimedAud := runByID(t, f.runs(dAud.ID), firstAud.ID)
	equal(t, "reclaimed auditor outcome", mustOutcome(t, reclaimedAud), domain.RunLeaseLost)
	equal(t, "reclaimed auditor epoch bumped", reclaimedAud.LeaseEpoch, firstAud.LeaseEpoch+1)
	equal(t, "auditor lease loss adds no dossier attempts", len(f.dossier(dAud.ID).Attempts), 0)

	// Stale post-sweep submission is still rejected.
	_, err = f.l0.SubmitAuditFindings(f.ctx(), nodePrincipal("audit-node"), kernel.SubmitAuditFindingsRequest{
		RunID: firstAud.ID, LeaseEpoch: firstAud.LeaseEpoch, Findings: []audit.FindingDraft{audFinding},
	})
	expectError(t, err, kernel.ErrStaleEpoch)

	// Replacement auditor was re-enqueued; run it via nodeagent and verify success.
	replacementAud := f.queuedRun(&dAud.ID, domain.RunAuditor, false)
	if replacementAud.ID == firstAud.ID {
		t.Fatalf("expected replacement auditor run ID distinct from %s", firstAud.ID)
	}
	audOut, err := json.Marshal([]audit.FindingDraft{audFinding})
	check(t, err)
	audHost := &observedRuntimeHost{Host: plugin.NewHost(), t: t, output: audOut}
	audAgent := f.agent("audit-node", auditRuntime, map[domain.ID]string{repo.ID: git.root}, audHost)
	worked, err := audAgent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "replacement auditor executed", worked, true)
	equal(t, "replacement auditor persisted finding", len(f.findings(dAud.ID)), 1)

	// 2. Auditor execution failure must never mutate live dossier attempts or wake L2.
	dAudFail := f.delivered(f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Isolate auditor failure"},
	}), domain.DossierDelivered)
	f.completedWorker(dAudFail, "router-v1", m1Runtime, true, 10)
	f.sweep()
	failAud := mustPull(t, f.fleet, "audit-node")
	equal(t, "pulled second auditor", failAud.Role, domain.RunAuditor)
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal("audit-node"), kernel.RunReceipt{
		RunID: failAud.ID, LeaseEpoch: failAud.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: "failure", ErrorMessage: "auditor crashed",
	})
	check(t, err)
	afterFail := f.dossier(dAudFail.ID)
	equal(t, "auditor failure keeps dossier state", afterFail.State, domain.DossierDelivered)
	equal(t, "auditor failure does not wait on L2", afterFail.WaitingOn, domain.WaitNone)
	equal(t, "auditor failure adds no attempts", len(afterFail.Attempts), 0)

	// 3. Proposer lease expiry: stale SubmitProposal/RecordReceipt rejected before and
	// after sweep; sweep marks lease_lost and re-enqueues replacement proposer.
	var failures []domain.ID
	for i := range 2 {
		d := f.create(domain.DossierDraft{
			Intent: domain.IntentDraft{Goal: "Recurring failure for proposer"},
			Tags:   []string{"service"}, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
		})
		_, err := f.l0.AddEvalCase(f.ctx(), owner, kernel.AddEvalCaseRequest{
			DossierID: d.ID, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
			ExpectedFinding: true, EvidenceRefs: []string{"replay:scope"}, Description: "Scope drift", PatternTags: []string{"service"},
		})
		check(t, err)
		d.Attempts = []domain.Attempt{{AttemptNo: 1, FailureClass: new(domain.FailureWrongApproach)}}
		if i == 0 {
			d.Attempts = append(d.Attempts, domain.Attempt{AttemptNo: 2, FailureClass: new(domain.FailureWrongApproach)})
		}
		f.delivered(d, domain.DossierConfirmed)
		failures = append(failures, d.ID)
	}

	f.sweep()
	firstProp := mustPull(t, f.fleet, "audit-node")
	equal(t, "pulled proposer run", firstProp.Role, domain.RunProposer)
	f.advance(dispatch.LeaseTTL + time.Second)
	f.heartbeat("exec-node", nil)
	f.heartbeat("audit-node", nil)

	draft := scopedProposal(failures)
	_, err = f.l0.SubmitProposal(f.ctx(), nodePrincipal("audit-node"), kernel.SubmitProposalRequest{
		RunID: &firstProp.ID, LeaseEpoch: firstProp.LeaseEpoch, Draft: draft,
	})
	expectError(t, err, kernel.ErrStaleEpoch)
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal("audit-node"), kernel.RunReceipt{
		RunID: firstProp.ID, LeaseEpoch: firstProp.LeaseEpoch, Outcome: domain.RunSucceeded,
	})
	expectError(t, err, kernel.ErrStaleEpoch)

	f.sweep()
	var allRuns []domain.Run
	f.view(func(r store.Reader) (err error) {
		allRuns, err = r.Runs(f.ctx(), nil)
		return err
	})
	reclaimedProp := runByID(t, allRuns, firstProp.ID)
	equal(t, "reclaimed proposer outcome", mustOutcome(t, reclaimedProp), domain.RunLeaseLost)
	equal(t, "reclaimed proposer epoch bumped", reclaimedProp.LeaseEpoch, firstProp.LeaseEpoch+1)

	_, err = f.l0.SubmitProposal(f.ctx(), nodePrincipal("audit-node"), kernel.SubmitProposalRequest{
		RunID: &firstProp.ID, LeaseEpoch: firstProp.LeaseEpoch, Draft: draft,
	})
	expectError(t, err, kernel.ErrStaleEpoch)

	propOut, err := json.Marshal(draft)
	check(t, err)
	propHost := &observedRuntimeHost{Host: plugin.NewHost(), t: t, output: propOut}
	propAgent := f.agent("audit-node", auditRuntime, map[domain.ID]string{repo.ID: git.root}, propHost)
	worked, err = propAgent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "replacement proposer executed", worked, true)

	props, err := f.l0.Proposals(f.ctx(), nil)
	check(t, err)
	equal(t, "single proposal submitted after retry", len(props), 1)
	proposal, err := f.l0.RunProposalReplay(f.ctx(), owner, props[0].ID)
	check(t, err)
	equal(t, "proposal entered shadowing", proposal.State, domain.ProposalShadowing)

	// 4. Shadow lease expiry: stale RecordShadowResult/RecordReceipt rejected before and
	// after sweep; sweep marks lease_lost with zero dossier attempts and retries shadow run.
	// A shadow pair re-runs live work, so it pairs a delivered dossier whose worker run ended
	// after the replay, never the confirmed failures behind the proposal. That delivery's own
	// audit runs on the audit node first, as in part 1.
	baseDossier := f.delivered(f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Live work for the shadow pair"},
		Tags:   []string{"service"}, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
	}), domain.DossierDelivered)
	baselineRun := f.completedWorker(baseDossier, "router-v1", m1Runtime, false, 15)
	attemptsBeforeShadow := len(f.dossier(baseDossier.ID).Attempts)
	f.sweep()
	liveAudit := mustPull(t, f.fleet, "audit-node")
	equal(t, "live delivery audit", liveAudit.Role, domain.RunAuditor)
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal("audit-node"), kernel.RunReceipt{
		RunID: liveAudit.ID, LeaseEpoch: liveAudit.LeaseEpoch, Outcome: domain.RunSucceeded,
	})
	check(t, err)
	firstShd := mustPull(t, f.fleet, "exec-node")
	if firstShd.ShadowProposalID == nil || *firstShd.ShadowProposalID != proposal.ID {
		t.Fatalf("expected shadow lease for %s, got %+v", proposal.ID, firstShd)
	}
	f.advance(dispatch.LeaseTTL + time.Second)
	f.heartbeat("exec-node", nil)
	f.heartbeat("audit-node", nil)

	staleObs := evolution.ShadowObservationDraft{
		ProposalID: proposal.ID, DossierID: baseDossier.ID, BaselineRunID: baselineRun.ID,
		ShadowRunID: firstShd.ID, ShadowFirstPass: true, ShadowCost: new(5.0),
	}
	_, err = f.l0.RecordShadowResult(f.ctx(), nodePrincipal("exec-node"), kernel.RecordShadowResultRequest{
		RunID: firstShd.ID, LeaseEpoch: firstShd.LeaseEpoch, Result: staleObs,
	})
	expectError(t, err, kernel.ErrStaleEpoch)
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal("exec-node"), kernel.RunReceipt{
		RunID: firstShd.ID, LeaseEpoch: firstShd.LeaseEpoch, Outcome: domain.RunSucceeded,
	})
	expectError(t, err, kernel.ErrStaleEpoch)

	f.sweep()
	reclaimedShd := runByID(t, f.runs(baseDossier.ID), firstShd.ID)
	equal(t, "reclaimed shadow outcome", mustOutcome(t, reclaimedShd), domain.RunLeaseLost)
	equal(t, "reclaimed shadow epoch bumped", reclaimedShd.LeaseEpoch, firstShd.LeaseEpoch+1)
	equal(t, "shadow lease loss adds no dossier attempts", len(f.dossier(baseDossier.ID).Attempts), attemptsBeforeShadow)

	_, err = f.l0.RecordShadowResult(f.ctx(), nodePrincipal("exec-node"), kernel.RecordShadowResultRequest{
		RunID: firstShd.ID, LeaseEpoch: firstShd.LeaseEpoch, Result: staleObs,
	})
	expectError(t, err, kernel.ErrStaleEpoch)

	replacementShd := f.queuedRun(&baseDossier.ID, domain.RunWorker, true)
	if replacementShd.ID == firstShd.ID {
		t.Fatalf("expected fresh shadow run ID distinct from %s", firstShd.ID)
	}
	shdHost := &observedRuntimeHost{Host: plugin.NewHost(), t: t}
	shdAgent := f.agent("exec-node", m1Runtime, map[domain.ID]string{repo.ID: git.root}, shdHost)
	worked, err = shdAgent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "replacement shadow executed", worked, true)

	proposal = f.proposal(proposal.ID)
	if proposal.ShadowReport == nil || !proposal.ShadowReport.Passed || proposal.ShadowReport.PairedCount != 1 {
		t.Fatalf("expected passing shadow report after retry, got %+v", proposal.ShadowReport)
	}
	pairedEvents(t, f.db)
}

func TestM2ShadowIsolation(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	git := newGitRepo(t)
	baseRef := git.commit("baseline")
	repo := f.registerRepo(git)
	f.registerRuntime("node-1", m1Runtime, repo.ID)
	f.reportProbe("node-1", "pool-1", 50, true, "", nil)
	f.heartbeat("node-1", nil)

	// Confirmed baseline dossier with exact settled cost $2.00.
	dBase := f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Confirmed baseline dossier"},
		Tags:   []string{"service"}, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
	})
	dBase2 := f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Second failure dossier"},
		Tags:   []string{"service"}, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
	})
	for i, d := range []domain.Dossier{dBase, dBase2} {
		_, err := f.l0.AddEvalCase(f.ctx(), owner, kernel.AddEvalCaseRequest{
			DossierID: d.ID, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryOverBuilding,
			ExpectedFinding: true, EvidenceRefs: []string{"replay:iso"}, Description: "Scope", PatternTags: []string{"service"},
		})
		check(t, err)
		d.Attempts = []domain.Attempt{{AttemptNo: 1, FailureClass: new(domain.FailureWrongApproach)}}
		if i == 0 {
			d.Attempts = append(d.Attempts, domain.Attempt{AttemptNo: 2, FailureClass: new(domain.FailureWrongApproach)})
		}
		f.delivered(d, domain.DossierConfirmed)
	}
	dBase = f.dossier(dBase.ID)
	dBase2 = f.dossier(dBase2.ID)
	baseRun := f.completedWorker(dBase, "router-v1", m1Runtime, false, 2.0)
	f.completedWorker(dBase2, "router-v1", m1Runtime, true, 2.0)

	// Live open dossier with a tight $5.00 budget cap to prove active/costly shadow runs
	// never block live enqueue or dossier budget caps.
	dLive := f.create(domain.DossierDraft{
		Intent: domain.IntentDraft{Goal: "Live open dossier"},
		Budget: domain.Budget{CostCap: new(5.0)},
		Tags:   []string{"service"}, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
	})

	// Capture baseline primary metrics, dossier cost, and router state BEFORE any shadow run.
	effBefore := f.efficiency()
	costBefore := metricByName(t, effBefore.Primary, metrics.CostPerConfirmed)
	corrBefore := metricByName(t, effBefore.Primary, metrics.ActiveCorrections)
	defBefore := metricByName(t, effBefore.Primary, metrics.ReportedDefectRate)
	baseViewBefore := f.viewDossier(dBase.ID)
	routerBefore := f.activeGenome(domain.TrackRouterState)
	near(t, "baseline CostPerConfirmed", *costBefore.Reading.Value, 2.0)
	near(t, "baseline dossier cost", *baseViewBefore.Cost.Value, 2.0)

	// Advance proposal to ProposalShadowing.
	prop, err := f.l0.SubmitProposal(f.ctx(), owner, kernel.SubmitProposalRequest{
		Draft: scopedProposal([]domain.ID{dBase.ID, dBase2.ID}),
	})
	check(t, err)
	prop, err = f.l0.RunProposalReplay(f.ctx(), owner, prop.ID)
	check(t, err)
	equal(t, "shadowing state", prop.State, domain.ProposalShadowing)

	// Lease an active shadow run on dBase AND manually enqueue/lease a costly shadow run on dLive.
	shdRun := f.enqueue(dispatch.EnqueueRequest{
		DossierID: dBase.ID, Role: domain.RunWorker, Provenance: domain.RunFromScheduled,
		ShadowProposalID: &prop.ID, ShadowOfRunID: &baseRun.ID, TriggerKind: "shadow",
	})
	pulledShd := mustPull(t, f.fleet, "node-1")
	equal(t, "leased shadow run", pulledShd.ID, shdRun.ID)

	// 1. While shadow run is OPEN (no cost yet), primary CostPerConfirmed MUST remain measured at 2.00!
	effOpen := f.efficiency()
	costOpen := metricByName(t, effOpen.Primary, metrics.CostPerConfirmed)
	if costOpen.Reading.Value == nil {
		t.Fatalf("open shadow run invalidated primary CostPerConfirmed: %+v", costOpen)
	}
	near(t, "CostPerConfirmed unchanged while shadow open", *costOpen.Reading.Value, 2.0)

	// 2. Shadow run cannot commit side effects, record verdicts, or attach delivery/artifacts/probes/changed_paths.
	opID := domain.SideEffectOpID(dBase.ID, dBase.Intent.Rev, domain.ActionPush, "refs/heads/main")
	checkRes, err := f.l0.CheckSideEffect(f.ctx(), nodePrincipal("node-1"), kernel.CheckSideEffectRequest{
		RunID: pulledShd.ID, LeaseEpoch: pulledShd.LeaseEpoch, LeaseNonce: f.nonces[pulledShd.ID], DossierID: dBase.ID,
		IntentRev: dBase.Intent.Rev, Action: domain.ActionPush, Target: "refs/heads/main",
	})
	check(t, err)
	equal(t, "shadow side effect disallowed", checkRes.Allowed, false)
	equal(t, "shadow side effect reason", checkRes.Reason, "read_only_run")
	equal(t, "shadow side effect creates zero live rows", len(f.viewDossier(dBase.ID).SideEffects), 0)

	_, err = f.l0.RecordSideEffect(f.ctx(), nodePrincipal("node-1"), kernel.RecordSideEffectRequest{
		OpID: opID, RunID: pulledShd.ID, LeaseEpoch: pulledShd.LeaseEpoch, LeaseNonce: f.nonces[pulledShd.ID], State: domain.SideEffectCommitted,
	})
	expectError(t, err, kernel.ErrForbidden)

	_, err = f.l0.RecordVerdict(f.ctx(), domain.Principal{ID: pulledShd.ID, Kind: domain.PrincipalRun}, kernel.VerdictRequest{
		DossierID: dBase.ID, ArtifactSHA256: dBase.Delivery.ArtifactSHA256, IntentRev: dBase.Intent.Rev,
		Decision: domain.DecisionReject, Reason: "shadow verdict attempt", IdempotencyKey: "shadow-v-1",
	})
	expectError(t, err, kernel.ErrForbidden)

	rogueArt := fixtureArtifact(domain.ArtifactCommit, "rogue shadow commit")
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal("node-1"), kernel.RunReceipt{
		RunID: pulledShd.ID, LeaseEpoch: pulledShd.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{rogueArt}, DeliverySHA256: &rogueArt.SHA256,
	})
	if err == nil {
		t.Fatal("shadow receipt with delivery artifact must be rejected")
	}
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal("node-1"), kernel.RunReceipt{
		RunID: pulledShd.ID, LeaseEpoch: pulledShd.LeaseEpoch, Outcome: domain.RunSucceeded,
		ChangedPaths: []string{"rogue.go"},
	})
	if err == nil {
		t.Fatal("shadow receipt with changed_paths must be rejected")
	}

	// 3. Settle shadow run with a huge $50.00 cost on dBase: MetaOverheadShare includes it while
	// primary CostPerConfirmed stays at 2.00. Advance the clock past the Efficiency view's
	// at-most-once-per-60s recompute interval (live-budget requirement 5) first, so this read
	// recomputes instead of reusing effOpen's memoized (pre-settle) snapshot.
	f.succeed("node-1", pulledShd, nil, nil, nil, 50.0)
	f.advance(61 * time.Second)
	metaSettled := metricByName(t, f.efficiency().Weight, metrics.MetaOverheadShare)
	if metaSettled.Reading.Value == nil || *metaSettled.Reading.Value <= 0.5 {
		t.Fatalf("expected MetaOverheadShare to include $50 shadow overhead, got %+v", metaSettled)
	}
	f.insertRun(domain.Run{
		DossierID: &dLive.ID, IntentRev: dLive.Intent.Rev, Role: domain.RunWorker, Runtime: m1Runtime,
		NodeID: "node-1", LeaseEpoch: 1, ShadowProposalID: &prop.ID, Cost: new(50.0), CostBasis: new(domain.BasisMeasured),
		EndedAt: new(f.clock.Now()), Outcome: new(domain.RunSucceeded),
	})
	// Active shadow run on dLive must NOT invalidate primary metrics or block live worker enqueue.
	f.insertRun(domain.Run{
		DossierID: &dLive.ID, IntentRev: dLive.Intent.Rev, Role: domain.RunWorker, Runtime: m1Runtime,
		NodeID: "node-1", LeaseEpoch: 1, ShadowProposalID: &prop.ID,
	})

	// 4. Primary metrics, dossier view cost/evidence, git HEAD, and router state are UNCHANGED
	// even with settled ($100 total) + open shadow runs; MetaOverheadShare reflects shadow overhead
	// once all shadow runs are settled (here open shadow run makes meta share unavailable, so check
	// primary metrics while shadow is open AND MetaOverheadShare after settling!).
	effAfter := f.efficiency()
	costAfter := metricByName(t, effAfter.Primary, metrics.CostPerConfirmed)
	corrAfter := metricByName(t, effAfter.Primary, metrics.ActiveCorrections)
	defAfter := metricByName(t, effAfter.Primary, metrics.ReportedDefectRate)
	baseViewAfter := f.viewDossier(dBase.ID)
	routerAfter := f.activeGenome(domain.TrackRouterState)

	if costAfter.Reading.Value == nil {
		t.Fatalf("shadow runs invalidated primary CostPerConfirmed: %+v", costAfter)
	}
	near(t, "CostPerConfirmed unaffected by $50 settled + open shadow runs", *costAfter.Reading.Value, *costBefore.Reading.Value)
	if !reflect.DeepEqual(corrAfter.Ratio, corrBefore.Ratio) || defAfter.Reading.Unavailable != defBefore.Reading.Unavailable {
		t.Fatalf("primary correction/defect metrics drifted: before=(%v,%v) after=(%v,%v)", corrBefore, defBefore, corrAfter, defAfter)
	}
	near(t, "DossierView.Cost unaffected by $50 shadow run", *baseViewAfter.Cost.Value, *baseViewBefore.Cost.Value)
	equal(t, "DossierView.Attempts unchanged", len(baseViewAfter.Attempts), len(baseViewBefore.Attempts))
	equal(t, "DossierView.ArtifactLinks unchanged", len(baseViewAfter.ArtifactLinks), len(baseViewBefore.ArtifactLinks))
	equal(t, "DossierView.SideEffects unchanged", len(baseViewAfter.SideEffects), 0)
	equal(t, "router state untouched by shadow run", routerAfter.Version, routerBefore.Version)
	equal(t, "git HEAD untouched", git.run("rev-parse", "HEAD"), baseRef)

	// 5. Active + costly ($50) shadow runs on dLive must NOT block live worker enqueue or trip dLive's $5 budget cap!
	f.sweep()
	liveQueued := f.queuedRun(&dLive.ID, domain.RunWorker, false)
	equal(t, "live worker enqueued despite active+costly shadow runs", liveQueued.ShadowProposalID == nil, true)
	pairedEvents(t, f.db)
}

func TestM2EmergencyRollbackOverridesActivePins(t *testing.T) {
	t.Parallel()
	f := newM2Fleet(t, t.TempDir())
	// Promote policy-v2 so new dossiers pin to policy-v2.
	promoted, err := f.promotePolicy(genome.PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
		SkipJustification: "Scoped anti-pattern",
		Diff: domain.PolicyDiff{AddAntiPatterns: []domain.AntiPattern{{
			ID: "ap-1", Tags: []string{"service"}, Text: "Keep scope tight",
		}}},
	})
	check(t, err)
	equal(t, "promoted label", promoted.Label, "policy-v2")

	// Create one open dossier and one confirmed dossier pinned to policy-v2.
	dOpen := f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Open work on policy-v2"}})
	dDone := f.delivered(f.create(domain.DossierDraft{Intent: domain.IntentDraft{Goal: "Confirmed work on policy-v2"}}), domain.DossierConfirmed)
	equal(t, "open dossier pinned to v2", dOpen.PolicyPackVer, "policy-v2")
	equal(t, "confirmed dossier pinned to v2", dDone.PolicyPackVer, "policy-v2")

	// Also attach an experiment assignment pinned to policy-v2 to confirm ITT initial arm is
	// preserved while PinDeviations increments on emergency rollback (SPEC §6.6).
	propID := f.ids.NewID()
	expID := f.ids.NewID()
	f.update(func(tx store.Tx) error {
		p := domain.Proposal{
			ID: propID, Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
			Title: "Rollback pin test", CreatedBy: owner, BaseGenomeVer: 2, State: domain.ProposalCanary,
			CreatedAt: f.clock.Now(), ExpiresAt: f.clock.Now().Add(14 * 24 * time.Hour), UpdatedAt: f.clock.Now(),
		}
		if err := tx.InsertProposal(f.ctx(), p, f.event(domain.EventProposalCreated, domain.EntityProposal, p.ID, nil)); err != nil {
			return err
		}
		x := domain.Experiment{
			ID: expID, ProposalID: propID, Layer: domain.LayerPolicy, State: domain.ExperimentActive,
			ControlVer: "policy-v2", TreatmentVer: "proposal:" + string(propID), FrozenMetricDefVer: 1, FrozenOpposingVer: "policy-v2",
			CanaryShare: 0.1, MinMeaningfulEffect: 0.05, ObservationWindow: 24 * time.Hour, StopLossLine: 0.2,
			DefectMarginPP: 0.02, CorrectionMarginRel: 0.10, Alpha: 0.05,
			StartedAt: f.clock.Now(), WindowEndsAt: f.clock.Now().Add(24 * time.Hour),
		}
		if err := tx.InsertExperiment(f.ctx(), x, f.event(domain.EventExperimentStarted, domain.EntityExperiment, x.ID, nil)); err != nil {
			return err
		}
		a := domain.ExperimentAssignment{
			ExperimentID: expID, DossierID: dOpen.ID, Arm: domain.ArmControl, ClusterKey: "KR:" + string(dOpen.KRID),
			Stratum: "unspecified/", AssignedPolicyVer: "policy-v2", AssignedAt: f.clock.Now(),
		}
		return tx.InsertExperimentAssignment(f.ctx(), a, f.event(domain.EventExperimentStarted, domain.EntityExperiment, expID, &dOpen.ID))
	})

	rolled, err := f.l0.RollbackGenome(f.ctx(), owner, kernel.RollbackGenomeRequest{
		Track: domain.TrackPolicyPack, Reason: "emergency rollback",
	})
	check(t, err)
	equal(t, "rollback label", rolled.Label, "policy-v3")
	equal(t, "open dossier pin overridden", f.dossier(dOpen.ID).PolicyPackVer, "policy-v3")
	equal(t, "confirmed dossier pin unchanged", f.dossier(dDone.ID).PolicyPackVer, "policy-v2")

	var assigns []domain.ExperimentAssignment
	f.view(func(r store.Reader) (err error) {
		assigns, err = r.DossierAssignments(f.ctx(), dOpen.ID)
		return err
	})
	equal(t, "assignment count", len(assigns), 1)
	equal(t, "ITT arm preserved", assigns[0].Arm, domain.ArmControl)
	equal(t, "pin deviation counted", assigns[0].PinDeviations, 1)
	pairedEvents(t, f.db)
}

// m2TimeoutScale stretches the wall-clock bounds in TestM2WatchAndNodeProcesses.
// The auditor wait keys off the node-audit lease and the recorded finding; the
// factor only covers the remaining polls when the host is loaded.
const m2TimeoutScale = 4

func m2Timeout(d time.Duration) time.Duration {
	return raceScale(d) * m2TimeoutScale
}

func TestM2WatchAndNodeProcesses(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	baseRef := g.commit("anchor")
	p := newCLI(t)
	p.start("50ms", "--listen", "127.0.0.1:0")
	p.runJSON("budget", "set", "--scope", "team", "--daily-usd", "1000")

	obj := decodeID(t, p.runJSON("objective", "add", "--title", "Phase 2 E2E", "--priority", "1"))
	kr := decodeID(t, p.runJSON("kr", "add", "--objective", string(obj), "--title", "End to end M2"))
	repo := decodeID(t, p.runJSON("repo", "add", "--path", g.root, "--all"))
	targetJSON := `{"repo_id":"` + string(repo) + `","paths_hint":["delivery.txt"]}`
	probeCheck := `{"id":"probe-1","kind":"probe","spec":"true","required":true}`

	// Create d1 and d2 while only exec-node (model low) is online so exec-node deterministically
	// runs both workers at baseline $10/run without stealing node-audit's mid-tier auditor/proposer
	// runs. Complexity S keeps the workers at the low base tier.
	d1 := decodeID(t, p.runJSON(
		"dossier", "add", "--kr", string(kr), "--goal", "Primary scoped feature",
		"--tag", "service", "--check", probeCheck, "--repo-target", targetJSON, "--complexity", "S",
	))
	// d2 is code too, so it owes a passing probe as well as the human sign-off.
	humanCheck := `{"id":"human-1","kind":"human","spec":"human signoff","required":true}`
	d2 := decodeID(t, p.runJSON(
		"dossier", "add", "--kr", string(kr), "--goal", "Audited scoped feature", "--tag", "service",
		"--check", probeCheck, "--check", humanCheck, "--repo-target", targetJSON, "--depends-on", string(d1), "--complexity", "S",
	))
	p.authorizeMerge(d1, "refs/heads/main")

	// exec-node serves low/mid/high; audit-node serves cross-vendor strong. The settings of a
	// node belong to its home, so audit-node joins from its own.
	p.runJSON("node", "register", "--id", "node-exec", "--runtime", "fake", "--repo", string(repo))
	watchLog, err := os.ReadFile(p.watcherLog)
	check(t, err)
	_, address, ok := strings.Cut(string(watchLog), "watch.sock, ")
	if !ok {
		t.Fatalf("watcher printed no address: %s", watchLog)
	}
	address, _, _ = strings.Cut(address, "\n")
	token, _, _ := strings.Cut(string(p.run("--text", "token", "mint", "--member", string(owner.ID))), "\n")
	auditHome := &cliFixture{t: t, bin: p.bin, home: filepath.Join(t.TempDir(), "audit"), watcherLog: p.watcherLog}
	auditHome.run("join", "http://"+address, "--member", string(owner.ID), "--token", token, "--node", "node-audit",
		"--runtime", fakeRuntimeJSON(t, "fake-audit", "pool-audit", fixtureModels(domain.TierMid)), "--repo", string(repo)+"="+g.root)

	execNode := p.startNode("node-exec", "fake", "pool-exec", fixtureModels(domain.TierLow), []string{
		"TEUET_FAKE_REMAINING_UNITS=20", "TEUET_FAKE_CAPACITY_UNITS=20", "TEUET_FAKE_COST=10.0",
	}, repo, g)
	// Only exec-node has the delivery in its store, so d2 must be merged before audit-node can lease.
	p.poll("d1 confirmed and d2 merged on exec-node", m2Timeout(20*time.Second), func() bool {
		d2View := p.showFleetDossier(d2)
		merged := false
		for _, r := range d2View.Runs {
			merged = merged || r.Role == domain.RunMerge && r.Outcome != nil && *r.Outcome == domain.RunSucceeded
		}
		return merged && d2View.Dossier.State == domain.DossierDelivered && p.showFleetDossier(d1).Dossier.State == domain.DossierConfirmed
	})
	headBeforeShadow := g.run("rev-parse", "HEAD")
	if headBeforeShadow == baseRef {
		t.Fatal("confirmed delivery did not move the protected branch")
	}

	// 1. Bring cross-vendor audit-node online now that d2 is delivered -> teuet watch
	// routes d2's mid-tier auditor run to node-audit and receives its finding over RPC.
	outputFile := filepath.Join(p.home, "fake-output.json")
	audPayload, err := json.Marshal([]audit.FindingDraft{{
		Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
		EvidenceRefs: []string{"proc:diff"}, RecommendedAction: "Keep response minimal",
	}})
	check(t, err)
	check(t, os.WriteFile(outputFile, audPayload, 0o600))
	auditNode := auditHome.startNode("node-audit", "fake-audit", "pool-audit", fixtureModels(domain.TierMid), []string{
		"TEUET_FAKE_REMAINING_UNITS=20", "TEUET_FAKE_CAPACITY_UNITS=20", "TEUET_FAKE_COST=0.02",
		"TEUET_FAKE_OUTPUT_FILE=" + outputFile,
	}, repo, g)
	// Auditor base tier is mid, so only node-audit (model "mid") can take the lease.
	// Wait for that lease and the finding it records, not for every other run to settle.
	var auditorTier string
	p.poll("auditor run leased by node-audit and finding recorded", m2Timeout(20*time.Second), func() bool {
		view := decodeJSON[struct {
			Dossier struct {
				State domain.DossierState `json:"state"`
			} `json:"dossier"`
			Findings []domain.AuditFinding `json:"findings"`
			Runs     []struct {
				Role             domain.RunRole     `json:"role"`
				NodeID           domain.ID          `json:"node_id"`
				LeaseEpoch       int64              `json:"lease_epoch"`
				ModelTier        *string            `json:"model_tier"`
				ShadowProposalID *domain.ID         `json:"shadow_proposal_id"`
				Outcome          *domain.RunOutcome `json:"outcome"`
			} `json:"runs"`
		}](t, p.runJSON("dossier", "show", string(d2)))
		if view.Dossier.State != domain.DossierDelivered {
			return false
		}
		leased := false
		for _, r := range view.Runs {
			if r.Role != domain.RunAuditor || r.ShadowProposalID != nil {
				continue
			}
			if r.NodeID != "" && r.NodeID != "node-audit" {
				t.Fatalf("auditor leased by %s, want node-audit (tier mid)", r.NodeID)
			}
			if r.NodeID == "node-audit" && r.LeaseEpoch >= 1 {
				leased = true
				if r.ModelTier != nil {
					auditorTier = *r.ModelTier
				}
			}
		}
		return leased && len(view.Findings) == 1
	})
	if auditorTier != string(domain.TierMid) {
		t.Fatalf("auditor tier = %q, want mid", auditorTier)
	}

	// Verify v3 Now view contract and detector visibility.
	nowView := decodeJSON[struct {
		ContractVersion int                 `json:"contract_version"`
		DetectorAlerts  domain.Reading[int] `json:"detector_alerts"`
	}](t, p.runJSON("now"))
	equal(t, "now v3 contract", nowView.ContractVersion, domain.ReadContractVersion)
	if nowView.DetectorAlerts.Value == nil {
		t.Fatalf("expected measured detector_alerts in now view: %+v", nowView.DetectorAlerts)
	}

	// 2. Seed eval cases and recurring escaped defects across d1+d2, swap fake-output to
	// a valid scoped ProposalDraft, and watch teuet watch + node-audit produce a proposal!
	p.runJSON("eval", "add", string(d1), "--source", "correction", "--category", "over_building",
		"--expected-finding", "--description", "Scope drift 1", "--evidence", "ev:1", "--tag", "service")
	p.runJSON("eval", "add", string(d2), "--source", "correction", "--category", "over_building",
		"--expected-finding", "--description", "Scope drift 2", "--evidence", "ev:2", "--tag", "service")
	propPayload, err := json.Marshal(scopedProposal([]domain.ID{d1, d2}))
	check(t, err)
	check(t, os.WriteFile(outputFile, propPayload, 0o600))
	// Confirm d2 via human approve, then report 3 distinct escaped defects across d1 and d2
	// to cross the recurrence threshold (>=3 occurrences across >=2 dossiers). The required
	// human check gates d2's confirmation, not a pre-merge authorization Ask: the reversible
	// merge already landed on delivery, so no Ask is open here.
	view := decodeJSON[struct {
		Asks []domain.Ask `json:"asks"`
	}](t, p.runJSON("dossier", "show", string(d2)))
	if len(view.Asks) != 0 {
		t.Fatalf("expected no pre-merge authorization Ask for d2: %+v", view.Asks)
	}
	p.runJSON("approve", string(d2))
	p.poll("d2 published and confirmed", m2Timeout(15*time.Second), func() bool { return p.showFleetDossier(d2).Dossier.State == domain.DossierConfirmed })
	headBeforeShadow = g.run("rev-parse", "HEAD")
	p.runJSON("defect", "report", "--dossier", string(d1))
	p.runJSON("defect", "report", "--dossier", string(d2))
	p.runJSON("defect", "report", "--dossier", string(d1), "--follow-up", string(d2))

	var propID domain.ID
	p.poll("proposer submits proposal via plugin contract", m2Timeout(15*time.Second), func() bool {
		evo := decodeJSON[domain.EvolutionView](t, p.runJSON("evolution"))
		if len(evo.Proposals) == 0 {
			return false
		}
		propID = evo.Proposals[0].ID
		return evo.Proposals[0].State == domain.ProposalDraft
	})
	// CostPerConfirmed must be read after every non-shadow run has an outcome.
	// A still-running auditor or proposer (the audit node charges $0.02) lands
	// after a premature snapshot and moves the primary metric.
	nonShadowSettled := func(id domain.ID) bool {
		t.Helper()
		view := decodeJSON[struct {
			Runs []struct {
				Outcome          *domain.RunOutcome `json:"outcome"`
				ShadowProposalID *domain.ID         `json:"shadow_proposal_id"`
			} `json:"runs"`
		}](t, p.runJSON("dossier", "show", string(id)))
		for _, r := range view.Runs {
			if r.ShadowProposalID == nil && r.Outcome == nil {
				return false
			}
		}
		return true
	}
	var effBefore domain.EfficiencyView
	p.poll("non-shadow runs settled and CostPerConfirmed measured", m2Timeout(15*time.Second), func() bool {
		if !nonShadowSettled(d1) || !nonShadowSettled(d2) {
			return false
		}
		effBefore = decodeJSON[domain.EfficiencyView](t, p.runJSON("efficiency"))
		return metricByName(t, effBefore.Primary, metrics.CostPerConfirmed).Reading.Value != nil
	})
	auditNode.stop()
	p.poll("in-flight meta runs settled after audit node stops", m2Timeout(15*time.Second), func() bool {
		return nonShadowSettled(d1) && nonShadowSettled(d2)
	})
	effBefore = decodeJSON[domain.EfficiencyView](t, p.runJSON("efficiency"))
	costBefore := metricByName(t, effBefore.Primary, metrics.CostPerConfirmed)
	if costBefore.Reading.Value == nil {
		t.Fatalf("expected measured CostPerConfirmed before shadow: %+v", costBefore)
	}

	// Observe another maintenance cycle before checking the proposal count.
	lastScan := func() time.Time {
		repos := readValue(t, "repositories", cliJSON[cliNow](p, "now").Repositories)
		return readValue(t, "last successful scan", repos[0].LastSuccess)
	}
	previousScan := lastScan()
	p.until("another repository scan", func() bool {
		return lastScan().After(previousScan)
	})
	evoView := decodeJSON[domain.EvolutionView](t, p.runJSON("evolution"))
	equal(t, "single proposal created for signal cluster", len(evoView.Proposals), 1)

	// 3. Operator runs `teuet proposal replay <id>` -> enters shadowing. A shadow pair re-runs live
	// work only, so new work arrives: a one-shot node runs its baseline worker, which commits nothing
	// (a failed first pass at measured $0), then teuet watch enqueues the paired shadow run ->
	// node-exec runs it in an isolated clone, where the candidate passes, and reports /node/shadow-result.
	execNode.stop()
	replayed := decodeJSON[domain.Proposal](t, p.runJSON("proposal", "replay", string(propID)))
	equal(t, "replayed proposal state", replayed.State, domain.ProposalShadowing)
	p.runJSON("dossier", "add", "--kr", string(kr), "--goal", "Live scoped feature",
		"--tag", "service", "--repo-target", targetJSON, "--complexity", "S")
	baseline := p.startNode("node-exec", "fake", "pool-exec", fixtureModels(domain.TierLow), []string{
		"TEUET_FAKE_REMAINING_UNITS=20", "TEUET_FAKE_CAPACITY_UNITS=20", "TEUET_FAKE_COST=0", "TEUET_FAKE_MODE=noop",
	}, repo, g, "--once")
	<-baseline.done
	p.startNode("node-exec", "fake", "pool-exec", fixtureModels(domain.TierLow), []string{
		"TEUET_FAKE_REMAINING_UNITS=20", "TEUET_FAKE_CAPACITY_UNITS=20", "TEUET_FAKE_COST=5.0",
	}, repo, g)

	p.poll("shadow run executes and updates ShadowReport", m2Timeout(20*time.Second), func() bool {
		prop := decodeJSON[domain.Proposal](t, p.runJSON("proposal", "show", string(propID)))
		return prop.ShadowReport != nil && prop.ShadowReport.PairedCount >= 1
	})

	// Verify shadow run caused zero side effects on git HEAD or primary CostPerConfirmed.
	equal(t, "git HEAD unchanged after shadow run", g.run("rev-parse", "HEAD"), headBeforeShadow)
	effAfter := decodeJSON[domain.EfficiencyView](t, p.runJSON("efficiency"))
	costAfter := metricByName(t, effAfter.Primary, metrics.CostPerConfirmed)
	if costAfter.Reading.Value == nil {
		t.Fatalf("expected measured CostPerConfirmed after shadow: %+v", costAfter)
	}
	near(t, "primary CostPerConfirmed unchanged by shadow process run", *costAfter.Reading.Value, *costBefore.Reading.Value)

	// 4. Operator starts canary via `teuet proposal canary <id>` if shadow passed; verify CLI path.
	finalProp := decodeJSON[domain.Proposal](t, p.runJSON("proposal", "show", string(propID)))
	if finalProp.ShadowReport == nil || !finalProp.ShadowReport.Passed {
		var bc, cc float64
		if finalProp.ShadowReport != nil && finalProp.ShadowReport.BaselineMeanCost.Value != nil {
			bc = *finalProp.ShadowReport.BaselineMeanCost.Value
		}
		if finalProp.ShadowReport != nil && finalProp.ShadowReport.CandidateMeanCost.Value != nil {
			cc = *finalProp.ShadowReport.CandidateMeanCost.Value
		}
		t.Fatalf("expected passing shadow report from process run: %+v (baseCost=%v candCost=%v)",
			finalProp.ShadowReport, bc, cc)
	}
	exp := decodeJSON[domain.Experiment](t, p.runJSON("proposal", "canary", string(propID), "--minimum-effect", "0.01", "--stop-loss", "0.5"))
	equal(t, "canary started via CLI", exp.State, domain.ExperimentActive)
	if strings.TrimSpace(string(exp.ID)) == "" {
		t.Fatalf("expected non-empty experiment ID: %+v", exp)
	}
	checkSQLPairs(t, sqlLedger(t, filepath.Join(p.home, "ledger.sqlite"), true))
}
