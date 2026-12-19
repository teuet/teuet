package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// twoProbeDossier creates a weight-light dossier with two required probe checks ("targeted" and
// "suite") and delivers a worker commit, so the dossier carries exactly one attempt (inconclusive:
// no probe results exist yet) anchored to the delivered commit's artifacts.
func twoProbeDossier(t *testing.T, ff *fleetFixture) (domain.Dossier, domain.Artifact) {
	t.Helper()
	ctx := ff.t.Context()
	draft := ff.draft()
	draft.Weight = domain.WeightLight
	draft.Intent.Acceptance = []domain.Check{
		{ID: "targeted", Kind: domain.CheckProbe, Spec: "go test ./internal/kernel -run Targeted", Required: true},
		{ID: "suite", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "attempt-verification-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
	return ff.dossier(d.ID), commit
}

// probeArtifactAndEvidence builds the evidence artifact and ProbeEvidence for one check result.
func probeArtifactAndEvidence(deliverySHA256 domain.Hash, checkID domain.ID, result domain.VerificationResult) (domain.Artifact, ProbeEvidence) {
	evidence := artifact(domain.ArtifactAcceptanceReceipt, string(checkID)+":"+string(result))
	return evidence, ProbeEvidence{DeliverySHA256: deliverySHA256, CheckID: checkID, EvidenceSHA256: evidence.SHA256, Result: result}
}

// insertVerifierRun inserts a fresh, unleased verifier run directly into the store, bypassing
// dispatch scheduling: a single successful verifier run already satisfies dispatch's "verifier
// ran for this role" bookkeeping (internal/dispatch), so a second run that covers a still-missing
// required check needs to be constructed directly, the same way other fleet tests build runs the
// fake dispatcher would not otherwise produce.
func (ff *fleetFixture) insertVerifierRun(d domain.Dossier) domain.Run {
	ff.t.Helper()
	run := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunVerifier, Runtime: "fake",
		NodeID: ff.node.ID, LeaseEpoch: 1, RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, ReservedCost: 1,
		StartedAt: ff.clock.at,
	}
	check(ff.t, ff.db.Update(ff.t.Context(), func(tx store.Tx) error {
		return tx.InsertRun(ff.t.Context(), run,
			processorEvent(ff.ids, domain.EventRunQueued, domain.EntityRun, run.ID, run.DossierID, run.StartedAt))
	}))
	return run
}

func probeResultID(t *testing.T, ff *fleetFixture, dossierID domain.ID, checkID domain.ID) domain.ID {
	t.Helper()
	probes := unwrap(ff.db.tx.ProbeResults(ff.t.Context(), dossierID))(t)
	for _, p := range probes {
		if p.CheckID == checkID {
			return p.ID
		}
	}
	t.Fatalf("no probe result recorded for check %q", checkID)
	return ""
}

// TestAttemptVerificationFollowsProbeResults proves Attempt.Verification.Result is derived only
// from the probe results recorded against the attempt's delivery artifact, never from the
// worker's own success receipt (dossier goal id-7E2LOZQJHTTUQ7ZBD2ZVNSK4TA).
func TestAttemptVerificationFollowsProbeResults(t *testing.T) {
	t.Run("no probe results yet is inconclusive", func(t *testing.T) {
		ff := newFleetFixture(t)
		d, _ := twoProbeDossier(t, ff)
		equal(t, "one attempt on delivery", len(d.Attempts), 1)
		equal(t, "inconclusive before any probe result", d.Attempts[0].Verification.Result, domain.VerificationInconclusive)
		equal(t, "no evidence refs yet", len(d.Attempts[0].Verification.EvidenceRefs), 0)
	})

	t.Run("targeted pass and suite fail is a fail with both result refs", func(t *testing.T) {
		ff := newFleetFixture(t)
		d, commit := twoProbeDossier(t, ff)
		ctx := ff.t.Context()
		verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "verifier leased", verifier.Run.Role, domain.RunVerifier)
		targetedArtifact, targetedProbe := probeArtifactAndEvidence(commit.SHA256, "targeted", domain.VerificationPass)
		suiteArtifact, suiteProbe := probeArtifactAndEvidence(commit.SHA256, "suite", domain.VerificationFail)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{targetedArtifact, suiteArtifact},
			Probes:    []ProbeEvidence{targetedProbe, suiteProbe},
		}))(t)

		d = ff.dossier(d.ID)
		equal(t, "still one attempt", len(d.Attempts), 1)
		equal(t, "fail when a required probe fails", d.Attempts[0].Verification.Result, domain.VerificationFail)
		wantRefs := []string{
			string(probeResultID(t, ff, d.ID, "targeted")),
			string(probeResultID(t, ff, d.ID, "suite")),
		}
		if !slices.Equal(d.Attempts[0].Verification.EvidenceRefs, wantRefs) {
			t.Fatalf("evidence_refs = %v, want %v", d.Attempts[0].Verification.EvidenceRefs, wantRefs)
		}
	})

	t.Run("all required probes pass is a pass", func(t *testing.T) {
		ff := newFleetFixture(t)
		d, commit := twoProbeDossier(t, ff)
		ctx := ff.t.Context()
		verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		targetedArtifact, targetedProbe := probeArtifactAndEvidence(commit.SHA256, "targeted", domain.VerificationPass)
		suiteArtifact, suiteProbe := probeArtifactAndEvidence(commit.SHA256, "suite", domain.VerificationPass)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{targetedArtifact, suiteArtifact},
			Probes:    []ProbeEvidence{targetedProbe, suiteProbe},
		}))(t)

		d = ff.dossier(d.ID)
		equal(t, "pass when every required probe passes", d.Attempts[0].Verification.Result, domain.VerificationPass)
		wantRefs := []string{
			string(probeResultID(t, ff, d.ID, "targeted")),
			string(probeResultID(t, ff, d.ID, "suite")),
		}
		if !slices.Equal(d.Attempts[0].Verification.EvidenceRefs, wantRefs) {
			t.Fatalf("evidence_refs = %v, want %v", d.Attempts[0].Verification.EvidenceRefs, wantRefs)
		}
	})
}

// TestAttemptVerificationUpdatedWithLateProbeResults proves that a probe result recorded after
// the attempt was appended updates that attempt's verification, in the same transaction as the
// probe result (K3): the attempt must not keep a stale verification once the missing required
// check's result lands.
func TestAttemptVerificationUpdatedWithLateProbeResults(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := ff.t.Context()
	d, commit := twoProbeDossier(t, ff)

	verifier1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	targetedArtifact, targetedProbe := probeArtifactAndEvidence(commit.SHA256, "targeted", domain.VerificationPass)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier1.Run.ID, LeaseEpoch: verifier1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{targetedArtifact}, Probes: []ProbeEvidence{targetedProbe},
	}))(t)
	d = ff.dossier(d.ID)
	equal(t, "still inconclusive with the suite check outstanding", d.Attempts[0].Verification.Result, domain.VerificationInconclusive)

	// The suite probe's result arrives later, from a second verifier run, in its own
	// transaction: the already-appended attempt must pick it up right then.
	verifier2 := ff.insertVerifierRun(d)
	suiteArtifact, suiteProbe := probeArtifactAndEvidence(commit.SHA256, "suite", domain.VerificationFail)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier2.ID, LeaseEpoch: verifier2.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{suiteArtifact}, Probes: []ProbeEvidence{suiteProbe},
	}))(t)

	d = ff.dossier(d.ID)
	equal(t, "still a single attempt", len(d.Attempts), 1)
	equal(t, "verification updates once the late probe result lands", d.Attempts[0].Verification.Result, domain.VerificationFail)
	wantRefs := []string{
		string(probeResultID(t, ff, d.ID, "targeted")),
		string(probeResultID(t, ff, d.ID, "suite")),
	}
	if !slices.Equal(d.Attempts[0].Verification.EvidenceRefs, wantRefs) {
		t.Fatalf("evidence_refs = %v, want %v", d.Attempts[0].Verification.EvidenceRefs, wantRefs)
	}
}

// TestAttemptApproachFromReceiptOrNotReported proves the worker receipt's approach text fills
// Attempt.Approach when the worker reports one, and is recorded as "not reported" (K7), never
// as "", when the worker reports none.
func TestAttemptApproachFromReceiptOrNotReported(t *testing.T) {
	t.Run("receipt approach fills the attempt", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := ff.t.Context()
		d := ff.create()
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		commit := artifact(domain.ArtifactCommit, "approach-work")
		req := receipt(*worker.Run, commit)
		req.Approach = "  Mapped requirement 1 by X and requirement 2 by Y.  "
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
		attempts := ff.dossier(d.ID).Attempts
		equal(t, "one attempt", len(attempts), 1)
		equal(t, "approach is the trimmed receipt text", attempts[0].Approach, "Mapped requirement 1 by X and requirement 2 by Y.")
	})

	t.Run("missing receipt approach is recorded not reported", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := ff.t.Context()
		d := ff.create()
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		commit := artifact(domain.ArtifactCommit, "no-approach-work")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
		attempts := ff.dossier(d.ID).Attempts
		equal(t, "one attempt", len(attempts), 1)
		equal(t, "not reported, never empty", attempts[0].Approach, domain.AttemptApproachNotReported)
	})
}

// TestWorkerBriefAsksApproachPerRequirement proves the end-to-end rendered worker lease brief
// (the real dispatch scheduler, as in TestStandardDossierWorkerBriefCarriesMethodDirective, not
// a test fake) asks the worker to report a one-paragraph approach mapping its change to each
// numbered requirement.
func TestWorkerBriefAsksApproachPerRequirement(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)

	o := unwrap(svc.CreateObjective(ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Meet acceptance"))(t)
	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("fixture-node-token")), Runtimes: []string{"test"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"test-model"},
	}))(t)
	unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the change"}}
	unwrap(svc.CreateDossier(ctx, owner, draft))(t)

	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "worker leased", pull.Leased, true)
	equal(t, "worker role", pull.Run.Role, domain.RunWorker)

	lower := strings.ToLower(pull.Brief)
	for _, want := range []string{"approach:", "changed:", "decision:", "evidence:", "risk:"} {
		if !strings.Contains(lower, want) {
			t.Fatalf("rendered worker brief missing %q; got %q", want, pull.Brief)
		}
	}
}
