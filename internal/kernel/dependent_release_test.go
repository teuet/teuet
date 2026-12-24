package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestDependentStartsAfterLandingBeforeClosing(t *testing.T) {
	ff, upstream, commit := postMergeFixture(t)
	ctx := t.Context()

	equal(t, "upstream is delivered, not confirmed", upstream.State, domain.DossierDelivered)

	depDraft := ff.draft(upstream.ID)
	depDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	dep := unwrap(ff.svc.CreateDossier(ctx, owner, depDraft))(t)

	equal(t, "dependent is not waiting on deps", dep.WaitingOn, domain.WaitNone)
	check(t, ff.svc.Sweep(ctx))

	// A post-merge verifier is queued for upstream, and a worker is queued for the dependent.
	var sawVerifier, sawDependentWorker bool
	for range 3 {
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !lease.Leased {
			break
		}
		if lease.Run.DossierID != nil && *lease.Run.DossierID == upstream.ID && lease.Run.Role == domain.RunVerifier {
			sawVerifier = true
			ff.markPublished(*lease.Run, strings.Repeat("a", 40))
			evidence := artifact(domain.ArtifactLog, "post-merge-pass")
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(lease, commit, evidence, domain.VerificationPass)))(t)
		}
		if lease.Run.DossierID != nil && *lease.Run.DossierID == dep.ID && lease.Run.Role == domain.RunWorker {
			sawDependentWorker = true
		}
	}
	equal(t, "dependent worker started before upstream closed", sawDependentWorker, true)
	equal(t, "upstream post-merge verifier still ran", sawVerifier, true)
	equal(t, "upstream closed only after post-merge check passed", ff.dossier(upstream.ID).State, domain.DossierConfirmed)
}

func TestDependentReleasedOnLandingTransition(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	upDraft := ff.draft()
	upDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	upDraft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	upstream := unwrap(ff.svc.CreateDossier(ctx, owner, upDraft))(t)

	depDraft := ff.draft(upstream.ID)
	depDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	dep := unwrap(ff.svc.CreateDossier(ctx, owner, depDraft))(t)
	equal(t, "dependent waits before landing", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "alice-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/a.go:1 ok")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	ev := artifact(domain.ArtifactLog, "pre-merge-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{ev},
		Probes:    probesFor(commit, ev, domain.VerificationPass, "probe-1"),
	}))(t)
	equal(t, "still waiting before merge lands", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)

	mergeRun := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	opID := domain.SideEffectOpID(upstream.ID, upstream.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: upstream.ID, RunID: mergeRun.Run.ID, LeaseEpoch: 1, IntentRev: upstream.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: mergeRun.Run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: mergeRun.Run.ID, LeaseEpoch: 1, LeaseNonce: mergeRun.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: mergeRun.Run.ID, LeaseEpoch: mergeRun.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)

	equal(t, "upstream still delivered", ff.dossier(upstream.ID).State, domain.DossierDelivered)
	equal(t, "dependent released immediately on landing", ff.dossier(dep.ID).WaitingOn, domain.WaitNone)
}

func TestDependentNotifiedOnPostMergeFailure(t *testing.T) {
	ff, upstream, commit := postMergeFixture(t)
	ctx := t.Context()
	oid := strings.Repeat("a", 40)

	depDraft := ff.draft(upstream.ID)
	depDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	dep := unwrap(ff.svc.CreateDossier(ctx, owner, depDraft))(t)
	equal(t, "dependent released after landing", dep.WaitingOn, domain.WaitNone)

	// Fail the post-merge check twice (first is automatic flake retry, second is regression).
	for _, label := range []string{"fail-1", "fail-2"} {
		lease := ff.leasePublishedVerifier(oid)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(lease, commit, artifact(domain.ArtifactLog, label), domain.VerificationFail)))(t)
	}

	equal(t, "upstream stays delivered with regression Ask", ff.dossier(upstream.ID).State, domain.DossierDelivered)
	equal(t, "upstream waiting on human", ff.dossier(upstream.ID).WaitingOn, domain.WaitHuman)
	equal(t, "unstarted dependent returns to WaitDeps", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)

	var reasons []string
	for _, row := range ff.db.tx.events {
		if row.DossierID != nil && *row.DossierID == dep.ID && row.Kind == domain.EventRuleApplied {
			reasons = append(reasons, row.Detail.ReasonCode)
		}
	}
	want := string(domain.WakeUpstreamChanged) + ":" + string(domain.WakePostMergeFailure)
	if !slices.Contains(reasons, want) {
		t.Fatalf("dependent rule events = %v, want %q", reasons, want)
	}
}

func TestDependentWaitsForHumanAcceptance(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})

	upDraft := ff.draft()
	upDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	upDraft.Intent.Acceptance = []domain.Check{
		{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
		{ID: "human-1", Kind: domain.CheckHuman, Spec: "alice approves", Required: true},
	}
	upstream := unwrap(ff.svc.CreateDossier(ctx, owner, upDraft))(t)

	depDraft := ff.draft(upstream.ID)
	depDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	dep := unwrap(ff.svc.CreateDossier(ctx, owner, depDraft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "human-gated-work")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/a.go:1 ok")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	ev := artifact(domain.ArtifactLog, "pre-merge-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{ev},
		Probes:    probesFor(commit, ev, domain.VerificationPass, "probe-1"),
	}))(t)

	mergeRun := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	opID := domain.SideEffectOpID(upstream.ID, upstream.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: upstream.ID, RunID: mergeRun.Run.ID, LeaseEpoch: 1, IntentRev: upstream.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: mergeRun.Run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: mergeRun.Run.ID, LeaseEpoch: 1, LeaseNonce: mergeRun.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: mergeRun.Run.ID, LeaseEpoch: mergeRun.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)

	// Human acceptance is required, so landing must NOT release the dependent.
	equal(t, "dependent still waits on deps", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)
	view := unwrap(ff.svc.DossierView(ctx, dep.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Ref != upstream.ID || view.Wait.Detail.Token != string(domain.DossierDelivered) {
		t.Fatalf("wait = %+v, want dependency %s delivered", view.Wait, upstream.ID)
	}

	// Pass post-merge check and record human approval -> closes upstream and releases dependent.
	postLease := ff.leasePublishedVerifier(strings.Repeat("a", 40))
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(postLease, commit, artifact(domain.ArtifactLog, "post-pass"), domain.VerificationPass)))(t)
	equal(t, "still waiting before human approval", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)

	unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(ff.dossier(upstream.ID), "alice-approve", domain.DecisionApprove)))(t)
	equal(t, "upstream confirmed", ff.dossier(upstream.ID).State, domain.DossierConfirmed)
	equal(t, "dependent released at closing", ff.dossier(dep.ID).WaitingOn, domain.WaitNone)
}

func TestDependentWaitsForTwoRepositoriesAndExternalPublication(t *testing.T) {
	t.Run("two repositories", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		ff.db.tx.repositories = append(ff.db.tx.repositories,
			domain.Repository{ID: "repo-1"},
			domain.Repository{ID: "repo-2"},
		)
		upDraft := ff.draft()
		upDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}
		upDraft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
		upstream := unwrap(ff.svc.CreateDossier(ctx, owner, upDraft))(t)

		depDraft := ff.draft(upstream.ID)
		depDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		dep := unwrap(ff.svc.CreateDossier(ctx, owner, depDraft))(t)

		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		c1 := artifact(domain.ArtifactCommit, "repo1-commit")
		c2 := artifact(domain.ArtifactCommit, "repo2-commit")
		manifest, repos := manifestOf(c1, c2)
		req := receipt(*worker.Run, manifest)
		req.Artifacts = []domain.Artifact{manifest, c1, c2}
		req.RepoDeliveries = repos
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

		review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "1-repo/a.go:1 ok")},
			Review:    &ReviewDisposition{ArtifactSHA256: manifest.SHA256, Decision: domain.DecisionApprove},
		}))(t)

		verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		ev := artifact(domain.ArtifactLog, "pre-merge-pass")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{ev},
			Probes:    probesFor(manifest, ev, domain.VerificationPass, "probe-1"),
		}))(t)

		// Land repo-1 only (1 of 2): incomplete publication must NOT release dependent.
		m1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		target1 := "repo-1:refs/heads/main"
		op1 := domain.SideEffectOpID(upstream.ID, upstream.Intent.Rev, domain.ActionMerge, target1)
		put(&ff.db.tx.sideEffects, op1, domain.SideEffect{
			OpID: op1, DossierID: upstream.ID, RunID: m1.Run.ID, LeaseEpoch: 1, IntentRev: upstream.Intent.Rev,
			Action: domain.ActionMerge, Target: target1, State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: m1.Run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: op1, RunID: m1.Run.ID, LeaseEpoch: 1, LeaseNonce: m1.LeaseNonce,
			State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
		}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: m1.Run.ID, LeaseEpoch: m1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}))(t)

		equal(t, "incomplete two-repo publication still holds dependent", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)

		// Land repo-2 (2 of 2): complete local publication releases dependent before post-merge check closes upstream.
		m2 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		target2 := "repo-2:refs/heads/main"
		op2 := domain.SideEffectOpID(upstream.ID, upstream.Intent.Rev, domain.ActionMerge, target2)
		put(&ff.db.tx.sideEffects, op2, domain.SideEffect{
			OpID: op2, DossierID: upstream.ID, RunID: m2.Run.ID, LeaseEpoch: 1, IntentRev: upstream.Intent.Rev,
			Action: domain.ActionMerge, Target: target2, State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: m2.Run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: op2, RunID: m2.Run.ID, LeaseEpoch: 1, LeaseNonce: m2.LeaseNonce,
			State: domain.SideEffectCommitted, ResultRef: strings.Repeat("b", 40),
		}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: m2.Run.ID, LeaseEpoch: m2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}))(t)

		equal(t, "upstream still delivered awaiting post-merge check", ff.dossier(upstream.ID).State, domain.DossierDelivered)
		equal(t, "complete two-repo publication releases dependent", ff.dossier(dep.ID).WaitingOn, domain.WaitNone)
	})

	t.Run("external publication", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{
			ID: "repo-ext",
			Targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main", PublishTo: "gh=example.invalid/alice/repo:main"},
			},
		})
		upDraft := ff.draft()
		upDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-ext"}}
		upDraft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
		upstream := unwrap(ff.svc.CreateDossier(ctx, owner, upDraft))(t)

		depDraft := ff.draft(upstream.ID)
		depDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-ext"}}
		dep := unwrap(ff.svc.CreateDossier(ctx, owner, depDraft))(t)

		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		commit := artifact(domain.ArtifactCommit, "ext-work")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

		review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/a.go:1 ok")},
			Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
		}))(t)

		verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		ev := artifact(domain.ArtifactLog, "pre-merge-pass")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{ev},
			Probes:    probesFor(commit, ev, domain.VerificationPass, "probe-1"),
		}))(t)

		mergeRun := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		extTarget := "gh=example.invalid/alice/repo:main"
		opID := domain.SideEffectOpID(upstream.ID, upstream.Intent.Rev, domain.ActionMerge, extTarget)
		put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
			OpID: opID, DossierID: upstream.ID, RunID: mergeRun.Run.ID, LeaseEpoch: 1, IntentRev: upstream.Intent.Rev,
			Action: domain.ActionMerge, Target: extTarget, State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: mergeRun.Run.LeaseNonceHash, NodeID: ff.node.ID,
		})
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: opID, RunID: mergeRun.Run.ID, LeaseEpoch: 1, LeaseNonce: mergeRun.LeaseNonce,
			State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
		}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: mergeRun.Run.ID, LeaseEpoch: mergeRun.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}))(t)

		// External publication releases dependents only at closing.
		equal(t, "external publication still holds dependent", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)
	})
}

func TestDependentWaitReasonOmitsLandedUpstream(t *testing.T) {
	ff, landed, _ := postMergeFixture(t)
	ctx := t.Context()

	openDraft := ff.draft()
	openDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	unstarted := unwrap(ff.svc.CreateDossier(ctx, owner, openDraft))(t)

	// B depends on both the landed item (still delivered) and an open item.
	bothDraft := ff.draft(landed.ID, unstarted.ID)
	bothDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	both := unwrap(ff.svc.CreateDossier(ctx, owner, bothDraft))(t)

	// C depends only on the landed item.
	onlyLandedDraft := ff.draft(landed.ID)
	onlyLandedDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	onlyLanded := unwrap(ff.svc.CreateDossier(ctx, owner, onlyLandedDraft))(t)

	// DossierView for B must name the unstarted item, not the landed one.
	view := unwrap(ff.svc.DossierView(ctx, both.ID))(t)
	if view.Wait == nil || view.Wait.WaitingOn != domain.WaitDeps || view.Wait.Detail == nil || view.Wait.Detail.Ref != unstarted.ID {
		t.Fatalf("both wait = %+v, want dependency %s", view.Wait, unstarted.ID)
	}

	// DossierView for C must show no dependency wait.
	onlyView := unwrap(ff.svc.DossierView(ctx, onlyLanded.ID))(t)
	if onlyView.Wait != nil {
		t.Fatalf("onlyLanded wait = %+v, want nil", onlyView.Wait)
	}

	// Now view Status and Goals DAG must omit the landed upstream from blockers.
	now := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	for _, line := range now.Status {
		if line.DossierID == both.ID {
			if len(line.WaitsFor) != 1 || line.WaitsFor[0].DossierID != unstarted.ID {
				t.Fatalf("status WaitsFor for both = %+v, want only %s", line.WaitsFor, unstarted.ID)
			}
		}
		if line.DossierID == onlyLanded.ID && len(line.WaitsFor) != 0 {
			t.Fatalf("status WaitsFor for onlyLanded = %+v, want empty", line.WaitsFor)
		}
	}
	goals := unwrap(ff.svc.GoalsView(ctx))(t)
	for _, node := range goals.DAG {
		if node.DossierID == both.ID && !slices.Equal(node.BlockedBy, []domain.ID{unstarted.ID}) {
			t.Fatalf("goals BlockedBy for both = %v, want [%s]", node.BlockedBy, unstarted.ID)
		}
		if node.DossierID == onlyLanded.ID && len(node.BlockedBy) != 0 {
			t.Fatalf("goals BlockedBy for onlyLanded = %v, want empty", node.BlockedBy)
		}
	}
}
