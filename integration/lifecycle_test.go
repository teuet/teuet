package integration

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

func (f *ledger) start(d domain.Dossier, role domain.RunRole) domain.Run {
	f.t.Helper()
	return testutil.SeedRun(f.t, f.db, d, role, "test-node", f.time.at)
}

func runActor(run domain.Run) domain.Principal {
	return domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
}

func fixtureArtifact(kind domain.ArtifactType, content string) domain.Artifact {
	hash := domain.Hash(fmt.Sprintf("%x", sha256.Sum256([]byte(string(kind)+"\x001\x00"+content))))
	return domain.Artifact{
		SHA256: hash, Type: kind, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash),
		Size: int64(len(content)), RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
}

func (f *ledger) deliver(d domain.Dossier, label string) domain.Dossier {
	f.t.Helper()
	run := f.start(d, domain.RunWorker)
	artifacts, files := testutil.Bundle(f.t, label)
	if len(d.RepoTargets) > 0 {
		artifacts, files = []domain.Artifact{fixtureArtifact(domain.ArtifactCommit, label)}, nil
	}
	cost, basis := 0.0, domain.BasisMeasured
	finished, err := f.l0.RecordReceipt(f.t.Context(), runActor(run), kernel.RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: artifacts, BundleFiles: files, DeliverySHA256: &artifacts[0].SHA256, Cost: &cost, CostBasis: &basis,
	})
	check(f.t, err)
	if finished.Cost == nil || finished.CostBasis == nil {
		f.t.Fatalf("measured zero cost was lost: %+v", finished)
	}
	equal(f.t, "disclosed cost", *finished.Cost, 0)
	equal(f.t, "disclosed cost basis", *finished.CostBasis, domain.BasisMeasured)
	out := f.dossier(d.ID)
	equal(f.t, "delivery before acceptance", out.State, domain.DossierDelivered)
	if out.Delivery == nil || out.Delivery.ArtifactSHA256 != artifacts[0].SHA256 || out.Delivery.IntentRev != out.Intent.Rev {
		f.t.Fatalf("delivery is not anchored to current intent: %+v", out)
	}
	return out
}

func approval(d domain.Dossier, key string) kernel.VerdictRequest {
	return kernel.VerdictRequest{
		DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
		Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman,
		Reason: "The delivery meets the reviewed requirements", IdempotencyKey: key,
	}
}

func goalRequest(d domain.Dossier, draft domain.IntentDraft, overrides ...domain.ID) steer.Request {
	return steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		BaseRev: &d.Rev, Overrides: overrides, Payload: domain.SteerPayload{Intent: &draft},
	}
}

func (f *ledger) probe(d domain.Dossier, result domain.VerificationResult) {
	f.t.Helper()
	verifier := f.start(d, domain.RunVerifier)
	evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "fixture validation: "+string(result))
	_, err := f.l0.RecordReceipt(f.t.Context(), runActor(verifier), kernel.RunReceipt{
		RunID: verifier.ID, LeaseEpoch: verifier.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []kernel.ProbeEvidence{{
			DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "sample-check",
			EvidenceSHA256: evidence.SHA256, Result: result,
		}},
	})
	check(f.t, err)
}

// P0-18–21: both acceptance sources are required, and prior intent evidence cannot confirm.
func TestAcceptanceUsesCurrentEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		checks []domain.Check
		revise bool
	}{
		{name: "approval with no required checks"},
		{
			name: "mixed acceptance requires both sources",
			checks: []domain.Check{
				{ID: "human-review", Kind: domain.CheckHuman, Required: true, Spec: "Review the change"},
				{ID: "sample-check", Kind: domain.CheckProbe, Required: true, Spec: "Validate the fixture"},
			},
		},
		{name: "intent revision invalidates old delivery", revise: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLedger(t)
			ctx := t.Context()
			draft := f.draft("Deliver the local fixture")
			draft.Intent.Acceptance = tc.checks
			d := f.deliver(f.create(draft), "original deployment")
			req := approval(d, "accept-original")
			if tc.revise {
				intent := domain.IntentDraft{Goal: "Deliver the revised fixture", Acceptance: []domain.Check{
					{ID: "review-revision", Kind: domain.CheckHuman, Required: true, Spec: "Review the revised change"},
				}}
				result, err := f.l0.ApplySteer(ctx, owner, goalRequest(d, intent))
				check(t, err)
				equal(t, "intent steer", result.Outcome, steer.Applied)
				revised := f.dossier(d.ID)
				equal(t, "rework after intent revision", revised.State, domain.DossierRunning)
				equal(t, "current intent revision", revised.Intent.Rev, d.Intent.Rev+1)
				equal(t, "pinned policy", revised.PolicyPackVer, d.PolicyPackVer)
				if revised.Intent.SHA256 == d.Intent.SHA256 {
					t.Fatal("changed intent reused the old hash")
				}
				revised = f.deliver(revised, "revised deployment")
				req = approval(revised, "accept-revised")
				for _, stale := range []kernel.VerdictRequest{
					approval(d, "prior-intent"),
					{
						DossierID: d.ID, IntentRev: revised.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
						Provenance: domain.VerdictHuman, Decision: domain.DecisionApprove,
						Reason: "An old delivery cannot approve the new brief", IdempotencyKey: "prior-delivery",
					},
				} {
					if _, err := f.l0.RecordVerdict(ctx, owner, stale); err == nil {
						t.Fatalf("acceptance used stale intent or delivery: %+v", stale)
					}
					equal(t, "state after stale verdict", f.dossier(d.ID).State, domain.DossierDelivered)
				}
				d = revised
			}

			verdict, err := f.l0.RecordVerdict(ctx, owner, req)
			check(t, err)
			equal(t, "verdict intent", verdict.IntentRev, d.Intent.Rev)
			if len(tc.checks) > 0 {
				equal(t, "human approval with outstanding probe", f.dossier(d.ID).State, domain.DossierDelivered)
				f.probe(f.dossier(d.ID), domain.VerificationPass)
			}
			confirmed := f.dossier(d.ID)
			equal(t, "final accepted state", confirmed.State, domain.DossierConfirmed)
			if confirmed.ConfirmBasis == nil || *confirmed.ConfirmBasis != domain.ConfirmHuman || confirmed.ConfirmedAt == nil {
				t.Fatalf("confirmation is missing its human basis or timestamp: %+v", confirmed)
			}
			audit := pairedEvents(t, f.db)
			revisionEvent(t, audit, confirmed)
			if !hasEvent(audit, domain.EventVerdictRecorded, verdict.ID) {
				t.Fatal("missing verdict evidence event")
			}
		})
	}
}

func TestFailedProbeRequiresFreshDelivery(t *testing.T) {
	f := newLedger(t)
	draft := f.draft("Pass the required fixture check")
	draft.Intent.Acceptance = []domain.Check{{ID: "sample-check", Kind: domain.CheckProbe, Required: true, Spec: "Validate the delivery"}}
	initial := f.deliver(f.create(draft), "initial probe delivery")
	// A first failure on a delivery earns one re-run (a flake check) before it costs a rework.
	f.probe(initial, domain.VerificationFail)
	equal(t, "first failure re-runs the probe", f.dossier(initial.ID).State, domain.DossierDelivered)
	f.probe(f.dossier(initial.ID), domain.VerificationFail)
	rework := f.dossier(initial.ID)
	equal(t, "failed re-run starts rework", rework.State, domain.DossierRunning)
	if rework.Delivery == nil || rework.Delivery.ArtifactSHA256 != initial.Delivery.ArtifactSHA256 {
		t.Fatalf("failed acceptance discarded prior delivery evidence: %+v", rework.Delivery)
	}
	next := f.deliver(rework, "fixed probe delivery")
	f.probe(next, domain.VerificationPass)
	final := f.dossier(initial.ID)
	equal(t, "passing probe confirms fresh delivery", final.State, domain.DossierConfirmed)
	if final.ConfirmBasis == nil || *final.ConfirmBasis != domain.ConfirmProbe {
		t.Fatalf("probe confirmation basis is missing: %+v", final)
	}
	revisionEvent(t, pairedEvents(t, f.db), final)
}

// P0-04, P0-17: rejected receipts must fail before storing or linking content.
func TestReceiptRejectionLeavesNoEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(*ledger, domain.Dossier, *kernel.RunReceipt)
		wantErr error
	}{
		{
			name: "revoked lease",
			prepare: func(f *ledger, d domain.Dossier, _ *kernel.RunReceipt) {
				result, err := park(f.t.Context(), f.l0, d)
				check(f.t, err)
				equal(f.t, "park outcome", result.Outcome, steer.Applied)
			},
			wantErr: kernel.ErrStaleEpoch,
		},
		{
			name: "immediate goal steer",
			prepare: func(f *ledger, d domain.Dossier, _ *kernel.RunReceipt) {
				req := goalRequest(d, domain.IntentDraft{Goal: "Use the new brief"})
				req.Now = true
				result, err := f.l0.ApplySteer(f.t.Context(), owner, req)
				check(f.t, err)
				equal(f.t, "intent change outcome", result.Outcome, steer.Applied)
			},
			wantErr: kernel.ErrStaleEpoch,
		},
		{
			name: "blocked content",
			prepare: func(_ *ledger, _ domain.Dossier, receipt *kernel.RunReceipt) {
				receipt.Artifacts[0].SecretScan = domain.ScanBlocked
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLedger(t)
			ctx := t.Context()
			d := f.create(f.draft("Attempt a delivery"))
			run := f.start(d, domain.RunWorker)
			artifacts, files := testutil.Bundle(t, tc.name)
			req := kernel.RunReceipt{
				RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
				Artifacts: artifacts, BundleFiles: files, DeliverySHA256: &artifacts[0].SHA256,
			}
			tc.prepare(f, f.dossier(d.ID), &req)
			before := f.dossier(d.ID)
			beforeAudit := pairedEvents(t, f.db)
			_, err := f.l0.RecordReceipt(ctx, runActor(run), req)
			if err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("receipt rejection = %v, want a rejection matching %v", err, tc.wantErr)
			}
			after := f.dossier(d.ID)
			if !reflect.DeepEqual(after, before) {
				t.Fatalf("rejected receipt changed dossier: %+v, want %+v", after, before)
			}
			if afterAudit := pairedEvents(t, f.db); !reflect.DeepEqual(afterAudit, beforeAudit) {
				t.Fatal("rejected receipt added ledger events")
			}
			f.view(func(r store.Reader) error {
				links, err := r.ArtifactLinks(ctx, d.ID)
				if err != nil {
					return err
				}
				equal(t, "links from rejected receipt", len(links), 0)
				if _, err := r.Artifact(ctx, artifacts[0].SHA256); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("artifact lookup after rejected receipt = %v, want not found", err)
				}
				stored, err := r.Run(ctx, run.ID)
				if tc.wantErr == kernel.ErrStaleEpoch {
					equal(t, "revoked epoch", stored.LeaseEpoch, run.LeaseEpoch+1)
				}
				return err
			})
		})
	}
}

// P0-34: concurrent commands with a shared base produce one mutation and one ordered delta.
func TestConcurrentSteerCAS(t *testing.T) {
	f := newLedger(t)
	d := f.create(f.draft("Choose one revision"))
	ctx := t.Context()
	type decision struct {
		result steer.Result
		err    error
	}
	start := make(chan struct{})
	results := make(chan decision, 2)
	for _, priority := range []int{1, 2} {
		go func() {
			<-start
			result, err := f.l0.ApplySteer(ctx, owner, steer.Request{
				DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerPriority,
				BaseRev: &d.Rev, Payload: domain.SteerPayload{Priority: &priority},
			})
			results <- decision{result, err}
		}()
	}
	close(start)
	byOutcome := make(map[steer.Outcome]steer.Result)
	for range 2 {
		x := <-results
		check(t, x.err)
		byOutcome[x.result.Outcome] = x.result
	}
	applied, ok := byOutcome[steer.Applied]
	if !ok || applied.Steer == nil || applied.Steer.Payload.Priority == nil {
		t.Fatalf("missing applied position: %+v", byOutcome)
	}
	current := f.dossier(d.ID)
	equal(t, "shared-base revision advanced once", current.Rev, d.Rev+1)
	if current.Priority == nil || *current.Priority != *applied.Steer.Payload.Priority {
		t.Fatalf("stored priority does not match the winner: %+v", current.Priority)
	}
	revision := revisionEvent(t, pairedEvents(t, f.db), current)
	stale, ok := byOutcome[steer.Stale]
	if !ok || stale.CurrentRev != current.Rev || len(stale.Delta) != 1 || !reflect.DeepEqual(stale.Delta[0], revision) {
		t.Fatalf("stale response must return the winning revision event: %+v", stale)
	}
	if !slices.ContainsFunc(revision.Detail.Changes, func(change domain.FieldChange) bool {
		return change.Field == "priority" && string(change.After) == fmt.Sprint(*current.Priority)
	}) {
		t.Fatalf("delta lacks the changed priority: %+v", revision.Detail)
	}
}

// P0-35: an override still needs CAS, and a counter-override preserves the participating owner.
func TestOwnerPositionSurvivesCounterOverride(t *testing.T) {
	f := newLedger(t)
	d := f.create(f.draft("Owner's initial brief"))
	ctx := t.Context()
	peer := domain.Principal{ID: "test-peer", Kind: domain.PrincipalHuman}
	peerBrief := domain.IntentDraft{Goal: "Peer's proposed brief"}
	first, err := f.l0.ApplySteer(ctx, peer, goalRequest(d, peerBrief))
	check(t, err)
	equal(t, "peer applies first", first.Outcome, steer.Applied)
	if first.Steer == nil {
		t.Fatal("applied steer is missing")
	}
	ownerBrief := domain.IntentDraft{Goal: "Owner's revised brief"}
	stale, err := f.l0.ApplySteer(ctx, owner, goalRequest(d, ownerBrief, first.Steer.ID))
	check(t, err)
	equal(t, "override with stale base", stale.Outcome, steer.Stale)
	equal(t, "stale delta current revision", stale.CurrentRev, f.dossier(d.ID).Rev)
	current, err := f.l0.ApplySteer(ctx, owner, goalRequest(f.dossier(d.ID), ownerBrief, first.Steer.ID))
	check(t, err)
	equal(t, "owner overrides on current base", current.Outcome, steer.Applied)
	if current.Steer == nil {
		t.Fatal("owner's applied steer is missing")
	}
	decision := f.dossier(d.ID)
	contested, err := f.l0.ApplySteer(ctx, peer, goalRequest(decision, peerBrief, current.Steer.ID))
	check(t, err)
	if contested.Outcome == steer.Applied || contested.Conflict == nil {
		t.Fatalf("counter-override did not record a contest: %+v", contested)
	}
	equal(t, "effective contest position", contested.Conflict.EffectiveSteerID, current.Steer.ID)
	equal(t, "owner's goal remains in force", f.dossier(d.ID).Intent.Goal, ownerBrief.Goal)
	equal(t, "owner's intent hash remains in force", f.dossier(d.ID).Intent.SHA256, decision.Intent.SHA256)
	audit := pairedEvents(t, f.db)
	if !hasEvent(audit, domain.EventSteerContested, contested.Conflict.ID) && !slices.ContainsFunc(audit, func(row domain.AuditRow) bool {
		return row.Kind == domain.EventSteerContested && row.DossierID != nil && *row.DossierID == d.ID
	}) {
		t.Fatal("contest missing from paired ledger events")
	}
	groups := readValue(t, "owner's inbox", f.now().Inbox)
	if !slices.ContainsFunc(groups, func(g domain.InboxGroup) bool {
		return g.Addressee == owner.ID && slices.ContainsFunc(g.Conflicts, func(c domain.SteerConflict) bool {
			return c.ID == contested.Conflict.ID && len(g.Evidence.EventIDs) > 0
		})
	}) {
		t.Fatalf("owner inbox omitted the dissent or its evidence: %+v", groups)
	}
}

func openAsk(f *ledger, d domain.Dossier, deadline time.Time) domain.Ask {
	f.t.Helper()
	ask, err := f.l0.OpenAsk(f.t.Context(), owner, kernel.AskRequest{
		Kind: domain.AskFieldAcceptance, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		Question: "Does the fixture meet the field requirements?", Options: []string{"reviewed", "waiting"},
		Deadline: &deadline, TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1,
	})
	check(f.t, err)
	return ask
}

// P0-44, P0-45, P0-50: Now exposes L0 waits and safe, clock-driven maintenance.
func TestNowAndAutoPark(t *testing.T) {
	f := newLedger(t)
	ctx := t.Context()
	equal(t, "measured budget before any reservations", readValue(t, "budget", f.now().Budget), 20.0)
	normal := f.create(f.draft("An idle local run"))
	activeRun := f.start(normal, domain.RunWorker)
	upstream := f.create(f.draft("Active prerequisite"))
	parked := f.create(f.draft("Parked prerequisite"))
	result, err := park(ctx, f.l0, parked)
	check(t, err)
	equal(t, "upstream park", result.Outcome, steer.Applied)

	blockedDraft := f.draft("Wait for an active prerequisite")
	blockedDraft.DependsOn = []domain.ID{upstream.ID, parked.ID}
	blocked := f.create(blockedDraft)
	exhaustedDraft := f.draft("Wait for a parked prerequisite")
	exhaustedDraft.DependsOn = []domain.ID{parked.ID}
	exhausted := f.create(exhaustedDraft)
	question := f.create(f.draft("Wait for field acceptance"))
	ask := openAsk(f, question, epoch.Add(10*24*time.Hour))

	v := f.now()
	equal(t, "Now contract version", v.ContractVersion, domain.ReadContractVersion)
	equal(t, "Now time", v.AsOf, f.time.Now())
	groups := readValue(t, "inbox", v.Inbox)
	if len(groups) != 1 || len(groups[0].Asks) != 1 || !reflect.DeepEqual(groups[0].Asks[0], ask) {
		t.Fatalf("Now did not project the open Ask: %+v", groups)
	}
	runs := readValue(t, "active runs", v.ActiveRuns)
	if len(runs) != 1 || runs[0].ID != activeRun.ID || runs[0].NodeID != activeRun.NodeID ||
		runs[0].LeaseEpoch != activeRun.LeaseEpoch || runs[0].Role != domain.RunWorker ||
		!runs[0].StartedAt.Equal(activeRun.StartedAt) || runs[0].Cost != nil {
		t.Fatalf("invalid L0 active-run projection: %+v", runs)
	}
	waits := readValue(t, "waiting dossiers", v.Waiting)
	if !slices.ContainsFunc(waits, func(wait domain.DossierWait) bool {
		return wait.DossierID == blocked.ID && wait.WaitingOn == domain.WaitDeps && wait.State == domain.DossierOpen &&
			!wait.Since.IsZero() && len(wait.Evidence.EventIDs) > 0
	}) {
		t.Fatalf("Now is missing the dependency wait and its evidence: %+v", waits)
	}
	unavailable(t, "detector alerts", v.DetectorAlerts)
	unavailable(t, "node health", v.NodeHealth)
	unavailable(t, "quota", v.Quota)
	if v.Budget.Value == nil || *v.Budget.Value != 19 || v.Budget.Unavailable != "" || v.Budget.Freshness == nil ||
		v.Budget.Basis == nil || *v.Budget.Basis != domain.BasisEstimated {
		t.Fatalf("budget with a pending reservation = %+v, want an estimated 19 USD", v.Budget)
	}

	f.time.at = epoch.Add(8 * 24 * time.Hour)
	// Keep the prerequisite active while its dependent has been idle for eight days.
	note := "The prerequisite still has work in progress"
	_, err = f.l0.ApplySteer(ctx, owner, steer.Request{
		DossierID: upstream.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: &note},
	})
	check(t, err)
	check(t, f.l0.Sweep(ctx))
	for _, tc := range []struct {
		id   domain.ID
		want domain.DossierState
	}{{normal.ID, domain.DossierParked}, {exhausted.ID, domain.DossierParked}, {blocked.ID, domain.DossierOpen}, {question.ID, domain.DossierOpen}} {
		got := f.dossier(tc.id)
		equal(t, string(tc.id)+" after sweep", got.State, tc.want)
		if tc.want == domain.DossierParked && (got.ParkReason == nil || got.ParkReason.Kind != domain.ParkInactivity) {
			t.Fatalf("auto-park %s has no inactivity reason: %+v", tc.id, got.ParkReason)
		}
	}
	equal(t, "active runs after sweep", len(readValue(t, "active runs", f.now().ActiveRuns)), 0)
	current := f.dossier(upstream.ID)
	result, err = f.l0.ApplySteer(ctx, owner, steer.Request{
		DossierID: current.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel, BaseRev: &current.Rev,
	})
	check(t, err)
	equal(t, "cancel active prerequisite", result.Outcome, steer.Applied)
	check(t, f.l0.Sweep(ctx))
	if got := f.dossier(blocked.ID); got.State != domain.DossierParked || got.ParkReason == nil || got.ParkReason.Kind != domain.ParkInactivity {
		t.Fatalf("previously exempt dossier did not auto-park after prerequisite cancellation: %+v", got)
	}
	pairedEvents(t, f.db)
}
