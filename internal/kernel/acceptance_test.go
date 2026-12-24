package kernel

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

func TestWorkerFeedbackUsesResolvedDelivery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe bool
		want  float64
	}{
		{"late failed probe", true, 0},
		{"human approval", false, 0.8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
			t.Cleanup(func() { check(t, db.Close()) })
			clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
			ids := &sequentialIDs{}
			svc := New(db, clock, ids, Config{}, nil, nil)
			check(t, db.Update(ctx, func(tx store.Tx) error {
				return genome.New(ids).EnsureSeeded(ctx, tx, clock.at.Add(-genome.ShadowColdStartWindow))
			}))
			on := true
			unwrap(svc.SetAutonomy(ctx, owner, domain.AutonomyPolicy{LearnedRouting: &on}))(t)
			objective := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
			kr := unwrap(svc.CreateKeyResult(ctx, owner, objective.ID, "Meet acceptance"))(t)
			draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the change"}}
			if tc.probe {
				draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "Verify the change", Required: true}}
			}
			d := unwrap(svc.CreateDossier(ctx, owner, draft))(t)
			start := func(role domain.RunRole) domain.Run {
				return testutil.SeedRun(t, db, d, role, "node", clock.at)
			}
			observations := func(id domain.ID) int {
				t.Helper()
				rows := unwrap(svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRouterUpdated}}))(t)
				n := 0
				for _, row := range rows {
					if len(row.Detail.RelatedIDs) == 1 && row.Detail.RelatedIDs[0] == id {
						n++
					}
				}
				return n
			}
			worker := start(domain.RunWorker)
			other := start(domain.RunWorker)
			req := bundleReceipt(t, worker, "change")
			req.Cost = new(2.0)
			unwrap(svc.RecordReceipt(ctx, actorFor(worker), req))(t)
			equal(t, "worker waits for acceptance", observations(worker.ID), 0)
			// A newer completed worker did not produce this delivery.
			clock.at = clock.at.Add(time.Minute)
			unwrap(svc.RecordReceipt(ctx, actorFor(other), RunReceipt{
				RunID: other.ID, LeaseEpoch: other.LeaseEpoch, Outcome: domain.RunSucceeded,
			}))(t)
			d = unwrap(svc.Dossier(ctx, d.ID))(t)
			if tc.probe {
				// The first failure owes one re-run before it costs a rework (SPEC §4.5); only the re-run failing too settles the worker's reward.
				first := start(domain.RunVerifier)
				firstProbe := probeFailReceipt(first, d, "probe-fail-1")
				for range 2 {
					unwrap(svc.RecordReceipt(ctx, actorFor(first), firstProbe))(t)
				}
				second := start(domain.RunVerifier)
				secondProbe := probeFailReceipt(second, d, "probe-fail-2")
				for range 2 {
					unwrap(svc.RecordReceipt(ctx, actorFor(second), secondProbe))(t)
				}
				equal(t, "no model was chosen for the verifier", observations(first.ID)+observations(second.ID), 0)
			} else {
				d = ReviewForTest(t, db, svc, d, clock.at)
				for range 2 {
					unwrap(svc.RecordVerdict(ctx, owner, verdict(d, "approve", domain.DecisionApprove)))(t)
				}
			}
			unwrap(svc.RecordReceipt(ctx, actorFor(worker), req))(t)
			equal(t, "one observation for the delivering worker", observations(worker.ID), 1)
			equal(t, "unrelated worker gets only its receipt observation", observations(other.ID), 1)
			view := unwrap(svc.EvolutionView(ctx))(t)
			var diff struct{ Reward float64 }
			check(t, json.Unmarshal([]byte(view.RouterTrajectory[len(view.RouterTrajectory)-1].DiffJSON), &diff))
			equal(t, "reward uses acceptance and settled cost", diff.Reward, tc.want)
		})
	}
}

// Only a run whose model was chosen teaches the router (SPEC §4.3).
func TestOnlyRoutedRunsWriteRouterObservations(t *testing.T) {
	for role, want := range map[domain.RunRole]int{domain.RunVerifier: 0, domain.RunMerge: 0, domain.RunReviewer: 1} {
		t.Run(string(role), func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			d := DeliverForTest(t, f.db, f.svc, f.create(), f.clock.at)
			run := f.start(d, role)
			unwrap(f.svc.RecordReceipt(ctx, actorFor(run), RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed}))(t)
			n := 0
			for _, row := range unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRouterUpdated}}))(t) {
				if slices.Contains(row.Detail.RelatedIDs, run.ID) {
					n++
				}
			}
			equal(t, "observations", n, want)
		})
	}
}

func probeReceipt(run domain.Run, d domain.Dossier, result domain.VerificationResult) RunReceipt {
	evidence := artifact(domain.ArtifactAcceptanceReceipt, string(result))
	return RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "check", EvidenceSHA256: evidence.SHA256, Result: result}},
	}
}

// probeFailReceipt builds a distinct failing probe receipt (its own evidence content, so its own
// evidence hash) so two separate verifier runs each leave their own durable probe result.
func probeFailReceipt(run domain.Run, d domain.Dossier, content string) RunReceipt {
	evidence := artifact(domain.ArtifactAcceptanceReceipt, content)
	return RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "check", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationFail}},
	}
}

func TestAcceptanceUsesRequiredCurrentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		probe                              domain.VerificationResult
		probeRequired, humanCheck, approve bool
		want                               domain.DossierState
		basis                              domain.ConfirmBasis
	}{
		{name: "empty checklist awaits explicit human approval", want: domain.DossierDelivered},
		{name: "empty checklist human approval", approve: true, want: domain.DossierConfirmed, basis: domain.ConfirmHuman},
		{name: "approved human check alone", humanCheck: true, approve: true, want: domain.DossierConfirmed, basis: domain.ConfirmHuman},
		{name: "approval leaves missing required probe outstanding", humanCheck: true, approve: true, probeRequired: true, want: domain.DossierDelivered},
		{name: "passing probe with missing approval", humanCheck: true, probeRequired: true, probe: domain.VerificationPass, want: domain.DossierDelivered},
		{name: "probe only", probeRequired: true, probe: domain.VerificationPass, want: domain.DossierConfirmed, basis: domain.ConfirmProbe},
		{name: "mixed evidence", humanCheck: true, approve: true, probeRequired: true, probe: domain.VerificationPass, want: domain.DossierConfirmed, basis: domain.ConfirmHuman},
		{name: "inconclusive probe", probeRequired: true, probe: domain.VerificationInconclusive, want: domain.DossierDelivered},
		// A single required-probe failure owes one re-run before it costs a rework (SPEC §4.5): see TestPreMergeProbeFlakeRerunsOnceBeforeRework for the second-failure case.
		{name: "failing required probe retries instead of reworking", humanCheck: true, approve: true, probeRequired: true, probe: domain.VerificationFail, want: domain.DossierDelivered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			draft := f.draft()
			draft.Intent.Acceptance = nil
			if tc.probeRequired {
				draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "Verify the local fixture", Required: true}}
			}
			if tc.humanCheck {
				draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{
					ID: "human", Kind: domain.CheckHuman, Spec: "Approve the fixture", Required: true,
				})
			}
			d := f.deliver(unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t))
			equal(t, "delivery starts unconfirmed", d.State, domain.DossierDelivered)
			if tc.approve {
				req := verdict(d, "approve", domain.DecisionApprove)
				first := unwrap(f.svc.RecordVerdict(t.Context(), owner, req))(t)
				before := len(f.db.tx.events)
				copy := unwrap(f.svc.RecordVerdict(t.Context(), owner, req))(t)
				equal(t, "same verdict on retry", copy.ID, first.ID)
				equal(t, "no events on retry", len(f.db.tx.events), before)
				if tc.probeRequired {
					equal(t, "only the check is owed after the approval", f.dossier(d.ID).WaitingOn, domain.WaitNode)
				}
				req.Decision = domain.DecisionModify
				_, err := f.svc.RecordVerdict(t.Context(), owner, req)
				equal(t, "different verdict on same key", errors.Is(err, store.ErrConflict), true)
				if err == nil || !strings.Contains(err.Error(), "already recorded a different verdict") {
					t.Fatalf("conflict text = %v", err)
				}
			}
			if tc.probe != "" {
				run := f.start(f.dossier(d.ID), domain.RunVerifier)
				req := probeReceipt(run, d, tc.probe)
				unwrap(f.svc.RecordReceipt(t.Context(), actorFor(run), req))(t)
				unwrap(f.svc.RecordReceipt(t.Context(), actorFor(run), req))(t)
				equal(t, "one durable probe result", len(f.db.tx.probes), 1)
			}
			got := f.dossier(d.ID)
			equal(t, "acceptance state", got.State, tc.want)
			equal(t, "L2 rework count unchanged", got.ReworkCount, 0)
			if tc.basis != "" {
				if got.ConfirmedAt == nil || got.ConfirmBasis == nil {
					t.Fatal("confirmation is missing its timestamp or basis")
				}
				equal(t, "confirmation basis", *got.ConfirmBasis, tc.basis)
			}
		})
	}
}

func TestFailedVerifierCannotConfirmDelivery(t *testing.T) {
	f := newFixture(t)
	draft := f.draft()
	draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "Check delivery", Required: true}}
	d := f.deliver(unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t))
	run := f.start(d, domain.RunVerifier)
	req := probeReceipt(run, d, domain.VerificationPass)
	req.Outcome = domain.RunFailed
	_, err := f.svc.RecordReceipt(t.Context(), actorFor(run), req)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("failed verifier receipt with passing evidence = %v, want ErrInvalid", err)
	}
	equal(t, "state after invalid receipt", f.dossier(d.ID).State, domain.DossierDelivered)
}

func TestIntentChangeRequiresFreshReceiptAndVerdict(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.deliver(f.create())
	verifier := f.start(d, domain.RunVerifier)
	f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{
		Goal:       "Verify the amended fixture",
		Acceptance: []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "Verify the amended configuration", Required: true}},
	}})
	revised := f.dossier(d.ID)
	equal(t, "intent revision", revised.Intent.Rev, d.Intent.Rev+1)
	equal(t, "intent changed its hash", revised.Intent.SHA256 != d.Intent.SHA256, true)
	equal(t, "intent and T5 advance one revision", revised.Rev, d.Rev+1)
	equal(t, "pinned policy", revised.PolicyPackVer, d.PolicyPackVer)
	equal(t, "T5 after changed intent", revised.State, domain.DossierRunning)
	equal(t, "older delivery retained", revised.Delivery.ArtifactSHA256, d.Delivery.ArtifactSHA256)
	_, err := f.svc.RecordReceipt(ctx, actorFor(verifier), probeReceipt(verifier, d, domain.VerificationPass))
	equal(t, "old verifier run revoked", errors.Is(err, ErrStaleEpoch), true)
	_, err = f.svc.RecordVerdict(ctx, owner, verdict(d, "old", domain.DecisionApprove))
	equal(t, "stale verdict intent", errors.Is(err, store.ErrConflict), true)
	req := verdict(d, "old-at-new-intent", domain.DecisionApprove)
	req.IntentRev = revised.Intent.Rev
	_, err = f.svc.RecordVerdict(ctx, owner, req)
	equal(t, "old artifact outside new intent", errors.Is(err, ErrInvalid), true)
	events := unwrap(f.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventIntentRevised}}))(t)
	equal(t, "intent audit", len(events), 1)
	equal(t, "intent audit revision", *events[0].DossierRev, revised.Rev)
}

func TestVerdictAuthority(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     domain.VerdictProvenance
		severity *domain.Severity
		scenario string
		want     domain.DossierState
	}{
		{"human rejects delivered work", domain.VerdictHuman, nil, "", domain.DossierRunning},
		{"graded remark of a reviewer", domain.VerdictAgent, ptr(domain.SeverityP1), "The fixture returns an error when enabled", domain.DossierDelivered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			d := f.deliver(f.create())
			req := verdict(d, "reject", domain.DecisionReject)
			req.Provenance, req.Severity, req.ProductionScenario = tc.kind, tc.severity, tc.scenario
			actor := owner
			if tc.kind == domain.VerdictAgent {
				actor = actorFor(f.start(d, domain.RunReviewer))
			}
			other := actorFor(f.start(f.deliver(f.create()), domain.RunReviewer))
			_, err := f.svc.RecordVerdict(t.Context(), other, req)
			equal(t, "wrong principal or artifact scope", errors.Is(err, ErrForbidden), true)
			relayed := req
			relayed.Provenance = domain.VerdictHumanRelayed
			_, err = f.svc.RecordVerdict(t.Context(), actor, relayed)
			equal(t, "unverifiable relay", errors.Is(err, ErrForbidden), true)
			unwrap(f.svc.RecordVerdict(t.Context(), actor, req))(t)
			got := f.dossier(d.ID)
			equal(t, "post-verdict state", got.State, tc.want)
			equal(t, "L2 rework count unchanged", got.ReworkCount, 0)
		})
	}
}

func TestApprovalTargetsDeliveryRatherThanOtherCurrentEvidence(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	run := f.start(d, domain.RunWorker)
	req := bundleReceipt(t, run, "change")
	notes := artifact(domain.ArtifactLog, "run notes")
	req.Artifacts = append(req.Artifacts, notes)
	unwrap(f.svc.RecordReceipt(t.Context(), actorFor(run), req))(t)
	d = f.dossier(d.ID)
	v := verdict(d, "notes-approval", domain.DecisionApprove)
	v.ArtifactSHA256 = notes.SHA256
	unwrap(f.svc.RecordVerdict(t.Context(), owner, v))(t)
	equal(t, "non-delivery approval does not confirm", f.dossier(d.ID).Rev, d.Rev)
}

// L3 can accept an escalated delivery as it stands; only a goal_acceptance
// steer reworks it.
func TestHumanAcceptanceReleasesL3HoldWithoutRework(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.deliver(f.create())
	runs := len(f.db.tx.runs)
	_, err := write(ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		return struct{}{}, c.escalateReworkCap(d, "test detail")
	})
	check(t, err)
	held := f.dossier(d.ID)
	equal(t, "held for L3", held.WaitingOn, domain.WaitL3)
	req := verdict(held, "accept", domain.DecisionApprove)
	unwrap(f.svc.RecordVerdict(ctx, owner, req))(t)
	got := f.dossier(d.ID)
	equal(t, "confirmed", got.State, domain.DossierConfirmed)
	equal(t, "hold released", got.WaitingOn, domain.WaitNone)
	equal(t, "same intent rev", got.Intent.Rev, d.Intent.Rev)
	equal(t, "same artifact", got.Delivery.ArtifactSHA256, d.Delivery.ArtifactSHA256)
	equal(t, "no new run", len(f.db.tx.runs), runs)
}
