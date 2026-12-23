package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestRecordRoundTrips(t *testing.T) {
	testLedgerDialects(t, testRecordRoundTrips)
}

func testRecordRoundTrips(t *testing.T, open func() TeamDatabase) {
	ctx := t.Context()
	db := open()
	earlier := testTime.Add(-time.Hour)
	later := testTime.Add(time.Hour)
	unrounded := testTime.In(time.FixedZone("non-UTC fixture", -7*60*60)).Add(789 * time.Nanosecond)
	human := testActor.ID
	d := makeDossier("d-a")
	d.KRID = "kr-a"
	d.ComplexityTier = ptr(domain.ComplexityM)
	d.DependsOn = []domain.ID{"missing-z", "missing-a"}
	d.MergeAfter = []domain.ID{"missing-z"}
	set := domain.Setting{By: testActor, At: testTime, Reason: "shared files", Pin: true}
	d.Order, d.First = &set, &set
	limit := domain.RunLimit{Scope: "kr-a", Max: 2, Setting: set}
	d.Intent.Acceptance = []domain.Check{
		{ID: "check-b", Kind: domain.CheckProbe, Spec: "probe example", Required: true},
		{ID: "check-a", Kind: domain.CheckHuman, Spec: "review example"},
	}
	d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-b", PathsHint: []string{"src", "docs"}}}
	d.Budget = domain.Budget{TokensCap: ptr(int64(0)), CostCap: ptr(0.0), WallCap: ptr(time.Second + 11*time.Nanosecond)}
	d.WaitingOn = domain.WaitDeps
	d.Approach = "Example approach"
	d.Priority = ptr(0)
	d.ReworkCount = 1
	d.Attempts = []domain.Attempt{{
		AttemptNo: 1, IntentRev: 1, Approach: "Earlier approach", RunIDs: []domain.ID{"run-b"},
		ArtifactHashes: []domain.Hash{domain.Hash(strings.Repeat("b", 64))}, Verification: domain.Verification{
			Result: domain.VerificationFail, EvidenceRefs: []string{"example-evidence"},
		}, FailureClass: ptr(domain.FailureVerificationDefect), CountsAgainstBudget: true, DecidedBy: testActor,
	}}
	z := makeDossier("d-z")
	z.KRID = d.KRID
	o := domain.Objective{ID: "o-a", Title: "Example objective", Priority: 9, CreatedBy: testActor, CreatedAt: testTime}
	kr := domain.KeyResult{ID: d.KRID, ObjectiveID: o.ID, Title: "Example result", Paused: true, CreatedBy: testActor, CreatedAt: testTime}

	run := domain.Run{ID: "run-a", DossierID: &d.ID, Role: domain.RunWorker, Runtime: "local", Model: ptr("example-model"),
		ModelTier: ptr("example-tier"), NodeID: "local-node", LeaseEpoch: 2, RouterStateVer: "router-v1",
		PolicyPackVer: d.PolicyPackVer, IntentRev: 1, ReservedCost: 0.5, StartedAt: testTime, Provenance: ptr(domain.RunFromScheduled)}
	systemRun := domain.Run{ID: "run-b", Role: domain.RunAuditor, Runtime: "local", NodeID: "local-node", LeaseEpoch: 1,
		ReservedCost: 0, StartedAt: earlier, EndedAt: &later, Outcome: ptr(domain.RunSucceeded), Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured)}

	oid := strings.Repeat("c", 40)
	hash := domain.Hash(strings.Repeat("b", 64))
	artifact := domain.Artifact{SHA256: hash, Type: domain.ArtifactCommit, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(hash), Size: 41, RetentionClass: "delivery", SecretScan: domain.ScanRedacted}
	repo := domain.Repository{ID: "repo-b", Root: "/example/repository", Rev: 1, Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=example.invalid/alice"}}, RegisteredAt: earlier,
		RefTips: []domain.GitTip{}, Bindings: []domain.RefBinding{}}
	obs := domain.Observation{ID: "obs-b", RepoID: repo.ID, Ref: "refs/heads/example", GitOID: oid, ArtifactSHA256: artifact.SHA256, ObservedAt: testTime}
	unclaimed := domain.UnclaimedWork{ID: "unclaimed-b", ObservationID: obs.ID, State: domain.UnclaimedOpen, ExpiresAt: later}
	link := domain.ArtifactLink{ID: "link-b", ArtifactSHA256: artifact.SHA256, DossierID: d.ID,
		IntentRev: d.Intent.Rev, ObservationID: &obs.ID, LinkedAt: testTime}
	runLink := domain.ArtifactLink{ID: "link-a", ArtifactSHA256: artifact.SHA256, DossierID: d.ID,
		IntentRev: d.Intent.Rev, RunID: &run.ID, LinkedAt: testTime}
	probe := domain.ProbeResult{ID: "probe-b", DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: artifact.SHA256,
		CheckID: "check-b", RunID: run.ID, EvidenceSHA256: artifact.SHA256, Result: domain.VerificationPass, RecordedAt: testTime}
	verdict := domain.Verdict{ID: "verdict-b", ArtifactSHA256: artifact.SHA256, DossierID: d.ID, IntentRev: d.Intent.Rev,
		Decision: domain.DecisionModify, Severity: ptr(domain.SeverityP2), Reason: "Improve the example", ProductionScenario: "Example failure",
		Provenance: domain.VerdictHumanRelayed, Principal: domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3},
		OnBehalfOf: &human, SourceMsgID: "source-1", Quote: "Improve the example", SpotChecked: true,
		DeniedAt: &later, Unsolicited: true, IdempotencyKey: "verdict-key", CreatedAt: testTime}
	ask := domain.Ask{ID: "ask-b", Kind: domain.AskFieldAcceptance, Addressee: human,
		DossierIDs: []domain.ID{z.ID, d.ID}, RootCauseKey: "check:example", Question: "Choose an option",
		Options: []string{"ship", "revise"}, Deadline: later, TimeoutDefault: domain.TimeoutKeepWaiting,
		Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: testTime}
	info := domain.Steer{ID: "steer-b", DossierID: d.ID, Author: testActor, Kind: domain.SteerAppendOnly,
		Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: ptr("A note")}, Overrides: []domain.ID{},
		Disposition: domain.SteerApplied, CreatedAt: testTime}
	challenge := domain.Steer{ID: "steer-a", DossierID: d.ID, Author: verdict.Principal, OnBehalfOf: &human,
		SourceMsgID: "source-2", Kind: domain.SteerStateMutating, Scope: domain.SteerPark, BaseRev: ptr(domain.Revision(1)),
		Overrides: []domain.ID{info.ID}, Payload: domain.SteerPayload{
			Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "Try later", ReactivateWhen: &unrounded},
		}, Unsolicited: true, AskID: &ask.ID, Disposition: domain.SteerDissent, CreatedAt: later}
	conflict := domain.SteerConflict{ID: "conflict-a", DossierID: d.ID, Owner: human, PreviousSteerID: info.ID,
		ChallengingSteerID: challenge.ID, EffectiveSteerID: info.ID, OpenedAt: testTime}

	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertObjective(ctx, o, event("o-create", domain.EventOKREntered, domain.EntityObjective, o.ID)))
		must(t, tx.InsertKeyResult(ctx, kr, event("kr-create", domain.EventOKREntered, domain.EntityKeyResult, kr.ID)))
		must(t, tx.InsertDossier(ctx, z, dossierEvent("d-z-create", domain.EventDossierCreated, z)))
		must(t, tx.InsertDossier(ctx, d, dossierEvent("d-a-create", domain.EventDossierCreated, d)))
		must(t, tx.InsertRun(ctx, systemRun, event("run-b-start", domain.EventRunStarted, domain.EntityRun, systemRun.ID)))
		must(t, tx.InsertRun(ctx, run, event("run-a-start", domain.EventRunStarted, domain.EntityRun, run.ID)))
		must(t, tx.InsertArtifact(ctx, artifact, event("artifact-create", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))))
		must(t, tx.InsertRepository(ctx, repo, event("repo-create", domain.EventRepoRegistered, domain.EntityRepository, repo.ID)))
		must(t, tx.InsertObservation(ctx, obs, event("obs-create", domain.EventObservationRecorded, domain.EntityObservation, obs.ID)))
		must(t, tx.InsertUnclaimed(ctx, unclaimed, event("item-create", domain.EventUnclaimedDetected, domain.EntityUnclaimed, unclaimed.ID)))
		must(t, tx.InsertArtifactLink(ctx, link, event("link-b-create", domain.EventArtifactLinked, domain.EntityLink, link.ID)))
		must(t, tx.InsertArtifactLink(ctx, runLink, event("link-a-create", domain.EventArtifactLinked, domain.EntityLink, runLink.ID)))
		must(t, tx.InsertProbeResult(ctx, probe, event("probe-create", domain.EventProbeRecorded, domain.EntityProbe, probe.ID)))
		must(t, tx.InsertVerdict(ctx, verdict, event("verdict-create", domain.EventVerdictRecorded, domain.EntityVerdict, verdict.ID)))
		must(t, tx.InsertAsk(ctx, ask, event("ask-create", domain.EventAskOpened, domain.EntityAsk, ask.ID)))
		must(t, tx.InsertSteer(ctx, info, event("info-create", domain.EventSteerApplied, domain.EntitySteer, info.ID)))
		must(t, tx.InsertSteer(ctx, challenge, event("challenge-create", domain.EventSteerDissentRecorded, domain.EntitySteer, challenge.ID)))
		must(t, tx.InsertConflict(ctx, conflict, event("conflict-create", domain.EventSteerContested, domain.EntityConflict, conflict.ID)))
		return nil
	}))

	setLimit := func(id domain.ID, limit *domain.RunLimit, want ...domain.RunLimit) {
		t.Helper()
		must(t, db.Update(ctx, func(tx Tx) error {
			return tx.SetRunLimit(ctx, "kr-a", limit, event(id, domain.EventLimitSet, domain.EntityLimit, "kr-a"))
		}))
		equal(t, readValue(t, db, func(r Reader) ([]domain.RunLimit, error) { return r.RunLimits(ctx) }), want)
	}
	setLimit("limit-set", &limit, limit)
	limit.Max = 0
	setLimit("limit-lower", &limit, limit)
	setLimit("limit-none", nil, []domain.RunLimit{}...)

	d.DependsOn = []domain.ID{"missing-a", "missing-z"}
	ask.DossierIDs = []domain.ID{d.ID, z.ID}
	challenge.Payload.Park.ReactivateWhen = &testTime

	initial := readEvents(t, db)
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertArtifact(ctx, artifact, event("artifact-replay", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))))
		must(t, tx.InsertObservation(ctx, obs, event("obs-replay", domain.EventObservationRecorded, domain.EntityObservation, obs.ID)))
		must(t, tx.InsertDossier(ctx, d, dossierEvent("d-a-create", domain.EventDossierCreated, d)))
		must(t, tx.InsertAsk(ctx, ask, event("ask-create", domain.EventAskOpened, domain.EntityAsk, ask.ID)))
		must(t, tx.UpdateAsk(ctx, domain.AskOpen, ask, event("ask-repeat", domain.EventAskOpened, domain.EntityAsk, ask.ID)))
		return tx.UpdateRun(ctx, run.LeaseEpoch, run, event("run-repeat", domain.EventRunStarted, domain.EntityRun, run.ID))
	}))
	equal(t, readEvents(t, db), initial)

	replayedObservation := obs
	replayedObservation.ID = "new-observation-id"
	replayedVerdict := verdict
	replayedVerdict.ID = "new-verdict-id"
	replayedRepo := repo
	replayedRepo.ID = "new-repo-id"
	replayedLink := link
	replayedLink.ID = "new-link-id"
	replayedItem := unclaimed
	replayedItem.ID = "new-item-id"
	replayedProbe := probe
	replayedProbe.ID = "new-probe-id"
	wrongArtifact := artifact
	wrongArtifact.RetentionClass = "different metadata"
	wrongAskMembership := ask
	wrongAskMembership.DossierIDs = []domain.ID{d.ID}
	wrongEvent := event("artifact-create", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash))
	wrongEvent.At = later
	for _, tc := range []struct {
		name  string
		write func(Tx) error
	}{
		{"observation repository and oid", func(tx Tx) error {
			return tx.InsertObservation(ctx, replayedObservation, event("obs-duplicate", domain.EventObservationRecorded, domain.EntityObservation, replayedObservation.ID))
		}},
		{"verdict principal and key", func(tx Tx) error {
			return tx.InsertVerdict(ctx, replayedVerdict, event("verdict-duplicate", domain.EventVerdictRecorded, domain.EntityVerdict, replayedVerdict.ID))
		}},
		{"repository root", func(tx Tx) error {
			return tx.InsertRepository(ctx, replayedRepo, event("repo-duplicate", domain.EventRepoRegistered, domain.EntityRepository, replayedRepo.ID))
		}},
		{"one link per observation", func(tx Tx) error {
			return tx.InsertArtifactLink(ctx, replayedLink, event("link-duplicate", domain.EventArtifactLinked, domain.EntityLink, replayedLink.ID))
		}},
		{"one unclaimed item per observation", func(tx Tx) error {
			return tx.InsertUnclaimed(ctx, replayedItem, event("item-duplicate", domain.EventUnclaimedDetected, domain.EntityUnclaimed, replayedItem.ID))
		}},
		{"one probe result per run, delivery, and check", func(tx Tx) error {
			return tx.InsertProbeResult(ctx, replayedProbe, event("probe-duplicate", domain.EventProbeRecorded, domain.EntityProbe, replayedProbe.ID))
		}},
		{"artifact hash collision", func(tx Tx) error {
			return tx.InsertArtifact(ctx, wrongArtifact, event("artifact-duplicate", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(hash)))
		}},
		{"ask membership collision", func(tx Tx) error {
			return tx.InsertAsk(ctx, wrongAskMembership, event("ask-duplicate", domain.EventAskOpened, domain.EntityAsk, ask.ID))
		}},
		{"event id collision on record replay", func(tx Tx) error {
			return tx.InsertArtifact(ctx, artifact, wrongEvent)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Update(ctx, tc.write); !errors.Is(err, ErrConflict) {
				t.Fatalf("duplicate key returned %v", err)
			}
			equal(t, readEvents(t, db), initial)
		})
	}
	must(t, db.View(ctx, func(r Reader) error {
		checkValue(t, o, r.Objective, ctx, o.ID)
		checkValue(t, kr, r.KeyResult, ctx, kr.ID)
		checkValue(t, d, r.Dossier, ctx, d.ID)
		dossiers, err := r.Dossiers(ctx)
		must(t, err)
		equal(t, dossiers, []domain.Dossier{d, z})
		checkValue(t, run, r.Run, ctx, run.ID)
		checkValue(t, []domain.Run{run, systemRun}, r.Runs, ctx, nil)
		checkValue(t, []domain.Run{run}, r.Runs, ctx, &d.ID)
		checkValue(t, []domain.Run{}, r.Runs, ctx, &z.ID)
		checkValue(t, artifact, r.Artifact, ctx, hash)
		checkValue(t, []domain.ArtifactLink{runLink, link}, r.ArtifactLinks, ctx, d.ID)
		checkValue(t, []domain.ProbeResult{probe}, r.ProbeResults, ctx, d.ID)
		checkValue(t, []domain.Verdict{verdict}, r.Verdicts, ctx, d.ID)
		gotVerdict, err := r.VerdictByKey(ctx, verdict.Principal.ID, verdict.IdempotencyKey)
		must(t, err)
		equal(t, gotVerdict, verdict)
		checkValue(t, ask, r.Ask, ctx, ask.ID)
		checkValue(t, []domain.Ask{ask}, r.Asks, ctx, nil)
		checkValue(t, []domain.Ask{ask}, r.Asks, ctx, &z.ID)
		checkValue(t, []domain.Ask{}, r.Asks, ctx, ptr(domain.ID("missing")))
		checkValue(t, []domain.Steer{challenge, info}, r.Steers, ctx, d.ID)
		checkValue(t, []domain.SteerConflict{conflict}, r.Conflicts, ctx, nil)
		checkValue(t, []domain.SteerConflict{conflict}, r.Conflicts, ctx, &d.ID)
		checkValue(t, []domain.SteerConflict{}, r.Conflicts, ctx, &z.ID)
		checkValue(t, repo, r.Repository, ctx, repo.ID)
		repositories, err := r.Repositories(ctx)
		must(t, err)
		equal(t, repositories, []domain.Repository{repo})
		checkValue(t, obs, r.Observation, ctx, obs.ID)
		gotObservation, err := r.ObservationByKey(ctx, repo.ID, obs.GitOID)
		must(t, err)
		equal(t, gotObservation, obs)
		checkValue(t, []domain.Observation{obs}, r.Observations, ctx, nil)
		checkValue(t, []domain.Observation{obs}, r.Observations, ctx, &repo.ID)
		checkValue(t, []domain.Observation{}, r.Observations, ctx, ptr(domain.ID("missing")))
		checkValue(t, unclaimed, r.UnclaimedItem, ctx, unclaimed.ID)
		checkValue(t, []domain.UnclaimedWork{unclaimed}, r.Unclaimed, ctx, nil)
		checkValue(t, []domain.UnclaimedWork{unclaimed}, r.Unclaimed, ctx, &unclaimed.State)
		return nil
	}))

	run.LeaseEpoch++
	run.Cost, run.CostBasis, run.Tokens = ptr(0.0), ptr(domain.BasisMeasured), ptr(int64(0))
	run.EndedAt, run.Outcome = &later, ptr(domain.RunSucceeded)
	ask.State, ask.ClosedAt, ask.AnswerVerdict, ask.DossierIDs = domain.AskAnswered, &later, &verdict.ID, []domain.ID{d.ID}
	conflict.ResolvedAt, conflict.ResolutionVerdictID, conflict.EffectiveSteerID = &later, &verdict.ID, challenge.ID
	repo.Rev++
	repo.LastScanAt = &testTime
	repo.RefTips = []domain.GitTip{{Ref: "refs/heads/example", OID: oid}}
	repo.Bindings = []domain.RefBinding{{
		Ref: repo.RefTips[0].Ref, DossierID: d.ID, IntentRev: d.Intent.Rev, BoundAt: unrounded,
		SuspendedAt: &unrounded, SuspendReason: "binding_anchor_unreachable",
	}}
	claimDigest := domain.Hash(strings.Repeat("d", 64))
	unclaimed.State, unclaimed.ClaimedDossierID, unclaimed.ResolvedAt = domain.UnclaimedClaimed, &d.ID, &testTime
	unclaimed.ClaimRequest = &domain.ClaimRequestID{Actor: testActor, IdempotencyKey: "claim-key-1", RequestSHA256: claimDigest}
	o.Priority = 3
	d.Rev++
	d.LastEventAt, d.ConfirmedAt, d.ConfirmBasis = later, &later, ptr(domain.ConfirmProbe)
	d.State, d.WaitingOn = domain.DossierConfirmed, domain.WaitNone
	d.Delivery = &domain.Delivery{ArtifactSHA256: artifact.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: testTime}
	d.DependsOn = []domain.ID{"missing-other"}
	d.MergeAfter = d.DependsOn
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.SetObjectivePriority(ctx, o.ID, o.Priority, event("o-priority", domain.EventOKRPrioritySet, domain.EntityObjective, o.ID)))
		must(t, tx.UpdateRun(ctx, 2, run, event("run-complete", domain.EventRunCompleted, domain.EntityRun, run.ID)))
		must(t, tx.UpdateAsk(ctx, domain.AskOpen, ask, event("ask-answer", domain.EventAskAnswered, domain.EntityAsk, ask.ID)))
		must(t, tx.UpdateRepository(ctx, 1, repo, event("repo-scan", domain.EventRepoScanned, domain.EntityRepository, repo.ID)))
		must(t, tx.ResolveUnclaimed(ctx, unclaimed, event("item-claim", domain.EventUnclaimedClaimed, domain.EntityUnclaimed, unclaimed.ID)))
		must(t, tx.ResolveConflict(ctx, conflict, event("conflict-resolve", domain.EventSteerResolved, domain.EntityConflict, conflict.ID)))
		return tx.UpdateDossier(ctx, 1, d, dossierEvent("d-confirm", domain.EventDossierStateChanged, d))
	}))
	repo.Bindings[0].BoundAt = testTime
	repo.Bindings[0].SuspendedAt = &testTime
	must(t, db.View(ctx, func(r Reader) error {
		checkValue(t, o, r.Objective, ctx, o.ID)
		checkValue(t, run, r.Run, ctx, run.ID)
		checkValue(t, ask, r.Ask, ctx, ask.ID)
		checkValue(t, []domain.Ask{}, r.Asks, ctx, &z.ID)
		checkValue(t, repo, r.Repository, ctx, repo.ID)
		checkValue(t, unclaimed, r.UnclaimedItem, ctx, unclaimed.ID)
		gotByKey, err := r.UnclaimedByClaimKey(ctx, testActor.ID, "claim-key-1")
		must(t, err)
		equal(t, gotByKey, unclaimed)
		if _, err := r.UnclaimedByClaimKey(ctx, testActor.ID, "missing-key"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing claim key returned %v", err)
		}
		checkValue(t, []domain.UnclaimedWork{}, r.Unclaimed, ctx, ptr(domain.UnclaimedOpen))
		checkValue(t, []domain.SteerConflict{conflict}, r.Conflicts, ctx, nil)
		checkValue(t, obs, r.Observation, ctx, obs.ID)
		checkValue(t, artifact, r.Artifact, ctx, hash)
		checkValue(t, d, r.Dossier, ctx, d.ID)
		return nil
	}))

	final := readEvents(t, db)
	equal(t, len(final), 28)
	for _, tc := range []struct {
		name  string
		write func(Tx) error
	}{
		{"lease epoch", func(tx Tx) error {
			return tx.UpdateRun(ctx, 2, run, event("receipt-stale", domain.EventRunCompleted, domain.EntityRun, run.ID))
		}},
		{"ask state", func(tx Tx) error {
			return tx.UpdateAsk(ctx, domain.AskOpen, ask, event("ask-stale", domain.EventAskAnswered, domain.EntityAsk, ask.ID))
		}},
		{"repository revision", func(tx Tx) error {
			return tx.UpdateRepository(ctx, 1, repo, event("scan-stale", domain.EventRepoScanned, domain.EntityRepository, repo.ID))
		}},
		{"claim state", func(tx Tx) error {
			return tx.ResolveUnclaimed(ctx, unclaimed, event("claim-stale", domain.EventUnclaimedClaimed, domain.EntityUnclaimed, unclaimed.ID))
		}},
		{"duplicate claim idempotency key", func(tx Tx) error {
			obs2 := domain.Observation{ID: "obs-c", RepoID: repo.ID, Ref: "refs/heads/other", GitOID: strings.Repeat("e", 40), ArtifactSHA256: artifact.SHA256, ObservedAt: testTime}
			if err := tx.InsertObservation(ctx, obs2, event("obs-c-create", domain.EventObservationRecorded, domain.EntityObservation, obs2.ID)); err != nil {
				return err
			}
			item2 := domain.UnclaimedWork{ID: "unclaimed-c", ObservationID: obs2.ID, State: domain.UnclaimedOpen, ExpiresAt: later}
			if err := tx.InsertUnclaimed(ctx, item2, event("item-c-create", domain.EventUnclaimedDetected, domain.EntityUnclaimed, item2.ID)); err != nil {
				return err
			}
			item2.State, item2.ClaimedDossierID, item2.ResolvedAt = domain.UnclaimedClaimed, &d.ID, &testTime
			item2.ClaimRequest = unclaimed.ClaimRequest
			return tx.ResolveUnclaimed(ctx, item2, event("item-c-claim", domain.EventUnclaimedClaimed, domain.EntityUnclaimed, item2.ID))
		}},
		{"conflict state", func(tx Tx) error {
			return tx.ResolveConflict(ctx, conflict, event("conflict-stale", domain.EventSteerResolved, domain.EntityConflict, conflict.ID))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Update(ctx, tc.write); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale write returned %v", err)
			}
			equal(t, readEvents(t, db), final)
		})
	}
}

func checkValue[T, Arg any](t *testing.T, want T, query func(context.Context, Arg) (T, error), ctx context.Context, arg Arg) {
	t.Helper()
	got, err := query(ctx, arg)
	must(t, err)
	equal(t, got, want)
}

func TestOrdinalsAndAliasPersist(t *testing.T) {
	ctx := t.Context()
	db := openTestLedger(t, t.TempDir()+"/ledger.sqlite")
	must(t, db.Update(ctx, func(tx Tx) error {
		for i, id := range []domain.ID{"o-a", "o-b"} {
			n, err := tx.NextOrdinal(ctx, domain.EntityObjective, "")
			if err != nil || n != i+1 {
				t.Fatalf("objective ordinal = %d, %v; want %d", n, err, i+1)
			}
			o := domain.Objective{ID: id, Title: "t", Handle: domain.NewHandle("", "O", n), CreatedBy: testActor, CreatedAt: testTime}
			must(t, tx.InsertObjective(ctx, o, event("ev-"+id, domain.EventOKREntered, domain.EntityObjective, id)))
		}
		return tx.SetAlias(ctx, domain.EntityObjective, "o-b", "second", event("ev-alias", domain.EventAliasSet, domain.EntityObjective, "o-b"))
	}))
	must(t, db.View(ctx, func(r Reader) error {
		o, err := r.Objective(ctx, "o-b")
		if err != nil || o.Handle.Handle != "O2" || o.Alias != "second" {
			t.Fatalf("objective = %+v, %v", o, err)
		}
		return nil
	}))
}
