package kernel

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/testutil"
)

// TestItemWithoutRepositoryIsConfirmed takes a bundle item through the real scheduler, with
// repositories registered that nobody named: a review that asks for changes, a second bundle,
// checks, approval, confirmation.
func TestItemWithoutRepositoryIsConfirmed(t *testing.T) {
	f := newL3HoldFixture(t)
	f.write(t, func(c command) error {
		for _, id := range []domain.ID{"repo-1", "repo-2"} {
			ev := c.event(domain.EventRepoRegistered, domain.EntityRepository, id, nil)
			if err := c.tx.InsertRepository(c.ctx, domain.Repository{ID: id, Rev: 1, Root: "/fixture/" + string(id), RegisteredAt: c.at}, ev); err != nil {
				return err
			}
		}
		return nil
	})
	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Inform readers", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Publish the report"))(t)
	d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{},
		Intent: domain.IntentDraft{Goal: "alice writes the report", Acceptance: []domain.Check{
			{ID: "check", Kind: domain.CheckProbe, Spec: "test -s result.txt", Required: true},
		}},
	}))(t)
	pull := func(role domain.RunRole) PullLeaseResult {
		t.Helper()
		lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, unwrap(f.svc.Dossier(f.ctx, d.ID))(t), role)))(t)
		if lease.Run == nil {
			t.Fatalf("no %s to lease: %+v", role, unwrap(f.svc.Dossier(f.ctx, d.ID))(t))
		}
		equal(t, "repositories of the lease", len(lease.RepoIDs)+len(lease.BaseRefs)+len(lease.DeliverySHA256s), 0)
		return lease
	}
	record := func(req RunReceipt) {
		t.Helper()
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, req))(t)
	}
	review := func(lease PullLeaseResult, hash domain.Hash, decision domain.Decision) {
		t.Helper()
		equal(t, "review artifact", lease.ReviewArtifact, hash)
		if !slices.Equal(lease.ChangedPaths, []string{"result.txt"}) {
			t.Fatalf("changed paths = %v", lease.ChangedPaths)
		}
		req := dispositionReceipt(t, *lease.Run, hash, decision)
		req.Review.Reason = "result.txt:1 reviewed by bob"
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, string(lease.Run.ID))}
		record(req)
	}

	check(t, f.svc.Sweep(f.ctx))
	worker := pull(domain.RunWorker)
	if strings.Contains(worker.Brief, "The node delivers the files") {
		t.Fatalf("the worker is told to commit without a repository: %s", worker.Brief)
	}
	first := bundleReceipt(t, *worker.Run, "first draft")
	record(first)

	verifier := pull(domain.RunVerifier)
	var brief map[string]any
	check(t, json.Unmarshal([]byte(verifier.Brief), &brief))
	equal(t, "delivery in the verifier's brief", brief["delivery_sha256"], any(string(*first.DeliverySHA256)))
	equal(t, "bundle in the verifier's brief", brief["bundle_sha256"], any(string(*first.DeliverySHA256)))
	if _, ok := brief["repo_id"]; ok {
		t.Fatalf("verifier's brief names a repository: %v", brief)
	}
	record(probeReceipt(*verifier.Run, unwrap(f.svc.Dossier(f.ctx, d.ID))(t), domain.VerificationPass))
	review(pull(domain.RunReviewer), *first.DeliverySHA256, domain.DecisionReject)
	reworked := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "changes requested", reworked.State, domain.DossierRunning)

	approach := "bob adds the missing numbers"
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &reworked.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: &approach},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	worker = pull(domain.RunWorker)
	if _, err := f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, *worker.Run, "first draft")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the rejected bundle again: err = %v, want ErrInvalid", err)
	}
	second := bundleReceipt(t, *worker.Run, "second draft")
	record(second)

	verifier = pull(domain.RunVerifier)
	record(probeReceipt(*verifier.Run, unwrap(f.svc.Dossier(f.ctx, d.ID))(t), domain.VerificationPass))
	equal(t, "the second bundle needs its own review", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).State, domain.DossierDelivered)
	review(pull(domain.RunReviewer), *second.DeliverySHA256, domain.DecisionApprove)

	view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	equal(t, "state", view.Dossier.State, domain.DossierConfirmed)
	equal(t, "basis", *view.Dossier.ConfirmBasis, domain.ConfirmProbe)
	equal(t, "no target", view.NoTarget, true)
	equal(t, "questions", len(view.Asks), 0)
	for _, run := range view.Runs {
		equal(t, "merge run", run.Role == domain.RunMerge, false)
	}
	for _, a := range view.Artifacts {
		equal(t, "commit artifact", a.Type == domain.ArtifactCommit, false)
	}
	board := unwrap(f.svc.BoardView(f.ctx, owner.ID))(t)
	for _, step := range board.Lanes[0].KeyResults[0].Rows[0].Pipeline {
		equal(t, "merge stage", step.Stage == domain.StageMerge, false)
	}
}

func TestBundleReceiptIsChecked(t *testing.T) {
	commit := artifact(domain.ArtifactCommit, "work")
	for _, tc := range []struct {
		name    string
		targets []domain.RepoTarget
		change  func(*fixture, *RunReceipt)
		want    error
	}{
		{"wrong manifest", nil, func(_ *fixture, r *RunReceipt) { r.BundleFiles[0].Path = "other.txt" }, ErrInvalid},
		{"no file list", nil, func(_ *fixture, r *RunReceipt) { r.BundleFiles = nil }, ErrInvalid},
		{"missing file", nil, func(_ *fixture, r *RunReceipt) { r.Artifacts = r.Artifacts[:1] }, ErrInvalid},
		{"old lease epoch", nil, func(_ *fixture, r *RunReceipt) { r.LeaseEpoch++ }, ErrStaleEpoch},
		{"expired lease", nil, func(f *fixture, r *RunReceipt) {
			run := f.db.tx.runs[r.RunID]
			run.LeaseExpiresAt = ptr(f.clock.at.Add(-time.Second))
			f.db.tx.runs[r.RunID] = run
		}, ErrStaleEpoch},
		{"commit without a repository", nil, func(_ *fixture, r *RunReceipt) {
			r.Artifacts, r.BundleFiles, r.DeliverySHA256 = []domain.Artifact{commit}, nil, &commit.SHA256
		}, ErrInvalid},
		{"commit with a file list", []domain.RepoTarget{{RepoID: "repo-1"}}, func(_ *fixture, r *RunReceipt) {
			r.Artifacts, r.DeliverySHA256 = append(r.Artifacts, commit), &commit.SHA256
		}, ErrInvalid},
		{"bundle for a repository", []domain.RepoTarget{{RepoID: "repo-1"}}, func(*fixture, *RunReceipt) {}, ErrInvalid},
		{"valid", nil, func(*fixture, *RunReceipt) {}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			draft := f.draft()
			if len(tc.targets) != 0 {
				f.db.tx.repositories = []domain.Repository{{ID: "repo-1"}}
			}
			draft.RepoTargets = tc.targets
			d := unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t)
			run := f.start(d, domain.RunWorker)
			req := bundleReceipt(t, run, "work")
			tc.change(f, &req)
			_, err := f.svc.RecordReceipt(t.Context(), actorFor(run), req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			equal(t, "delivered", f.dossier(d.ID).Delivery != nil, tc.want == nil)
		})
	}
}

func TestForgottenRepositoryIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.db.tx.repositories = []domain.Repository{{ID: "repo-1"}, {ID: "repo-2"}}
	_, err := f.svc.CreateDossier(ctx, owner, f.draft())
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "--repo-target") || !strings.Contains(err.Error(), "--no-repo") {
		t.Fatalf("absent list: err = %v, want both ways out", err)
	}

	// The explicit empty list survives the wire.
	draft := f.draft()
	draft.RepoTargets = []domain.RepoTarget{}
	raw := unwrap(json.Marshal(draft))(t)
	var decoded domain.DossierDraft
	check(t, json.Unmarshal(raw, &decoded))
	d := unwrap(f.svc.CreateDossier(ctx, owner, decoded))(t)
	equal(t, "targets", len(d.RepoTargets), 0)
	equal(t, "no target", unwrap(f.svc.DossierView(ctx, d.ID))(t).NoTarget, true)

	for _, c := range []domain.Check{
		{ID: "base", Kind: domain.CheckProbe, Spec: "test -s result.txt", Required: true, FailOnBase: true},
		{ID: "mutation", Kind: domain.CheckMutation, Spec: "{}", Required: true},
	} {
		draft.Intent.Acceptance = []domain.Check{c}
		if _, err := f.svc.CreateDossier(ctx, owner, draft); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "single repository") {
			t.Fatalf("%s check: err = %v, want a refusal for the missing base", c.ID, err)
		}
	}
}

// TestNodeReadsArtifactsOfItsLeases: a live lease on the item opens its artifacts, nothing else does.
func TestNodeReadsArtifactsOfItsLeases(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.deliver(f.create())
	hash := d.Delivery.ArtifactSHA256
	f.svc.(*service).cfg.CAS = teamCAS{body: []byte("stored bytes")}
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	refused := func(name string, actor domain.Principal, hash domain.Hash) {
		t.Helper()
		if _, err := f.svc.NodeArtifact(ctx, actor, hash); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: err = %v, want ErrForbidden", name, err)
		}
	}
	refused("ended lease", node, hash)
	run := f.start(d, domain.RunReviewer)
	run.LeaseExpiresAt = ptr(f.clock.at.Add(time.Minute))
	f.db.tx.runs[run.ID] = run
	equal(t, "content", string(unwrap(f.svc.NodeArtifact(ctx, node, hash))(t)), "stored bytes")
	refused("other node", domain.Principal{ID: "node-bob", Kind: domain.PrincipalNode}, hash)
	refused("human", owner, hash)
	refused("unlinked artifact", node, domain.SHA256Hex([]byte("other")))
	f.clock.at = f.clock.at.Add(time.Minute)
	refused("expired lease", node, hash)
}

// TestRestoredBundleIsAccepted: bob breaks the published files outside, the review rejects that,
// and the worker writes the approved files of alice back.
func TestRestoredBundleIsAccepted(t *testing.T) {
	f := newL3HoldFixture(t)
	f.svc.(*service).cfg.Audit = testutil.QuietAudit{Engine: f.svc.(*service).cfg.Audit}
	const target = "example.invalid/alice/notes"
	f.write(t, func(c command) error {
		return c.tx.InsertRepository(c.ctx, domain.Repository{
			ID: "repo-1", Rev: 1, Root: "external:notes", RegisteredAt: c.at, Targets: []domain.PublicationTarget{{PublishTo: "fake=" + target}},
		}, c.event(domain.EventRepoRegistered, domain.EntityRepository, "repo-1", nil))
	})
	unwrap(f.svc.SyncNodeDeclaration(f.ctx, f.nodeActor, SyncNodeDeclarationRequest{
		NodeID: f.node.ID, Runtimes: []string{"test"}, Repos: []domain.ID{"repo-1"},
	}))(t)
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
		NodeID: f.node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"test-model"}, AllowedRepos: []domain.ID{"repo-1"},
	}))(t)
	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Inform readers", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Publish the notes"))(t)
	d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}}, Intent: domain.IntentDraft{Goal: "alice writes to bob"},
	}))(t)
	item := func() domain.Dossier { return unwrap(f.svc.Dossier(f.ctx, d.ID))(t) }
	pull := func(role domain.RunRole) PullLeaseResult {
		t.Helper()
		check(t, f.svc.Sweep(f.ctx))
		lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, item(), role)))(t)
		if lease.Run == nil || lease.Run.Role != role {
			t.Fatalf("want %s, got %+v", role, lease.Run)
		}
		return lease
	}
	review := func(decision domain.Decision) {
		t.Helper()
		run := *pull(domain.RunReviewer).Run
		req := dispositionReceipt(t, run, item().Delivery.ArtifactSHA256, decision)
		req.Review.Reason = "result.txt:1 read"
		req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, string(run.ID))}
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, req))(t)
	}
	publish := func(target string) ResolveSideEffectRequest {
		t.Helper()
		lease := pull(domain.RunMerge)
		run, op := lease.Run, domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
		permit := unwrap(f.svc.CheckSideEffect(f.ctx, f.nodeActor, CheckSideEffectRequest{
			OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: lease.LeaseNonce,
			IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
		}))(t)
		equal(t, "publication refused because of", permit.Reason, "")
		unwrap(f.svc.RecordSideEffect(f.ctx, f.nodeActor, RecordSideEffectRequest{
			OpID: op, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: lease.LeaseNonce, State: domain.SideEffectSubmitted, ResultRef: "change",
		}))(t)
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
		return ResolveSideEffectRequest{OpID: op, RunID: run.ID, State: domain.SideEffectCommitted, ResultRef: "version"}
	}
	rework := func() domain.Run {
		t.Helper()
		approach := "the worker follows the review"
		current := item()
		equal(t, "item after a rejection", current.State, domain.DossierRunning)
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &current.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			Payload: domain.SteerPayload{Approach: &approach},
		}))(t)
		return *pull(domain.RunWorker).Run
	}

	original := bundleReceipt(t, *pull(domain.RunWorker).Run, "alice's text")
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, original))(t)
	review(domain.DecisionApprove)
	landed := publish(target)
	artifacts, files := testutil.Bundle(t, "bob's broken text")
	landed.ObservedArtifact, landed.ObservedFiles, landed.BundleFiles = &artifacts[0], artifacts[1:], files
	unwrap(f.svc.ResolveSideEffect(f.ctx, f.nodeActor, landed))(t)
	equal(t, "delivery found outside", item().Delivery.ArtifactSHA256, artifacts[0].SHA256)
	landed.ObservedArtifact, landed.ObservedFiles, landed.BundleFiles = nil, nil, nil
	unwrap(f.svc.ResolveSideEffect(f.ctx, f.nodeActor, landed))(t)
	review(domain.DecisionReject)

	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, rework(), "alice's text")))(t)
	equal(t, "restored delivery", item().Delivery.ArtifactSHA256, *original.DeliverySHA256)
	equal(t, "item", item().State, domain.DossierDelivered)
	review(domain.DecisionApprove)
	equal(t, "wait before publishing", item().WaitingOn, domain.WaitNone)
	restored := publish(target + "@" + string(*original.DeliverySHA256))
	equal(t, "wait for the open change", item().WaitingOn, domain.WaitExternal)
	unwrap(f.svc.ResolveSideEffect(f.ctx, f.nodeActor, restored))(t)
	wait := unwrap(f.svc.DossierView(f.ctx, d.ID))(t).Wait
	if wait == nil || wait.WaitingOn != domain.WaitHuman || wait.Detail == nil || wait.Detail.Token != domain.ApprovalWait {
		t.Fatalf("wait of a published item without a check = %+v", wait)
	}
	unwrap(f.svc.RecordVerdict(f.ctx, owner, verdict(item(), "approve", domain.DecisionApprove)))(t)
	equal(t, "item after publishing the restored files", item().State, domain.DossierConfirmed)
}

// TestReplacedBundleNeedsApproval: a bundle that another one replaced returns only when it was
// approved and never rejected.
func TestReplacedBundleNeedsApproval(t *testing.T) {
	for name, tc := range map[string]struct {
		decisions []domain.Decision
		want      error
	}{
		"never reviewed":         {nil, ErrInvalid},
		"rejected":               {[]domain.Decision{domain.DecisionReject}, ErrInvalid},
		"approved":               {[]domain.Decision{domain.DecisionApprove}, nil},
		"approved, now rejected": {[]domain.Decision{domain.DecisionApprove, domain.DecisionReject}, ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			d := riskDelivered(t, f, f.riskDraft("alice writes to bob", "", nil, true)) // delivers "change"
			for _, decision := range tc.decisions {
				unwrap(f.svc.RecordVerdict(t.Context(), owner, verdict(d, string(decision), decision)))(t)
			}
			deliver := func(content string) error {
				run := f.start(f.dossier(d.ID), domain.RunWorker)
				_, err := f.svc.RecordReceipt(t.Context(), actorFor(run), bundleReceipt(t, run, content))
				return err
			}
			if err := deliver("change"); !errors.Is(err, ErrInvalid) {
				t.Fatalf("the current bundle again: err = %v, want ErrInvalid", err)
			}
			check(t, deliver("another change"))
			if err := deliver("change"); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
