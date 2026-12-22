package kernel

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// postMergeFixture builds a repo-targeted, standard-weight dossier with one required probe
// check, carries it through worker delivery, review, a passing pre-merge verifier, and a
// committed merge, and returns the dossier and the delivered commit's hash. VerifierBeforeMerge
// is true throughout (SPEC §3.4), so every required probe check from here on is judged against
// the published (post-merge) verifier only.
func postMergeFixture(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	return postMergeFixtureChecks(t, "probe-1")
}

// postMergeFixtureChecks is postMergeFixture with one required probe check per id.
func postMergeFixtureChecks(t *testing.T, ids ...domain.ID) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	for _, id := range ids {
		draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{ID: id, Kind: domain.CheckProbe, Spec: "go test ./...", Required: true})
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "post-merge-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "reviewer leased before the pre-merge verifier", review.Run.Role, domain.RunReviewer)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	verifier1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "pre-merge verifier gates the merge", verifier1.Run.Role, domain.RunVerifier)
	evidence1 := artifact(domain.ArtifactLog, "pre-merge-probe-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier1.Run.ID, LeaseEpoch: verifier1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence1},
		Probes:    probesFor(commit, evidence1, domain.VerificationPass, ids...),
	}))(t)

	merge := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "merge leased once the probe passes", merge.Run.Role, domain.RunMerge)
	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: d.ID, RunID: merge.Run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: merge.Run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: merge.Run.ID, LeaseEpoch: 1, LeaseNonce: merge.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)

	return ff, ff.dossier(d.ID), commit
}

// markPublished patches run's most recent lease event with the verifier_published_oid marker
// the real scheduler (internal/dispatch) sets when it leases a verifier against the already
// published commit; the fake test dispatch used here does not.
func (ff *fleetFixture) markPublished(run domain.Run, oid string) {
	ff.t.Helper()
	encoded, err := json.Marshal(oid)
	check(ff.t, err)
	for i := len(ff.db.tx.events) - 1; i >= 0; i-- {
		ev := ff.db.tx.events[i]
		if ev.Kind == domain.EventRunLeased && ev.EntityID == run.ID {
			ff.db.tx.events[i].Detail.Changes = append(ff.db.tx.events[i].Detail.Changes,
				domain.FieldChange{Field: "verifier_published_oid", After: encoded})
			return
		}
	}
	ff.t.Fatalf("no run_leased event found for run %s", run.ID)
}

func (ff *fleetFixture) leasePublishedVerifier(oid string) PullLeaseResult {
	ff.t.Helper()
	ctx := ff.t.Context()
	lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(ff.t)
	equal(ff.t, "a post-merge verifier is queued", lease.Run.Role, domain.RunVerifier)
	ff.markPublished(*lease.Run, oid)
	return lease
}

func probesFor(commit, evidence domain.Artifact, result domain.VerificationResult, ids ...domain.ID) []ProbeEvidence {
	var probes []ProbeEvidence
	for _, id := range ids {
		probes = append(probes, ProbeEvidence{DeliverySHA256: commit.SHA256, CheckID: id, EvidenceSHA256: evidence.SHA256, Result: result})
	}
	return probes
}

func publishedProbeReceipt(lease PullLeaseResult, commit, evidence domain.Artifact, result domain.VerificationResult) RunReceipt {
	return RunReceipt{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{
			DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: evidence.SHA256, Result: result,
		}},
	}
}

// A post-merge probe that fails twice in a row never sends the merged delivery back to rework:
// L0 retries once (the flake check), and a second failure is recorded as a regression for L3
// while the item stays delivered.
func TestPostMergeProbeFailureRetriesOnceThenRecordsRegression(t *testing.T) {
	ff, d, commit := postMergeFixture(t)
	ctx := ff.t.Context()
	oid := strings.Repeat("a", 40)

	first := ff.leasePublishedVerifier(oid)
	ev1 := artifact(domain.ArtifactLog, "post-merge-probe-fail-1")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(first, commit, ev1, domain.VerificationFail)))(t)

	d = ff.dossier(d.ID)
	equal(t, "first post-merge failure does not rework", d.State, domain.DossierDelivered)

	retryRuns := 0
	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunVerifier && run.IntentRev == d.Intent.Rev && run.EndedAt == nil {
			retryRuns++
		}
	}
	equal(t, "exactly one retry verifier queued", retryRuns, 1)

	second := ff.leasePublishedVerifier(oid)
	ev2 := artifact(domain.ArtifactLog, "post-merge-probe-fail-2")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(second, commit, ev2, domain.VerificationFail)))(t)

	d = ff.dossier(d.ID)
	equal(t, "second post-merge failure in a row still keeps the item delivered", d.State, domain.DossierDelivered)
	equal(t, "no further rework worker", d.WaitingOn != domain.WaitL3, true)

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	var regression *domain.Ask
	for i, ask := range asks {
		if strings.HasPrefix(ask.RootCauseKey, "post_merge_regression:") {
			regression = &asks[i]
		}
	}
	if regression == nil {
		t.Fatalf("expected a post-merge regression ask, got %+v", asks)
	}
	equal(t, "regression ask lets L3 decide on a fix-forward item", regression.Kind, domain.AskProductTradeoff)
	equal(t, "regression ask is open", regression.State, domain.AskOpen)

	// A third verifier attempt is not scheduled once the regression is recorded.
	retryRuns = 0
	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunVerifier && run.IntentRev == d.Intent.Rev && run.EndedAt == nil {
			retryRuns++
		}
	}
	equal(t, "no third verifier queued after the regression is recorded", retryRuns, 0)
}

// A post-merge probe that fails once and then passes on retry (a flake) proceeds to
// confirmation normally, and both probe receipts are kept in the ledger.
func TestPostMergeProbeFlakePassesOnRerun(t *testing.T) {
	ff, d, commit := postMergeFixture(t)
	ctx := ff.t.Context()
	oid := strings.Repeat("a", 40)

	first := ff.leasePublishedVerifier(oid)
	evFail := artifact(domain.ArtifactLog, "post-merge-probe-fail")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(first, commit, evFail, domain.VerificationFail)))(t)

	d = ff.dossier(d.ID)
	equal(t, "flake does not rework", d.State, domain.DossierDelivered)

	second := ff.leasePublishedVerifier(oid)
	evPass := artifact(domain.ArtifactLog, "post-merge-probe-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(second, commit, evPass, domain.VerificationPass)))(t)

	d = ff.dossier(d.ID)
	equal(t, "a flake that passes on retry proceeds to confirmation", d.State, domain.DossierConfirmed)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if len(view.CurrentProbes) != 1 || view.CurrentProbes[0].RunID != second.Run.ID || view.CurrentProbes[0].Result != domain.VerificationPass {
		t.Fatalf("current probes must show the passing published checkout: %+v", view.CurrentProbes)
	}

	probes := unwrap(ff.db.tx.ProbeResults(ctx, d.ID))(t)
	postMergeRuns := map[domain.ID]bool{first.Run.ID: true, second.Run.ID: true}
	n := 0
	for _, p := range probes {
		if p.CheckID == "probe-1" && p.DeliverySHA256 == commit.SHA256 && postMergeRuns[p.RunID] {
			n++
		}
	}
	equal(t, "both the post-merge failing and passing probe receipts are recorded", n, 2)

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	for _, ask := range asks {
		if strings.HasPrefix(ask.RootCauseKey, "post_merge_regression:") {
			t.Fatalf("a flake that recovers must not open a regression ask: %+v", ask)
		}
	}
}

// A dossier an older build sent back to rework for a post-merge probe failure, even though its
// latest delivery already merged and was reviewed, with no open Ask outstanding, is an invariant
// violation that the next sweep repairs.
func TestSweepReturnsMergedRunningDossierToDelivered(t *testing.T) {
	ff, d, _ := postMergeFixture(t)
	ctx := ff.t.Context()

	// Simulate the pre-fix bug: a post-merge probe failure sent the already-merged, already-
	// reviewed delivery back into rework, parked waiting on L3.
	stuck := d
	stuck.State, stuck.WaitingOn = domain.DossierRunning, domain.WaitL3
	put(&ff.db.tx.dossiers, d.ID, stuck)

	check(t, ff.svc.Sweep(ctx))

	after := ff.dossier(d.ID)
	if after.State == domain.DossierRunning {
		t.Fatalf("sweep left the merged delivery stuck in rework: %+v", after)
	}
	equal(t, "no longer waiting on l3", after.WaitingOn == domain.WaitL3, false)
}
