package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

const operationPlace = "example.invalid/notes"

// operationFixture is a real scheduler with one item that operates on an external place.
type operationFixture struct {
	l3HoldFixture
	id domain.ID
}

func newOperationFixture(t *testing.T, budget int) operationFixture {
	t.Helper()
	f := operationFixture{l3HoldFixture: newL3HoldFixture(t)}
	policy := domain.AutonomyPolicy{}
	policy.Envelope.IrreversibleActionBudget = domain.IrreversibleBudget{MaxActions: budget, WindowSeconds: 3600}
	unwrap(f.svc.SetAutonomy(f.ctx, owner, policy))(t)
	f.write(t, func(c command) error {
		ev := c.event(domain.EventRepoRegistered, domain.EntityRepository, "place", nil)
		if err := c.tx.InsertRepository(c.ctx, domain.Repository{ID: "place", Rev: 1, Root: domain.ExternalRootPrefix + operationPlace, RegisteredAt: c.at}, ev); err != nil {
			return err
		}
		node := unwrap(c.tx.Node(c.ctx, f.node.ID))(t)
		node.Repos, node.Rev = []domain.ID{"place"}, node.Rev+1
		return c.tx.UpdateNode(c.ctx, node.Rev-1, node, c.event(domain.EventNodeRegistered, domain.EntityNode, node.ID, nil))
	})
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
		NodeID: f.node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"mid"}, ModelCapabilities: []domain.ModelCapability{{Name: "high", Tier: domain.TierHigh}}, AllowedRepos: []domain.ID{"place"},
	}))(t)
	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Inform readers", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Send the notes"))(t)
	f.id = unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: "place"}},
		Intent: domain.IntentDraft{Goal: "alice sends bob the notes\n" + goalOnlyMarker + "\nVerify the result.", Acceptance: []domain.Check{
			{ID: "check", Kind: domain.CheckProbe, Spec: "test -s result.txt", Required: true},
		}},
	}))(t).ID
	return f
}

func (f operationFixture) dossier(t *testing.T) domain.Dossier {
	t.Helper()
	return unwrap(f.svc.Dossier(f.ctx, f.id))(t)
}

func (f operationFixture) pull(t *testing.T, role domain.RunRole) PullLeaseResult {
	t.Helper()
	return unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, f.dossier(t), role)))(t)
}

// lease sweeps and returns the run of role that has to be queued then.
func (f operationFixture) lease(t *testing.T, role domain.RunRole) PullLeaseResult {
	t.Helper()
	check(t, f.svc.Sweep(f.ctx))
	lease := f.pull(t, role)
	if lease.Run == nil {
		t.Fatalf("no %s to lease: %+v", role, unwrap(f.svc.DossierView(f.ctx, f.id))(t).Wait)
	}
	place := operationPlace
	if role == domain.RunReviewer {
		place = "" // the evidence leaves for no place
	}
	equal(t, "place of the lease", lease.Place, place)
	return lease
}

func (f operationFixture) noWorker(t *testing.T, when string) {
	t.Helper()
	check(t, f.svc.Sweep(f.ctx))
	if lease := f.pull(t, domain.RunWorker); lease.Run != nil {
		t.Fatalf("%s: a worker was started", when)
	}
}

func (f operationFixture) permit(t *testing.T, lease PullLeaseResult) CheckSideEffectResult {
	t.Helper()
	return unwrap(f.svc.CheckSideEffect(f.ctx, f.nodeActor, CheckSideEffectRequest{
		DossierID: f.id, RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, LeaseNonce: lease.LeaseNonce,
		IntentRev: lease.Run.IntentRev, Action: domain.ActionDeploy, Target: operationPlace,
	}))(t)
}

func (f operationFixture) record(t *testing.T, req RunReceipt) {
	t.Helper()
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, req))(t)
}

// question returns the one open question of the item, which has the given kind.
func (f operationFixture) question(t *testing.T, kind domain.AskKind) domain.Ask {
	t.Helper()
	open := slices.DeleteFunc(unwrap(f.svc.DossierView(f.ctx, f.id))(t).Asks, func(a domain.Ask) bool { return a.State != domain.AskOpen })
	if len(open) != 1 || open[0].Kind != kind || open[0].Addressee != owner.ID {
		t.Fatalf("open questions = %+v, want one %s for the owner", open, kind)
	}
	equal(t, "wait", f.dossier(t).WaitingOn, domain.WaitHuman)
	return open[0]
}

func (f operationFixture) answer(t *testing.T, kind domain.AskKind, option string) {
	t.Helper()
	if kind == domain.AskIrreversibleRisk {
		clock := f.svc.(*service).clock.(*manualClock)
		clock.at = clock.at.Add(outcomeGrace)
		check(t, f.svc.Sweep(f.ctx))
	}
	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: f.question(t, kind).ID, Option: option}))(t)
}

func (f operationFixture) state(t *testing.T, want string) {
	t.Helper()
	status := unwrap(f.svc.DossierView(f.ctx, f.id))(t).Operation
	if status == nil || status.Place != operationPlace || status.State != want {
		t.Fatalf("operation = %+v, want state %s", status, want)
	}
}

func (f operationFixture) steer(t *testing.T, kind domain.SteerKind, scope domain.SteerScope, payload domain.SteerPayload) {
	t.Helper()
	rev := f.dossier(t).Rev
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{DossierID: f.id, BaseRev: &rev, Kind: kind, Scope: scope, Payload: payload}))(t)
}

func TestOperationWaitsForItsAuthorization(t *testing.T) {
	f := newOperationFixture(t, 0)
	f.state(t, "not_started")
	f.noWorker(t, "before the answer")
	f.noWorker(t, "after a second sweep")
	ask := f.question(t, domain.AskAuthorization)
	checkItemQuestion(t, f.dossier(t), ask.Question, "Allow a one-time operation on "+operationPlace)
	f.state(t, authorizationRequired)

	// deny parks the item, and resuming it asks again.
	f.answer(t, domain.AskAuthorization, "deny")
	equal(t, "denied", f.dossier(t).State, domain.DossierParked)
	f.noWorker(t, "after deny")
	f.steer(t, domain.SteerStateMutating, domain.SteerReactivate, domain.SteerPayload{})
	f.noWorker(t, "resumed")
	first := f.question(t, domain.AskAuthorization)

	// A new goal is a new operation: the old question is withdrawn.
	f.steer(t, domain.SteerStateMutating, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{
		Goal: "alice sends bob the corrected notes", Acceptance: f.dossier(t).Intent.Acceptance,
	}})
	f.noWorker(t, "new goal")
	if again := f.question(t, domain.AskAuthorization); again.RootCauseKey == first.RootCauseKey {
		t.Fatal("the new goal reuses the operation of the old one")
	}
	f.answer(t, domain.AskAuthorization, "approve")
	worker := f.lease(t, domain.RunWorker)
	if !strings.Contains(worker.Brief, "operation on "+operationPlace) || !strings.Contains(worker.Brief, "allowed once") ||
		!strings.Contains(worker.Brief, "files you leave in the given directory") {
		t.Fatalf("brief = %s", worker.Brief)
	}
	equal(t, "permission", f.permit(t, worker).Allowed, true)
	f.state(t, string(domain.SideEffectRequested))

	t.Run("budget", func(t *testing.T) {
		f := newOperationFixture(t, 1)
		equal(t, "permission", f.permit(t, f.lease(t, domain.RunWorker)).Allowed, true)
		equal(t, "questions", len(unwrap(f.svc.DossierView(f.ctx, f.id))(t).Asks), 0)
	})
}

func TestLostOperationIsNotRepeated(t *testing.T) {
	t.Parallel()
	ends := map[string]func(*testing.T, operationFixture, PullLeaseResult){
		"lease lost": func(t *testing.T, f operationFixture, _ PullLeaseResult) {
			clock := f.svc.(*service).clock.(*manualClock)
			clock.advanceWithSweeps(t, f.svc, clock.at.Add(dispatch.LeaseTTL))
		},
		"failed": func(t *testing.T, f operationFixture, l PullLeaseResult) {
			f.record(t, RunReceipt{RunID: l.Run.ID, LeaseEpoch: l.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure"})
		},
		"silent": func(t *testing.T, f operationFixture, l PullLeaseResult) {
			f.record(t, RunReceipt{RunID: l.Run.ID, LeaseEpoch: l.Run.LeaseEpoch, Outcome: domain.RunFailed,
				ErrorClass: "environment", ErrorMessage: domain.RunSilentPrefix + ": no adapter event"})
		},
		"revoked": func(t *testing.T, f operationFixture, _ PullLeaseResult) {
			f.steer(t, domain.SteerStateMutating, domain.SteerApproach, domain.SteerPayload{Approach: ptr("bob asks for another way")})
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOperationFixture(t, 5)
			worker := f.lease(t, domain.RunWorker)
			equal(t, "permission", f.permit(t, worker).Allowed, true)
			end(t, f, worker)
			f.noWorker(t, "unknown outcome")
			f.noWorker(t, "after a second sweep")
			f.state(t, string(domain.SideEffectOutcomeUnknown))

			// park keeps the question for the day the item is resumed.
			f.answer(t, domain.AskIrreversibleRisk, "park")
			equal(t, "parked", f.dossier(t).State, domain.DossierParked)
			f.steer(t, domain.SteerStateMutating, domain.SteerReactivate, domain.SteerPayload{})
			f.noWorker(t, "resumed")

			// It did not happen, so a new worker may do it.
			f.answer(t, domain.AskIrreversibleRisk, "resolved_not_applied")
			worker = f.lease(t, domain.RunWorker)
			equal(t, "second permission", f.permit(t, worker).Allowed, true)

			// It did happen, so only the evidence is missing.
			f.record(t, RunReceipt{RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure"})
			f.answer(t, domain.AskIrreversibleRisk, "resolved_committed")
			worker = f.lease(t, domain.RunWorker)
			if !strings.Contains(worker.Brief, "must not be repeated") {
				t.Fatalf("brief = %s", worker.Brief)
			}
			equal(t, "no third permission", f.permit(t, worker).Reason, "already_committed")
			f.record(t, bundleReceipt(t, *worker.Run, "evidence"))
			equal(t, "delivered", f.dossier(t).State, domain.DossierDelivered)
		})
	}
}

func TestOperationIsConfirmedByItsEvidence(t *testing.T) {
	f := newOperationFixture(t, 5)
	review := func(hash domain.Hash, decision domain.Decision) {
		t.Helper()
		lease := f.lease(t, domain.RunReviewer)
		equal(t, "review artifact", lease.ReviewArtifact, hash)
		equal(t, "commits of the lease", len(lease.DeliverySHA256s)+len(lease.BaseRefs), 0)
		req := dispositionReceipt(t, *lease.Run, hash, decision)
		req.Review.Reason = "result.txt:1 reviewed by bob"
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, string(lease.Run.ID))}
		f.record(t, req)
	}
	effect := func() domain.SideEffect {
		t.Helper()
		effects := unwrap(f.svc.DossierView(f.ctx, f.id))(t).SideEffects
		equal(t, "operations", len(effects), 1)
		return effects[0]
	}

	worker := f.lease(t, domain.RunWorker)
	first := bundleReceipt(t, *worker.Run, "sent")
	if _, err := f.svc.RecordReceipt(f.ctx, f.nodeActor, first); err == nil {
		t.Fatal("evidence without a permission was accepted")
	}
	equal(t, "permission", f.permit(t, worker).Allowed, true)
	f.record(t, first)
	equal(t, "operation", effect().State, domain.SideEffectCommitted)
	equal(t, "result", effect().ResultRef, string(*first.DeliverySHA256))
	f.state(t, string(domain.SideEffectCommitted))

	verifier := f.lease(t, domain.RunVerifier)
	f.record(t, probeReceipt(*verifier.Run, f.dossier(t), domain.VerificationPass))
	// Rework corrects the evidence of the same operation.
	review(*first.DeliverySHA256, domain.DecisionReject)
	equal(t, "changes requested", f.dossier(t).State, domain.DossierRunning)
	f.steer(t, domain.SteerStateMutating, domain.SteerApproach, domain.SteerPayload{Approach: ptr("bob adds the receipt")})
	worker = f.lease(t, domain.RunWorker)
	equal(t, "earlier evidence", worker.ReviewArtifact, *first.DeliverySHA256)
	if !strings.Contains(worker.Brief, "must not be repeated") || strings.Contains(worker.Brief, "allowed once") {
		t.Fatalf("brief = %s", worker.Brief)
	}
	equal(t, "no second permission", f.permit(t, worker).Reason, "already_committed")
	second := bundleReceipt(t, *worker.Run, "sent, with receipt")
	f.record(t, second)

	verifier = f.lease(t, domain.RunVerifier)
	f.record(t, probeReceipt(*verifier.Run, f.dossier(t), domain.VerificationPass))
	review(*second.DeliverySHA256, domain.DecisionApprove)
	view := unwrap(f.svc.DossierView(f.ctx, f.id))(t)
	equal(t, "state", view.Dossier.State, domain.DossierConfirmed)
	equal(t, "operation", effect().State, domain.SideEffectCommitted)
	for _, run := range view.Runs {
		equal(t, "merge run", run.Role == domain.RunMerge, false)
	}
}
