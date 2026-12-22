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
)

// TestItemWithoutRepositoryIsConfirmed takes a bundle item through the real scheduler, with
// repositories registered that nobody named: a review that asks for changes, a second bundle,
// approval, checks, confirmation.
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
		KRID: kr.ID, Owner: owner.ID, Weight: domain.WeightLight, RepoTargets: []domain.RepoTarget{},
		Intent: domain.IntentDraft{Goal: "alice writes the report", Acceptance: []domain.Check{
			{ID: "check", Kind: domain.CheckProbe, Spec: "test -s result.txt", Required: true},
		}},
	}))(t)
	pull := func(role domain.RunRole) PullLeaseResult {
		t.Helper()
		lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID, OnlyRoles: []domain.RunRole{role}}))(t)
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
	if strings.Contains(worker.Brief, "Commit your work") {
		t.Fatalf("the worker is told to commit without a repository: %s", worker.Brief)
	}
	first := bundleReceipt(t, *worker.Run, "first draft")
	record(first)
	equal(t, "a delivery is always reviewed", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).Weight, domain.WeightStandard)

	// Review and checks are owed at once.
	reviewer, verifier := pull(domain.RunReviewer), pull(domain.RunVerifier)
	var brief map[string]any
	check(t, json.Unmarshal([]byte(verifier.Brief), &brief))
	equal(t, "delivery in the verifier's brief", brief["delivery_sha256"], any(string(*first.DeliverySHA256)))
	equal(t, "bundle in the verifier's brief", brief["bundle_sha256"], any(string(*first.DeliverySHA256)))
	if _, ok := brief["repo_id"]; ok {
		t.Fatalf("verifier's brief names a repository: %v", brief)
	}
	review(reviewer, *first.DeliverySHA256, domain.DecisionReject)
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
	board := unwrap(f.svc.BoardView(f.ctx))(t)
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
