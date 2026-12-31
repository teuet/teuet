package kernel

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// deliverWork lets the queued worker deliver name, one commit for each of repos repositories.
func (ff *fleetFixture) deliverWork(name string, repos int) domain.Artifact {
	ff.t.Helper()
	worker := pullRole(ff.t, ff, domain.RunWorker)
	delivery := artifact(domain.ArtifactCommit, name)
	req := receipt(*worker.Run, delivery)
	if repos > 1 {
		commits := []domain.Artifact{artifact(domain.ArtifactCommit, name+"-1"), artifact(domain.ArtifactCommit, name+"-2")}
		var entries []domain.RepositoryDelivery
		delivery, entries = manifestOf(commits...)
		req = receipt(*worker.Run, delivery)
		req.Artifacts, req.RepoDeliveries = append([]domain.Artifact{delivery}, commits...), entries
	}
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, req))(ff.t)
	return delivery
}

// land leases the merge of the item and publishes its delivery on target as commit oid.
func (ff *fleetFixture) land(id domain.ID, target, oid string) {
	ff.t.Helper()
	landLease(ff.t, ff.svc, ff.nodeAct, pullRole(ff.t, ff, domain.RunMerge), target, oid)
}

// landLease publishes the delivery a merge was leased for on target as commit oid.
func landLease(t *testing.T, svc Service, node domain.Principal, merge PullLeaseResult, target, oid string) {
	t.Helper()
	ctx, run := t.Context(), merge.Run
	permit := unwrap(svc.CheckSideEffect(ctx, node, CheckSideEffectRequest{
		DossierID: *run.DossierID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: merge.LeaseNonce,
		IntentRev: run.IntentRev, Action: domain.ActionMerge, Target: target,
	}))(t)
	if !permit.Allowed {
		t.Fatalf("landing on %s refused: %s", target, permit.Reason)
	}
	unwrap(svc.RecordSideEffect(ctx, node, RecordSideEffectRequest{
		OpID: domain.SideEffectOpID(*run.DossierID, run.IntentRev, domain.ActionMerge, target), RunID: run.ID,
		LeaseEpoch: run.LeaseEpoch, LeaseNonce: merge.LeaseNonce, State: domain.SideEffectCommitted, ResultRef: oid,
	}))(t)
	unwrap(svc.RecordReceipt(ctx, node, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
}

// review answers the queued review of delivery.
func (ff *fleetFixture) review(delivery domain.Artifact, decision domain.Decision) {
	ff.t.Helper()
	req := dispositionReceipt(ff.t, *pullRole(ff.t, ff, domain.RunReviewer).Run, delivery.SHA256, decision)
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 "+string(decision))}
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, req))(ff.t)
}

// probe answers the queued check probe-1 of delivery.
func (ff *fleetFixture) probe(delivery domain.Artifact, result domain.VerificationResult) {
	ff.t.Helper()
	verifier := pullRole(ff.t, ff, domain.RunVerifier)
	log := artifact(domain.ArtifactLog, string(verifier.Run.ID)+" "+string(result))
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, deliveryProbeReceipt(verifier, delivery, log, result)))(ff.t)
}

func TestLandingPermitRequiresCheckedCandidate(t *testing.T) {
	ff := newFleetFixture(t)
	draft := ff.repoDraft()
	guard := requiredProbe("words")
	guard.BeforeLanding = true
	draft.Intent.Acceptance = []domain.Check{guard}
	ff.useScheduler()
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
	check(t, ff.svc.Sweep(t.Context()))
	ff.deliverWork("alice-work", 1)
	lease := pullRole(t, ff, domain.RunMerge)
	req := CheckSideEffectRequest{
		DossierID: d.ID, RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, LeaseNonce: lease.LeaseNonce,
		IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main",
	}
	permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t)
	equal(t, "preliminary permit", permit.Allowed, true)
	req.Publish = &MergeRefUpdate{RepoID: "repo-1", NewOID: landedCommit, CheckedOID: deliveredOID}
	permit = unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t)
	equal(t, "permit on a different commit", permit.Allowed, false)
	equal(t, "rejected", permit.SideEffect.State, domain.SideEffectFenceRejected)
}

// What cannot be undone or is published outside still needs its checks and review first. An
// ordinary delivery needs neither, and each is confirmed only when both are in.
func TestWhatHoldsALanding(t *testing.T) {
	const outside = "example.invalid/alice/project:main"
	for name, tc := range map[string]struct {
		prepare func(*fleetFixture, *domain.DossierDraft)
		target  string
		held    bool
	}{
		"ordinary":     {func(*fleetFixture, *domain.DossierDraft) {}, "refs/heads/main", false},
		"irreversible": {func(_ *fleetFixture, draft *domain.DossierDraft) { draft.TaskType = "deploy" }, "refs/heads/main", true},
		"external": {func(ff *fleetFixture, _ *domain.DossierDraft) {
			ff.db.tx.repositories[0].Targets = []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + outside}}
		}, outside, true},
	} {
		for _, reviewFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, review first %t", name, reviewFirst), func(t *testing.T) {
				ff := newFleetFixture(t)
				draft := ff.repoDraft()
				draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
				tc.prepare(ff, &draft)
				ff.useScheduler()
				unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
					PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, AllowedRepos: []domain.ID{"repo-1"},
					ModelCapabilities: []domain.ModelCapability{{Name: "fake-model", Tier: domain.TierStrong}}, OK: true,
				}))(t)
				d := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
				check(t, ff.svc.Sweep(t.Context()))
				delivery := ff.deliverWork("alice-work", 1)

				landing := func() bool { return slices.Contains(ff.openRunRoles(d.ID), domain.RunMerge) }
				steps := []func(){func() { ff.review(delivery, domain.DecisionApprove) }, func() { ff.probe(delivery, domain.VerificationPass) }}
				if !reviewFirst {
					slices.Reverse(steps)
				}
				equal(t, "landing at once", landing(), !tc.held)
				if !tc.held {
					ff.land(d.ID, tc.target, strings.Repeat("a", 40))
				}
				steps[0]()
				equal(t, "landing after one of both", landing(), false)
				equal(t, "state after one of both", ff.dossier(d.ID).State, domain.DossierDelivered)
				steps[1]()
				equal(t, "landing after both", landing(), tc.held)
				if !tc.held {
					equal(t, "state after both", ff.dossier(d.ID).State, domain.DossierConfirmed)
				}
			})
		}
	}
}

// A delivery without a recorded base would be compared with itself once it landed, so its checks
// come first. Its review does not hold it.
func TestDeliveryWithoutBaseLandsAfterItsChecks(t *testing.T) {
	for _, scoped := range []domain.VerificationResult{domain.VerificationFail, domain.VerificationPass} {
		t.Run(string(scoped), func(t *testing.T) {
			ff := newFleetFixture(t)
			draft := ff.repoDraft()
			draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
			ff.useScheduler()
			d := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
			check(t, ff.svc.Sweep(t.Context()))
			delivery := artifact(domain.ArtifactCommit, "alice-work")
			req := receipt(*pullRole(t, ff, domain.RunWorker).Run, delivery)
			req.DeliveryBases = nil
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)

			landing := func() bool { return slices.Contains(ff.openRunRoles(d.ID), domain.RunMerge) }
			equal(t, "landing before the checks", landing(), false)
			log := artifact(domain.ArtifactLog, "checked")
			lease := pullRole(t, ff, domain.RunVerifier)
			if strings.Contains(lease.Brief, "item_base") {
				t.Fatalf("unrecorded item base in %s", lease.Brief)
			}
			checked := deliveryProbeReceipt(lease, delivery, log, domain.VerificationPass)
			checked.Probes = append(checked.Probes, ProbeEvidence{DeliverySHA256: delivery.SHA256, CheckID: domain.ScopedCheckID,
				EvidenceSHA256: log.SHA256, Result: scoped})
			unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, checked))(t)
			passed := scoped == domain.VerificationPass
			equal(t, "landing after the checks", landing(), passed)
			if !passed {
				equal(t, "state after a regression", ff.dossier(d.ID).State, domain.DossierRunning)
				return
			}
			ff.land(d.ID, "refs/heads/main", strings.Repeat("a", 40))
			equal(t, "state before the review", ff.dossier(d.ID).State, domain.DossierDelivered)
			ff.review(delivery, domain.DecisionApprove)
			equal(t, "state after the review", ff.dossier(d.ID).State, domain.DossierConfirmed)
		})
	}
}
