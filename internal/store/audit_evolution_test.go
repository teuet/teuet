package store

import (
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func seedAuditEvolution(t *testing.T, db Database, now time.Time) (domain.Dossier, domain.Dossier, domain.Node, domain.PoolSnapshot, domain.Run, domain.Run) {
	t.Helper()
	ctx := t.Context()
	d1, d2, repo, node := seedFleetBase(t, db, now)
	pool := domain.PoolSnapshot{
		ID:                "pool-1",
		NodeID:            node.ID,
		Runtime:           "claude",
		Models:            []string{"model-mid"},
		AllowedRepos:      []domain.ID{repo.ID},
		Circuit:           domain.CircuitClosed,
		RemainingUnits:    domain.Measured(10, now),
		RemainingFraction: domain.Measured(0.8, now),
		LastProbeAt:       &now,
		ProbeOK:           ptr(true),
		UpdatedAt:         now,
	}
	workerRun := domain.Run{
		ID:             "run-worker-1",
		DossierID:      &d1.ID,
		Role:           domain.RunWorker,
		Runtime:        "codex",
		Model:          ptr("model-mid"),
		NodeID:         node.ID,
		LeaseEpoch:     1,
		PoolID:         pool.ID,
		ShardKey:       "KR:kr-1",
		RouterStateVer: "router-v1",
		PolicyPackVer:  "policy-v1",
		IntentRev:      1,
		ReservedCost:   0.5,
		QueuedAt:       now,
	}.Classified()
	auditorRun := domain.Run{
		ID:                   "run-auditor-1",
		DossierID:            &d1.ID,
		Role:                 domain.RunAuditor,
		Runtime:              "claude",
		Model:                ptr("model-mid"),
		NodeID:               node.ID,
		LeaseEpoch:           1,
		PoolID:               pool.ID,
		ShardKey:             "KR:kr-1",
		ReviewerIndependence: domain.ReviewerCrossVendor,
		RouterStateVer:       "router-v1",
		PolicyPackVer:        "policy-v1",
		IntentRev:            1,
		ReservedCost:         0.2,
		QueuedAt:             now,
		TriggerKind:          string(domain.TriggerSecondRework),
	}.Classified()
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.UpsertPool(ctx, pool, event("ev-m2-pool", domain.EventPoolProbeRecorded, domain.EntityPool, pool.ID)))
		must(t, tx.InsertRun(ctx, workerRun, event("ev-m2-worker", domain.EventRunStarted, domain.EntityRun, workerRun.ID)))
		return tx.InsertRun(ctx, auditorRun, event("ev-m2-auditor", domain.EventRunStarted, domain.EntityRun, auditorRun.ID))
	}))
	return d1, d2, node, pool, workerRun, auditorRun
}

func makeFinding(id, dossierID, auditorRunID domain.ID, now time.Time) domain.AuditFinding {
	refs := []string{"run:" + string(auditorRunID), "ev-1"}
	h := domain.EvidenceSetHash(refs)
	return domain.AuditFinding{
		ID:                id,
		DossierID:         dossierID,
		Category:          domain.AuditOverBuilding,
		Severity:          domain.SeverityP1,
		EvidenceRefs:      refs,
		EvidenceHash:      h,
		DedupeKey:         domain.FindingDedupeKey(dossierID, domain.AuditOverBuilding, h),
		RecommendedAction: "Trim unrequested abstraction",
		Scope:             "dossier",
		Addressee:         testActor.ID,
		ShardKey:          "KR:kr-1",
		AuditorRunID:      auditorRunID,
		PolicyPackVer:     "policy-v1",
		State:             domain.FindingOpen,
		CreatedAt:         now,
	}
}

func makeProposal(id domain.ID, dossierID domain.ID, now time.Time) domain.Proposal {
	return domain.Proposal{
		ID:                id,
		Track:             domain.TrackPolicyPack,
		Layer:             domain.LayerPolicy,
		LadderRung:        domain.LadderAntiPattern,
		SkipJustification: "Probe cannot detect semantic drift",
		Title:             "Tag-scoped anti-pattern for Go error wrapping",
		Diff: domain.PolicyDiff{
			TargetFields: []string{"anti_patterns"},
			AddAntiPatterns: []domain.AntiPattern{{
				ID:      "ap-1",
				Tags:    []string{"go"},
				Text:    "Wrap store errors with context",
				AddedAt: now,
			}},
		},
		NamedFailures: []domain.ID{dossierID},
		CreatedBy:     testActor,
		BaseGenomeVer: 1,
		State:         domain.ProposalDraft,
		CreatedAt:     now,
		ExpiresAt:     now.Add(14 * 24 * time.Hour),
		UpdatedAt:     now,
	}
}

func TestAuditEvolutionMissingRecordsAndEmptyLists(t *testing.T) {
	onBothStores(t, testAuditEvolutionMissingRecordsAndEmptyLists)
}

func testAuditEvolutionMissingRecordsAndEmptyLists(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	missingID := domain.ID("missing")
	draft := domain.ProposalDraft

	must(t, db.View(ctx, func(r Reader) error {
		missingCases := []struct {
			name string
			err  error
		}{
			{"audit finding", discard(r.AuditFinding(ctx, missingID))},
			{"blind sample", discard(r.BlindSample(ctx, missingID))},
			{"eval case", discard(r.EvalCase(ctx, missingID))},
			{"genome version", discard(r.GenomeVersion(ctx, domain.TrackPolicyPack, 1))},
			{"active genome", discard(r.ActiveGenome(ctx, domain.TrackRouterState))},
			{"proposal", discard(r.Proposal(ctx, missingID))},
		}
		for _, tc := range missingCases {
			if !errors.Is(tc.err, ErrNotFound) {
				t.Errorf("%s: got %v, want ErrNotFound", tc.name, tc.err)
			}
		}

		findings, err := r.AuditFindings(ctx, nil)
		must(t, err)
		equal(t, findings, []domain.AuditFinding{})
		findingsByDossier, err := r.AuditFindings(ctx, &missingID)
		must(t, err)
		equal(t, findingsByDossier, []domain.AuditFinding{})

		samples, err := r.BlindSamples(ctx, "")
		must(t, err)
		equal(t, samples, []domain.BlindSample{})
		samplesByWeek, err := r.BlindSamples(ctx, "2025-W06")
		must(t, err)
		equal(t, samplesByWeek, []domain.BlindSample{})

		evals, err := r.EvalCases(ctx)
		must(t, err)
		equal(t, evals, []domain.EvalCase{})

		allGenomes, err := r.GenomeVersions(ctx, "")
		must(t, err)
		equal(t, allGenomes, []domain.GenomeVersion{})
		trackGenomes, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
		must(t, err)
		equal(t, trackGenomes, []domain.GenomeVersion{})

		proposals, err := r.Proposals(ctx, nil)
		must(t, err)
		equal(t, proposals, []domain.Proposal{})
		proposalsByState, err := r.Proposals(ctx, &draft)
		must(t, err)
		equal(t, proposalsByState, []domain.Proposal{})

		shadows, err := r.ShadowObservations(ctx, missingID)
		must(t, err)
		equal(t, shadows, []domain.ShadowObservation{})
		return nil
	}))
}

func TestAuditEvolutionRecordRoundTripsAndReopen(t *testing.T) {
	onBothStores(t, testAuditEvolutionRecordRoundTripsAndReopen)
}

func testAuditEvolutionRecordRoundTripsAndReopen(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	ids := &seqIDs{prefix: "ev-m2"}
	db := open()

	now := testTime
	later := now.Add(time.Hour)
	unrounded := now.In(time.FixedZone("offset", -4*60*60)).Add(321 * time.Nanosecond)
	d1, d2, node, pool, workerRun, auditorRun := seedAuditEvolution(t, db, now)

	// Dossier task_type + tags round-trip (insert and update).
	d3 := makeDossier("d-3")
	d3.TaskType = "feature"
	d3.Tags = []string{"go", "sqlite"}
	d3.CreatedAt, d3.LastEventAt = now, now

	// New §5.1 detector alert kinds round-trip.
	detectorAlerts := []domain.Alert{
		{ID: "al-idle", Kind: domain.AlertIdleWait, RootCauseKey: "idle_wait:l2:d-1", Addressee: testActor.ID, Tier: domain.InboxP1, Message: "waiting on l2", DossierIDs: []domain.ID{d1.ID}, State: domain.AlertOpen, OpenedAt: now},
		{ID: "al-loop", Kind: domain.AlertLoop, RootCauseKey: "loop:capability:d-1", Addressee: testActor.ID, Tier: domain.InboxP1, Message: "repeated failure", DossierIDs: []domain.ID{d1.ID}, State: domain.AlertOpen, OpenedAt: now},
		{ID: "al-deliv", Kind: domain.AlertDeliveredUnconfirmed, RootCauseKey: "delivered_unconfirmed:d-1", Addressee: testActor.ID, Tier: domain.InboxP1, Message: "unconfirmed >72h", DossierIDs: []domain.ID{d1.ID}, State: domain.AlertOpen, OpenedAt: now},
		{ID: "al-zombie", Kind: domain.AlertZombie, RootCauseKey: "zombie:d-2", Addressee: testActor.ID, Tier: domain.InboxFYI, Message: "approaching auto-park", DossierIDs: []domain.ID{d2.ID}, State: domain.AlertOpen, OpenedAt: now},
	}

	// Findings (one open + held, one dismissed with human verbatim proof).
	findingB := makeFinding("f-b", d1.ID, auditorRun.ID, now)
	findingB.HeldFromDigest = true
	findingA := makeFinding("f-a", d2.ID, auditorRun.ID, now)
	findingA.Severity = domain.SeverityP0
	findingA.Category = domain.AuditIntentDeviation
	findingA.DedupeKey = domain.FindingDedupeKey(d2.ID, domain.AuditIntentDeviation, findingA.EvidenceHash)
	findingA.State = domain.FindingDismissed
	findingA.DecisionBy = &domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
	findingA.DismissalSource = domain.DismissalHumanVerbatim
	findingA.SourceMsgID = "msg-42"
	findingA.Quote = "Keep the extra helper"
	findingA.DecidedAt = &later

	// Blind samples across two weeks.
	sampleB := domain.BlindSample{
		ID: "bs-b", WeekKey: "2025-W06", DossierID: d1.ID, State: domain.BlindSampleOpen,
		EvidenceRefs: []string{}, SelectedAt: now,
	}
	sampleA := domain.BlindSample{
		ID: "bs-a", WeekKey: "2025-W05", DossierID: d2.ID, State: domain.BlindSampleMissedDrift,
		MissedCategory: ptr(domain.AuditMisprioritization), Notes: "Missed scope jump",
		EvidenceRefs: []string{"ev-99"}, Reviewer: &testActor, SelectedAt: now, ReviewedAt: &later,
	}

	// Human-curated eval cases.
	evalB := domain.EvalCase{
		ID: "ec-b", DossierID: d1.ID, Source: domain.EvalSourceCorrection, Category: domain.EvalCategoryIntentDeviation,
		ExpectedFinding: true, EvidenceRefs: []string{"ev-1"}, Description: "Worker drifted from KR",
		PatternTags: []string{"go", "scope"}, RecordedAt: now, CuratedBy: testActor, CreatedAt: now,
	}
	evalA := domain.EvalCase{
		ID: "ec-a", DossierID: d2.ID, Source: domain.EvalSourceEscapedDefect, Category: domain.EvalCategoryExecutionDefect,
		ExpectedFinding: false, EvidenceRefs: []string{}, Description: "Escaped nil pointer",
		PatternTags: []string{}, RecordedAt: later, CuratedBy: testActor, CreatedAt: later,
	}

	// Dual-track genome versions.
	routerV1 := domain.GenomeVersion{
		Track: domain.TrackRouterState, Version: 1, Label: "router-v1", SHA256: testHash("1"),
		CreatedBy: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel},
		Layer:     ptr(domain.LayerRouting), Active: true, DiffJSON: `{}`, PayloadJSON: `{"exploration_share":0.05}`,
		CreatedAt: now,
	}
	policyV1 := domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 1, Label: "policy-v1", SHA256: testHash("2"),
		CreatedBy: testActor, Layer: ptr(domain.LayerPolicy), Active: true,
		DiffJSON: `{}`, PayloadJSON: `{"global_rules":[]}`, CreatedAt: now,
	}

	// Proposal with all optional reports and non-UTC timestamps inside JSON.
	proposerRun := domain.Run{
		ID: "run-proposer-1", Role: domain.RunProposer, Runtime: "claude", NodeID: node.ID,
		LeaseEpoch: 1, RouterStateVer: "router-v1", PolicyPackVer: "policy-v1",
		IntentRev: 0, ReservedCost: 0.1, QueuedAt: now, TriggerKind: "signal_cluster",
	}.Classified()
	propA := makeProposal("prop-a", d1.ID, now)
	propA.ProposerRunID = &proposerRun.ID
	propA.ReplaceRuleID = ptr(domain.ID("rule-old"))
	propA.DeletesRuleID = ptr(domain.ID("rule-stale"))
	propA.PromotedGenomeVer = ptr(int64(2))
	propA.Diff.AddAntiPatterns[0].AddedAt = unrounded
	propA.Diff.AddAntiPatterns[0].LastMatchedAt = &unrounded
	propA.Diff.AddVerifierScripts = []domain.VerifierScript{{ID: "vs-1", Name: "vet", Tags: []string{"go"}, Spec: "go vet ./...", AddedAt: unrounded}}
	propA.Diff.AddGlobalRules = []domain.GlobalRule{{ID: "gr-1", Text: "No panics", AddedAt: unrounded, LastMatchedAt: &unrounded}}
	propA.Diff.UpsertLenses = []domain.Lens{{ID: "lens-1", Name: "scope", Kind: "audit", Category: domain.AuditOverBuilding, Prompt: "check scope", Active: true, ValidatedAt: &unrounded}}
	propA.Diff.RouterOverrides = &domain.RouterStatePayload{
		ExplorationShare: 0.05,
		Arms:             []domain.RouterArmState{{Runtime: "codex", Model: "m1", Bucket: "M:feature", Alpha: 2, Beta: 1, Runs: 3, Weight: 1, LastUpdatedAt: unrounded}},
	}
	propA.ReplayReport = &domain.ReplayReport{
		TotalCases: 2, BaselineBlocked: 0, CandidateBlocked: 1, FalsePositives: 0,
		NamedCasesImproved: []domain.ID{d1.ID}, NamedCasesRegress: []domain.ID{},
		Passed: true, Summary: "1 improved, 0 regressed", EvaluatedAt: unrounded,
	}
	propA.ShadowReport = &domain.ShadowReport{
		PairedCount: 1, BaselineFirstPass: 0, CandidateFirstPass: 1,
		BaselineMeanCost:  domain.Reading[float64]{Value: ptr(0.5), Freshness: &unrounded, Basis: ptr(domain.BasisMeasured)},
		CandidateMeanCost: domain.Reading[float64]{Unavailable: "missing_cost", Freshness: &unrounded},
		Passed:            true, Summary: "shadow pass", EvaluatedAt: unrounded,
	}
	propA.State = domain.ProposalAwaitingApproval
	propA.DecisionReason = "Passed replay and shadow"

	propB := makeProposal("prop-b", d2.ID, now)
	propB.LadderRung = domain.LadderProbe
	propB.SkipJustification = ""
	propB.Diff = domain.PolicyDiff{}

	// Paired shadow run referencing propA and workerRun.
	shadowRun := domain.Run{
		ID: "run-shadow-1", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex",
		NodeID: node.ID, LeaseEpoch: 1, PoolID: pool.ID, RouterStateVer: "router-v1",
		PolicyPackVer: "policy-v2", IntentRev: 1, ReservedCost: 0.3, QueuedAt: now,
		ShadowProposalID: &propA.ID, ShadowOfRunID: &workerRun.ID, TriggerKind: "shadow",
	}.Classified()

	// Shadow observations (measured vs nil costs).
	shadowObsA := domain.ShadowObservation{
		ID: "so-a", ProposalID: propA.ID, DossierID: d1.ID, BaselineRunID: workerRun.ID, ShadowRunID: shadowRun.ID,
		BaselineFirstPass: false, ShadowFirstPass: true, BaselineCost: ptr(0.42), ShadowCost: ptr(0.31),
		BaselineBlockingP0P1: 2, ShadowBlockingP0P1: 0, RecordedAt: now,
	}
	shadowObsB := domain.ShadowObservation{
		ID: "so-b", ProposalID: propB.ID, DossierID: d2.ID, BaselineRunID: auditorRun.ID, ShadowRunID: shadowRun.ID,
		BaselineFirstPass: true, ShadowFirstPass: true, RecordedAt: later,
	}

	// Audit event carrying Phase 2 EventDetail fields.
	sampleDetailEv := event(ids.NewID(), domain.EventBlindSampleReviewed, domain.EntityBlindSample, sampleA.ID)
	sampleDetailEv.DossierID = &d2.ID
	sampleDetailEv.Detail.AuditCategory = domain.AuditMisprioritization
	sampleDetailEv.Detail.BlindSampleID = &sampleA.ID

	propAEv := event(ids.NewID(), domain.EventProposalCreated, domain.EntityProposal, propA.ID)
	propBEv := event(ids.NewID(), domain.EventProposalCreated, domain.EntityProposal, propB.ID)
	findingAEv := event(ids.NewID(), domain.EventFindingOpened, domain.EntityFinding, findingA.ID)
	evalAEv := event(ids.NewID(), domain.EventEvalCaseRecorded, domain.EntityEvalCase, evalA.ID)
	routerEv := event(ids.NewID(), domain.EventRouterUpdated, domain.EntityGenome, domain.ID(routerV1.Label))
	shadowAEv := event(ids.NewID(), domain.EventShadowRecorded, domain.EntityShadow, shadowObsA.ID)

	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertDossier(ctx, d3, dossierEvent("ev-d3", domain.EventDossierCreated, d3)))
		for _, al := range detectorAlerts {
			must(t, tx.InsertAlert(ctx, al, event(ids.NewID(), domain.EventDetectorAlert, domain.EntityAlert, al.ID)))
		}
		must(t, tx.InsertAuditFinding(ctx, findingB, event(ids.NewID(), domain.EventFindingOpened, domain.EntityFinding, findingB.ID)))
		must(t, tx.InsertAuditFinding(ctx, findingA, findingAEv))
		must(t, tx.InsertBlindSample(ctx, sampleB, event(ids.NewID(), domain.EventBlindSampleSelected, domain.EntityBlindSample, sampleB.ID)))
		must(t, tx.InsertBlindSample(ctx, sampleA, sampleDetailEv))
		must(t, tx.InsertEvalCase(ctx, evalB, event(ids.NewID(), domain.EventEvalCaseRecorded, domain.EntityEvalCase, evalB.ID)))
		must(t, tx.InsertEvalCase(ctx, evalA, evalAEv))
		must(t, tx.InsertGenomeVersion(ctx, routerV1, routerEv))
		must(t, tx.InsertGenomeVersion(ctx, policyV1, event(ids.NewID(), domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(policyV1.Label))))
		must(t, tx.InsertRun(ctx, proposerRun, event(ids.NewID(), domain.EventRunStarted, domain.EntityRun, proposerRun.ID)))
		must(t, tx.InsertProposal(ctx, propB, propBEv))
		must(t, tx.InsertProposal(ctx, propA, propAEv))
		must(t, tx.InsertRun(ctx, shadowRun, event(ids.NewID(), domain.EventRunStarted, domain.EntityRun, shadowRun.ID)))
		must(t, tx.InsertShadowObservation(ctx, shadowObsB, event(ids.NewID(), domain.EventShadowRecorded, domain.EntityShadow, shadowObsB.ID)))
		return tx.InsertShadowObservation(ctx, shadowObsA, shadowAEv)
	}))

	// Normalize expected timestamps on propA.
	propAWant := propA
	propAWant.Diff = normalizePolicyDiff(propA.Diff)
	propAWant.ReplayReport = normalizeReplayReport(propA.ReplayReport)
	propAWant.ShadowReport = normalizeShadowReport(propA.ShadowReport)

	// Exact replays must be idempotent and add zero audit/outbox rows.
	beforeReplay := readEvents(t, db)
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertAuditFinding(ctx, findingA, findingAEv))
		must(t, tx.InsertBlindSample(ctx, sampleA, sampleDetailEv))
		must(t, tx.InsertEvalCase(ctx, evalA, evalAEv))
		must(t, tx.InsertGenomeVersion(ctx, routerV1, routerEv))
		must(t, tx.InsertProposal(ctx, propA, propAEv))
		must(t, tx.InsertProposal(ctx, propB, propBEv))
		return tx.InsertShadowObservation(ctx, shadowObsA, shadowAEv)
	}))
	equal(t, len(readEvents(t, db)), len(beforeReplay))

	// UpdateDossier updates task_type and clears tags back to nil.
	d3Next := d3
	d3Next.Rev++
	d3Next.TaskType = "bugfix"
	d3Next.Tags = nil
	d3Next.LastEventAt = later
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateDossier(ctx, d3.Rev, d3Next, dossierEvent("ev-d3-upd", domain.EventDossierSteered, d3Next))
	}))

	verify := func(t *testing.T, r Reader) {
		t.Helper()
		gotD3, err := r.Dossier(ctx, d3.ID)
		must(t, err)
		equal(t, gotD3, d3Next)
		gotD1, err := r.Dossier(ctx, d1.ID)
		must(t, err)
		equal(t, gotD1.TaskType, "")
		equal(t, gotD1.Tags == nil, true)

		gotShadowRun, err := r.Run(ctx, shadowRun.ID)
		must(t, err)
		equal(t, gotShadowRun, shadowRun)
		gotAuditorRun, err := r.Run(ctx, auditorRun.ID)
		must(t, err)
		equal(t, gotAuditorRun, auditorRun)

		for _, al := range detectorAlerts {
			gotAl, err := r.Alert(ctx, al.ID)
			must(t, err)
			equal(t, gotAl, al)
		}

		gotFinding, err := r.AuditFinding(ctx, findingA.ID)
		must(t, err)
		equal(t, gotFinding, findingA)
		allFindings, err := r.AuditFindings(ctx, nil)
		must(t, err)
		equal(t, allFindings, []domain.AuditFinding{findingA, findingB})
		d1Findings, err := r.AuditFindings(ctx, &d1.ID)
		must(t, err)
		equal(t, d1Findings, []domain.AuditFinding{findingB})

		gotSample, err := r.BlindSample(ctx, sampleA.ID)
		must(t, err)
		equal(t, gotSample, sampleA)
		allSamples, err := r.BlindSamples(ctx, "")
		must(t, err)
		equal(t, allSamples, []domain.BlindSample{sampleA, sampleB})
		w06Samples, err := r.BlindSamples(ctx, "2025-W06")
		must(t, err)
		equal(t, w06Samples, []domain.BlindSample{sampleB})

		gotEval, err := r.EvalCase(ctx, evalA.ID)
		must(t, err)
		equal(t, gotEval, evalA)
		allEvals, err := r.EvalCases(ctx)
		must(t, err)
		equal(t, allEvals, []domain.EvalCase{evalA, evalB})

		gotRouter, err := r.GenomeVersion(ctx, domain.TrackRouterState, 1)
		must(t, err)
		equal(t, gotRouter, routerV1)
		activePolicy, err := r.ActiveGenome(ctx, domain.TrackPolicyPack)
		must(t, err)
		equal(t, activePolicy, policyV1)
		allGenomes, err := r.GenomeVersions(ctx, "")
		must(t, err)
		equal(t, allGenomes, []domain.GenomeVersion{policyV1, routerV1})
		policyGenomes, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
		must(t, err)
		equal(t, policyGenomes, []domain.GenomeVersion{policyV1})

		gotProp, err := r.Proposal(ctx, propA.ID)
		must(t, err)
		equal(t, gotProp, propAWant)
		allProps, err := r.Proposals(ctx, nil)
		must(t, err)
		equal(t, allProps, []domain.Proposal{propAWant, propB})
		awaitingState := domain.ProposalAwaitingApproval
		awaitingProps, err := r.Proposals(ctx, &awaitingState)
		must(t, err)
		equal(t, awaitingProps, []domain.Proposal{propAWant})

		obsA, err := r.ShadowObservations(ctx, propA.ID)
		must(t, err)
		equal(t, obsA, []domain.ShadowObservation{shadowObsA})

		auditRows, err := r.Audit(ctx, AuditFilter{Kinds: []domain.EventKind{domain.EventBlindSampleReviewed}})
		must(t, err)
		equal(t, len(auditRows), 1)
		equal(t, auditRows[0].Detail.AuditCategory, domain.AuditMisprioritization)
		equal(t, auditRows[0].Detail.BlindSampleID, &sampleA.ID)
	}

	must(t, db.View(ctx, func(r Reader) error { verify(t, r); return nil }))
	must(t, db.Close())

	reopened := open()
	must(t, reopened.View(ctx, func(r Reader) error { verify(t, r); return nil }))
}

func TestAuditFindingLifecycleDedupeAndConstraints(t *testing.T) {
	onBothStores(t, testAuditFindingLifecycleDedupeAndConstraints)
}

func testAuditFindingLifecycleDedupeAndConstraints(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	ids := &seqIDs{prefix: "ev-af"}
	db := open()
	now := testTime
	later := now.Add(time.Hour)
	d1, _, _, _, _, auditorRun := seedAuditEvolution(t, db, now)

	f1 := makeFinding("f-1", d1.ID, auditorRun.ID, now)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertAuditFinding(ctx, f1, event(ids.NewID(), domain.EventFindingOpened, domain.EntityFinding, f1.ID))
	}))

	// Duplicate active dedupe_key with a different ID must fail with ErrConflict.
	dup := f1
	dup.ID = "f-dup"
	err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertAuditFinding(ctx, dup, event(ids.NewID(), domain.EventFindingOpened, domain.EntityFinding, dup.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate active dedupe_key = %v, want ErrConflict", err)
	}

	// open -> acknowledged -> dismissed (L3 provisional).
	ack := f1
	ack.State = domain.FindingAcknowledged
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAuditFinding(ctx, domain.FindingOpen, ack, event(ids.NewID(), domain.EventFindingAcknowledged, domain.EntityFinding, ack.ID))
	}))

	// Stale expected state fails with ErrConflict.
	err = db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAuditFinding(ctx, domain.FindingOpen, ack, event(ids.NewID(), domain.EventFindingAcknowledged, domain.EntityFinding, ack.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale finding state = %v, want ErrConflict", err)
	}

	dismissed := ack
	dismissed.State = domain.FindingDismissed
	dismissed.DecisionBy = &domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
	dismissed.DismissalSource = domain.DismissalL3Provisional
	dismissed.DecidedAt = &later
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAuditFinding(ctx, domain.FindingAcknowledged, dismissed, event(ids.NewID(), domain.EventFindingDismissed, domain.EntityFinding, dismissed.ID))
	}))

	// Once dismissed, a new finding with the same dedupe_key is allowed.
	f2 := makeFinding("f-2", d1.ID, auditorRun.ID, later)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertAuditFinding(ctx, f2, event(ids.NewID(), domain.EventFindingOpened, domain.EntityFinding, f2.ID))
	}))

	// Table-driven SQL constraint rejections.
	badCases := []struct {
		name   string
		mutate func(*domain.AuditFinding)
	}{
		{"empty evidence_refs", func(f *domain.AuditFinding) { f.EvidenceRefs = nil }},
		{"blank recommended_action", func(f *domain.AuditFinding) { f.RecommendedAction = "   " }},
		{"invalid evidence_hash", func(f *domain.AuditFinding) { f.EvidenceHash = "not-a-sha256" }},
		{"open with decided_at", func(f *domain.AuditFinding) { f.DecidedAt = &later }},
		{"acted without decided_at", func(f *domain.AuditFinding) { f.State = domain.FindingActed; f.DecidedAt = nil }},
		{"dismissal_source when acted", func(f *domain.AuditFinding) {
			f.State = domain.FindingActed
			f.DecidedAt = &later
			f.DismissalSource = domain.DismissalL3Provisional
		}},
		{"l3 human_verbatim without quote", func(f *domain.AuditFinding) {
			f.State = domain.FindingDismissed
			f.DecidedAt = &later
			f.DecisionBy = &domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}
			f.DismissalSource = domain.DismissalHumanVerbatim
			f.SourceMsgID = "msg-1"
		}},
		{"partial decision_by principal", func(f *domain.AuditFinding) {
			f.State = domain.FindingActed
			f.DecidedAt = &later
			f.DecisionBy = &domain.Principal{ID: "", Kind: domain.PrincipalHuman}
		}},
		{"missing auditor run FK", func(f *domain.AuditFinding) { f.AuditorRunID = "run-missing" }},
	}
	for i, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			f := makeFinding(domain.ID("f-bad-"+string(rune('a'+i))), d1.ID, auditorRun.ID, later.Add(time.Minute))
			f.DedupeKey = "unique-" + string(f.ID)
			tc.mutate(&f)
			err := db.Update(ctx, func(tx Tx) error {
				return tx.InsertAuditFinding(ctx, f, event(ids.NewID(), domain.EventFindingOpened, domain.EntityFinding, f.ID))
			})
			if err == nil {
				t.Fatalf("invalid finding (%s) was accepted", tc.name)
			}
		})
	}
}

func TestBlindSamplesAndEvalCasesConstraints(t *testing.T) {
	onBothStores(t, testBlindSamplesAndEvalCasesConstraints)
}

func testBlindSamplesAndEvalCasesConstraints(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	ids := &seqIDs{prefix: "ev-be"}
	db := open()
	now := testTime
	later := now.Add(time.Hour)
	d1, d2, _, _, _, _ := seedAuditEvolution(t, db, now)

	bs := domain.BlindSample{
		ID: "bs-1", WeekKey: "2025-W06", DossierID: d1.ID, State: domain.BlindSampleOpen,
		EvidenceRefs: []string{}, SelectedAt: now,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertBlindSample(ctx, bs, event(ids.NewID(), domain.EventBlindSampleSelected, domain.EntityBlindSample, bs.ID))
	}))

	// Duplicate (week_key, dossier_id) fails with ErrConflict.
	dupBS := bs
	dupBS.ID = "bs-dup"
	err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertBlindSample(ctx, dupBS, event(ids.NewID(), domain.EventBlindSampleSelected, domain.EntityBlindSample, dupBS.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate (week_key, dossier_id) = %v, want ErrConflict", err)
	}

	// Valid transition open -> reviewed_clean, then stale CAS fails.
	clean := bs
	clean.State = domain.BlindSampleReviewedClean
	clean.Reviewer = &testActor
	clean.ReviewedAt = &later
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateBlindSample(ctx, domain.BlindSampleOpen, clean, event(ids.NewID(), domain.EventBlindSampleReviewed, domain.EntityBlindSample, clean.ID))
	}))
	err = db.Update(ctx, func(tx Tx) error {
		return tx.UpdateBlindSample(ctx, domain.BlindSampleOpen, clean, event(ids.NewID(), domain.EventBlindSampleReviewed, domain.EntityBlindSample, clean.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale blind sample state = %v, want ErrConflict", err)
	}

	// Table-driven blind sample constraint rejections.
	badSamples := []struct {
		name string
		bs   domain.BlindSample
	}{
		{"missed_drift without category", domain.BlindSample{ID: "bs-bad-1", WeekKey: "2025-W07", DossierID: d2.ID, State: domain.BlindSampleMissedDrift, SelectedAt: now, ReviewedAt: &later}},
		{"reviewed_clean with category", domain.BlindSample{ID: "bs-bad-2", WeekKey: "2025-W07", DossierID: d2.ID, State: domain.BlindSampleReviewedClean, MissedCategory: ptr(domain.AuditOverBuilding), SelectedAt: now, ReviewedAt: &later}},
		{"open with reviewed_at", domain.BlindSample{ID: "bs-bad-3", WeekKey: "2025-W07", DossierID: d2.ID, State: domain.BlindSampleOpen, SelectedAt: now, ReviewedAt: &later}},
		{"reviewed_at before selected_at", domain.BlindSample{ID: "bs-bad-4", WeekKey: "2025-W07", DossierID: d2.ID, State: domain.BlindSampleReviewedClean, SelectedAt: later, ReviewedAt: &now}},
		{"invalid reviewer_kind l3", domain.BlindSample{ID: "bs-bad-5", WeekKey: "2025-W07", DossierID: d2.ID, State: domain.BlindSampleReviewedClean, Reviewer: &domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}, SelectedAt: now, ReviewedAt: &later}},
	}
	for _, tc := range badSamples {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.InsertBlindSample(ctx, tc.bs, event(ids.NewID(), domain.EventBlindSampleSelected, domain.EntityBlindSample, tc.bs.ID))
			})
			if err == nil {
				t.Fatalf("invalid blind sample (%s) was accepted", tc.name)
			}
		})
	}

	// EvalCase enforces human-only forbidden zone in SQL (SPEC §6.10).
	for _, kind := range []domain.PrincipalKind{domain.PrincipalKernel, domain.PrincipalL3, domain.PrincipalRun, domain.PrincipalNode} {
		t.Run("eval_case_non_human_"+string(kind), func(t *testing.T) {
			ec := domain.EvalCase{
				ID: domain.ID("ec-bad-" + string(kind)), DossierID: d1.ID, Source: domain.EvalSourceCorrection,
				Category: domain.EvalCategoryOverBuilding, ExpectedFinding: true, Description: "Automated edit",
				RecordedAt: now, CuratedBy: domain.Principal{ID: "actor-1", Kind: kind}, CreatedAt: now,
			}
			err := db.Update(ctx, func(tx Tx) error {
				return tx.InsertEvalCase(ctx, ec, event(ids.NewID(), domain.EventEvalCaseRecorded, domain.EntityEvalCase, ec.ID))
			})
			if err == nil {
				t.Fatalf("non-human eval case (%s) was accepted", kind)
			}
		})
	}
}

func TestGenomeVersionsSingleActiveAndConcurrency(t *testing.T) {
	onBothStores(t, testGenomeVersionsSingleActiveAndConcurrency)
}

func testGenomeVersionsSingleActiveAndConcurrency(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	ids := &seqIDs{prefix: "ev-gv"}
	db := open()
	other := open()
	now := testTime

	gv := func(track domain.GenomeTrack, ver int64, label, hashCh string, active bool) domain.GenomeVersion {
		return domain.GenomeVersion{
			Track: track, Version: ver, Label: label, SHA256: testHash(hashCh),
			CreatedBy: testActor, Active: active, DiffJSON: `{}`, PayloadJSON: `{"ver":` + string(rune('0'+ver)) + `}`,
			CreatedAt: now.Add(time.Duration(ver) * time.Minute),
		}
	}

	routerV1 := gv(domain.TrackRouterState, 1, "router-v1", "1", true)
	policyV1 := gv(domain.TrackPolicyPack, 1, "policy-v1", "2", true)
	policyV2 := gv(domain.TrackPolicyPack, 2, "policy-v2", "3", true)
	policyV2.ParentVer = ptr(int64(1))
	policyV3Inactive := gv(domain.TrackPolicyPack, 3, "policy-v3-shadow", "4", false)
	policyV3Inactive.ParentVer = ptr(int64(2))

	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertGenomeVersion(ctx, routerV1, event(ids.NewID(), domain.EventRouterUpdated, domain.EntityGenome, domain.ID(routerV1.Label))))
		return tx.InsertGenomeVersion(ctx, policyV1, event(ids.NewID(), domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(policyV1.Label)))
	}))

	// Inserting policy-v2 active deactivates policy-v1 without touching router-v1.
	p2Ev := event(ids.NewID(), domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(policyV2.Label))
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertGenomeVersion(ctx, policyV2, p2Ev)
	}))
	// Inserting an inactive version leaves policy-v2 active.
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertGenomeVersion(ctx, policyV3Inactive, event(ids.NewID(), domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(policyV3Inactive.Label)))
	}))

	// Exact replay of currently active policy-v2 is idempotent.
	eventsBefore := len(readEvents(t, db))
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertGenomeVersion(ctx, policyV2, p2Ev)
	}))
	equal(t, len(readEvents(t, db)), eventsBefore)

	// Replaying deactivated policy-v1 with active=true conflicts and leaves policy-v2 active.
	err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertGenomeVersion(ctx, policyV1, event(ids.NewID(), domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(policyV1.Label)))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("replay of deactivated v1 = %v, want ErrConflict", err)
	}

	// Duplicate label on a new active version fails with ErrConflict and rolls back deactivation of policy-v2.
	dupLabel := gv(domain.TrackPolicyPack, 4, "policy-v2", "5", true)
	err = db.Update(ctx, func(tx Tx) error {
		return tx.InsertGenomeVersion(ctx, dupLabel, event(ids.NewID(), domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(dupLabel.Label)))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate genome label = %v, want ErrConflict", err)
	}

	// Injected outbox failure rolls back deactivation so policy-v2 remains active.
	repair := failWrite(t, db, "outbox", "ev-gv-fail")
	rollbackCandidate := gv(domain.TrackPolicyPack, 4, "policy-v4-rollback", "6", true)
	err = db.Update(ctx, func(tx Tx) error {
		if err := tx.InsertGenomeVersion(ctx, rollbackCandidate, event("ev-gv-fail", domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(rollbackCandidate.Label))); err == nil {
			t.Fatal("genome insert succeeded despite outbox failure")
		}
		return nil // A failed mutation poisons the transaction even if the callback ignores it.
	})
	if err == nil {
		t.Fatal("genome insert committed after outbox trigger failure")
	}
	repair()
	equal(t, len(readEvents(t, db)), eventsBefore)

	must(t, db.View(ctx, func(r Reader) error {
		activePolicy, err := r.ActiveGenome(ctx, domain.TrackPolicyPack)
		must(t, err)
		equal(t, activePolicy, policyV2)
		activeRouter, err := r.ActiveGenome(ctx, domain.TrackRouterState)
		must(t, err)
		equal(t, activeRouter, routerV1)
		v1Stored, err := r.GenomeVersion(ctx, domain.TrackPolicyPack, 1)
		must(t, err)
		equal(t, v1Stored.Active, false)
		return nil
	}))

	// Concurrent race for policy-v4 across two handles: exactly 1 winner and 1 ErrConflict.
	assertOneCASWinner(t, ctx, db, other, func(i int, tx Tx) error {
		v := gv(domain.TrackPolicyPack, 4, []string{"policy-v4-a", "policy-v4-b"}[i], []string{"a", "b"}[i], true)
		return tx.InsertGenomeVersion(ctx, v, event(domain.ID([]string{"ev-race-a", "ev-race-b"}[i]), domain.EventPolicyPromoted, domain.EntityGenome, domain.ID(v.Label)))
	})
	activeAfterRace := readValue(t, db, func(r Reader) (domain.GenomeVersion, error) {
		return r.ActiveGenome(ctx, domain.TrackPolicyPack)
	})
	equal(t, activeAfterRace.Version, int64(4))
	equal(t, activeAfterRace.Active, true)
}

func TestProposalsAndShadows(t *testing.T) { onBothStores(t, testProposalsAndShadows) }

func testProposalsAndShadows(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	ids := &seqIDs{prefix: "ev-pe"}
	db := open()
	now := testTime
	later := now.Add(time.Hour)
	d1, _, _, _, workerRun, auditorRun := seedAuditEvolution(t, db, now)

	// Ladder rung > 1 without skip_justification is rejected by SQL CHECK.
	badProp := makeProposal("prop-bad-rung", d1.ID, now)
	badProp.LadderRung = domain.LadderGlobalRule
	badProp.SkipJustification = "   "
	if err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertProposal(ctx, badProp, event(ids.NewID(), domain.EventProposalCreated, domain.EntityProposal, badProp.ID))
	}); err == nil {
		t.Fatal("rung 4 proposal without skip_justification was accepted")
	}

	// Proposal CAS lifecycle: draft -> awaiting_approval -> awaiting_approval (report update).
	p1 := makeProposal("prop-1", d1.ID, now)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertProposal(ctx, p1, event(ids.NewID(), domain.EventProposalCreated, domain.EntityProposal, p1.ID))
	}))
	p1Await := p1
	p1Await.State = domain.ProposalAwaitingApproval
	p1Await.UpdatedAt = later
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateProposal(ctx, domain.ProposalDraft, p1Await, event(ids.NewID(), domain.EventProposalStageChanged, domain.EntityProposal, p1Await.ID))
	}))
	// Same-state report update succeeds.
	p1Await2 := p1Await
	p1Await2.ShadowReport = &domain.ShadowReport{
		PairedCount: 1, BaselineFirstPass: 0, CandidateFirstPass: 1,
		BaselineMeanCost: domain.Measured(0.5, later), CandidateMeanCost: domain.Measured(0.4, later),
		Passed: true, Summary: "pair 1", EvaluatedAt: later,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateProposal(ctx, domain.ProposalAwaitingApproval, p1Await2, event(ids.NewID(), domain.EventProposalStageChanged, domain.EntityProposal, p1Await2.ID))
	}))
	// Stale expected state fails with ErrConflict.
	if err := db.Update(ctx, func(tx Tx) error {
		return tx.UpdateProposal(ctx, domain.ProposalDraft, p1Await2, event(ids.NewID(), domain.EventProposalStageChanged, domain.EntityProposal, p1Await2.ID))
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale proposal CAS = %v, want ErrConflict", err)
	}

	// Shadow observations: unique (proposal_id, dossier_id, baseline_run_id) rejects duplicate with different ID.
	so1 := domain.ShadowObservation{
		ID: "so-1", ProposalID: p1.ID, DossierID: d1.ID, BaselineRunID: workerRun.ID, ShadowRunID: auditorRun.ID,
		BaselineFirstPass: false, ShadowFirstPass: true, BaselineCost: ptr(0.5), ShadowCost: ptr(0.4),
		RecordedAt: later,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertShadowObservation(ctx, so1, event(ids.NewID(), domain.EventShadowRecorded, domain.EntityShadow, so1.ID))
	}))
	soDup := so1
	soDup.ID = "so-dup"
	if err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertShadowObservation(ctx, soDup, event(ids.NewID(), domain.EventShadowRecorded, domain.EntityShadow, soDup.ID))
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate shadow observation tuple = %v, want ErrConflict", err)
	}

	// The review of a rule and the batch suite have no item.
	for _, run := range []domain.Run{
		{ID: "run-rule", Role: domain.RunReviewer, TriggerKind: domain.RuleReviewKind("rule-1"), QueuedAt: now},
		{ID: "run-suite", Role: domain.RunVerifier, TriggerKind: "batch_suite", QueuedAt: now},
	} {
		must(t, db.Update(ctx, func(tx Tx) error {
			return tx.InsertRun(ctx, run, event(ids.NewID(), domain.EventRunQueued, domain.EntityRun, run.ID))
		}))
	}
}
