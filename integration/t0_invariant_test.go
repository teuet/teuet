package integration

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// TestT0NoHumanGate is the anti-drag invariant: human involvement is always policy, so under an
// all-auto T=0 envelope an objective completes with zero human touch. If any code path waits on a
// human outside the autonomy policy, this drill fails. CI runs it as its own required job.
func TestT0NoHumanGate(t *testing.T) {
	f := newM2Fleet(t, t.TempDir())
	f.setCap(1000)

	// The T=0 envelope: every detail class acceptable, a generous irreversible budget, and
	// (below) no required human acceptance check.
	_, err := f.promotePolicy(genome.PromotePolicyRequest{
		Layer: domain.LayerPolicy, LadderRung: domain.LadderAntiPattern,
		SkipJustification: "T=0 drill widens the envelope to full delegation",
		Diff: domain.PolicyDiff{Autonomy: &domain.AutonomyPolicy{
			Envelope: domain.DelegatedEnvelope{
				AcceptableUncertainties:  []domain.UncertaintyClass{domain.UncertaintyDetailNaming, domain.UncertaintyDetailParameter},
				IrreversibleActionBudget: domain.IrreversibleBudget{MaxActions: 1000, WindowSeconds: 86400},
				IrreversibilityTolerance: domain.Irreversible,
			},
			Taxonomy: map[domain.UncertaintyClass]bool{
				domain.UncertaintyDetailNaming: true, domain.UncertaintyDetailParameter: true,
				domain.UncertaintyDirectionScope: false, domain.UncertaintyDirectionIntent: false,
			},
			Params: domain.AutonomyParams{MaxRecoveryAttempts: 2, BreakerClearSeconds: 86400},
		}},
	})
	check(t, err)

	g, _, tip := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("node-t0", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-t0", 8, true, "", nil)
	f.heartbeat(node.ID, nil)

	d := f.openDossier("Complete the objective without a human", []domain.Check{{
		ID: "probe-1", Kind: domain.CheckProbe, Spec: "true", Required: true,
	}}, []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"delivery.txt"}}}, nil)
	noHumanWait := func(step string) {
		t.Helper()
		if w := f.dossier(d.ID).WaitingOn; w == domain.WaitHuman {
			t.Fatalf("%s: dossier waits on a human", step)
		}
	}

	mergeRun, d, _ := f.deliverThroughMerge(node.ID, d, 0.05)
	noHumanWait("delivered")

	// An irreversible effect is the sharpest gate: the policy must still Proceed.
	deploy, err := f.l0.CheckSideEffect(f.ctx(), nodePrincipal(node.ID), kernel.CheckSideEffectRequest{
		DossierID: d.ID, RunID: mergeRun.ID, LeaseEpoch: mergeRun.LeaseEpoch, LeaseNonce: f.nonces[mergeRun.ID],
		IntentRev: d.Intent.Rev, Action: domain.ActionDeploy, Target: "production",
	})
	check(t, err)
	if !deploy.Allowed {
		t.Fatalf("irreversible effect held under T=0: %+v", deploy)
	}
	_, err = f.l0.RecordSideEffect(f.ctx(), nodePrincipal(node.ID), kernel.RecordSideEffectRequest{
		OpID: deploy.SideEffect.OpID, RunID: mergeRun.ID, LeaseEpoch: mergeRun.LeaseEpoch,
		LeaseNonce: f.nonces[mergeRun.ID], State: domain.SideEffectCommitted, ResultRef: "deployed",
	})
	check(t, err)

	result, err := f.runner(node.ID).Execute(f.leaseContext(mergeRun), g.root, mergeRun.ID, mergeRun.LeaseEpoch, "", mergeCandidate(d, mergeRun, tip))
	check(t, err)
	if result.State != domain.SideEffectCommitted {
		t.Fatalf("merge result: %+v", result)
	}
	f.succeed(node.ID, mergeRun, nil, nil, nil, 0)
	noHumanWait("merged")

	verifier, _ := f.pullRole(node.ID, domain.RunVerifier)
	evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "probe-1 pass")
	f.succeed(node.ID, verifier, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
		DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1",
		EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
	}}, 0)
	equal(t, "objective completed", f.dossier(d.ID).State, domain.DossierConfirmed)

	// Zero human touch: nothing held, no Ask of any kind, no held-for-human wait.
	proceeded := 0
	for _, row := range f.audit() {
		if row.Detail.HumanIntervention {
			t.Fatalf("human intervention recorded: %s %s", row.Kind, row.EntityID)
		}
		if dec := row.Detail.Decision; dec != nil {
			if dec.Disposition.Kind != domain.DispositionProceed {
				t.Fatalf("policy returned %s: %+v", dec.Disposition.Kind, dec.Disposition)
			}
			proceeded++
		}
	}
	if proceeded == 0 {
		t.Fatal("no policy decision was logged; the drill proved nothing")
	}
	equal(t, "escalation and authorization asks", len(f.asks(nil)), 0)
	if w := f.now().Waiting.Value; w != nil {
		for _, wait := range *w {
			t.Fatalf("held wait at T=0: %+v", wait)
		}
	}
	f.view(func(r store.Reader) error {
		effects, err := r.SideEffects(f.ctx(), nil)
		check(t, err)
		for _, se := range effects {
			if se.HeldPredicate != "" {
				t.Fatalf("side effect held for a human: %+v", se)
			}
		}
		return nil
	})
}
