package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

// TestSubmittedChange follows one external change through L0 alone: the wait, who may report
// it, the deadline, and the withdrawal after a cancel.
func TestSubmittedChange(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	const target = "example.invalid/alice/project:main"
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Rev: 1, Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + target}}}}
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	commit := artifact(domain.ArtifactCommit, "alice's delivery")
	d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: commit.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	put(&ff.db.tx.dossiers, d.ID, d)
	run := domain.Run{
		ID: "merge-1", DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID, LeaseEpoch: 1,
		LeaseNonceHash: dispatch.LeaseNonceHash("nonce"), IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, run.ID, run)
	leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID, ff.clock.at)
	leased.Detail.ArtifactHashes = []domain.Hash{commit.SHA256}
	check(t, ff.db.tx.AppendEvent(ctx, leased))
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{
		OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
		Irreversible: true, State: domain.SideEffectRequested, RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at,
		LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: op, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: "nonce", State: domain.SideEffectSubmitted, ResultRef: "change-1",
	}))(t)
	run.EndedAt, run.Outcome = &ff.clock.at, ptr(domain.RunSucceeded)
	put(&ff.db.tx.runs, run.ID, run)

	listed := func() []ExternalChange {
		return unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t).External
	}
	asks := func(topic string) int {
		return len(slices.DeleteFunc(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t), func(ask domain.Ask) bool {
			return ask.State == domain.AskWithdrawn || !strings.HasSuffix(ask.RootCauseKey, topic)
		}))
	}
	want := ExternalChange{
		OpID: op, RunID: run.ID, RepoID: "repo-1", PublishTo: "fake=" + target, LocalRef: "refs/heads/main",
		DeliverySHA256: commit.SHA256, ExternalRef: "change-1",
	}
	if got := listed(); len(got) != 1 || got[0] != want {
		t.Fatalf("listed changes = %+v, want %+v", got, want)
	}

	report := ResolveSideEffectRequest{OpID: op, RunID: run.ID, State: domain.SideEffectSubmitted, ResultRef: "change-1"}
	events := len(ff.db.tx.events)
	unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t)
	stale := report
	stale.RunID = "merge-0"
	if _, err := ff.svc.ResolveSideEffect(ctx, ff.nodeAct, stale); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("report for another run = %v", err)
	}
	if _, err := ff.svc.ResolveSideEffect(ctx, owner, ResolveSideEffectRequest{OpID: op, State: domain.SideEffectCommitted}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a person settled a submitted change: %v", err)
	}
	equal(t, "events after answers that change nothing", len(ff.db.tx.events), events)

	ff.clock.at = ff.clock.at.Add(8 * 24 * time.Hour)
	for range 2 {
		check(t, ff.svc.Sweep(ctx))
	}
	equal(t, "item past the inactivity period", ff.dossier(d.ID).State, domain.DossierDelivered)
	equal(t, "wait", ff.dossier(d.ID).WaitingOn, domain.WaitExternal)
	equal(t, "deadline questions", asks(":deadline"), 1)

	ff.steer(ff.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
	if got := listed(); len(got) != 1 || !got[0].Withdraw {
		t.Fatalf("changes after the cancel = %+v, want one to withdraw", got)
	}
	report.Reason = merge.ReasonWithdrawUnsupported
	for range 2 {
		unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t)
	}
	told := openNotices(t, ff.fixture, noticeExternal)
	if len(told) != 1 || told[0].Addressee != d.Owner || !strings.Contains(told[0].Message, "Close the external change change-1") {
		t.Fatalf("notices to close the change = %+v", told)
	}
	view := unwrap(ff.svc.AttentionView(ctx, owner, ""))(t)
	equal(t, "shown to the owner's side", slices.ContainsFunc(append(view.Owner, view.L3...), func(l domain.StatusLine) bool { return l.Ref == told[0].ID }), true)
	report.State, report.Reason = domain.SideEffectFenceRejected, merge.ReasonExternalClosed+": bob closed it"
	equal(t, "reason", unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t).Reason, merge.ReasonExternalWithdrawn)
	equal(t, "questions after the end", asks(""), 0)
	equal(t, "notices after the end", len(openNotices(t, ff.fixture, noticeExternal)), 0)
	equal(t, "listed changes after the end", len(listed()), 0)
}

// targetFixture is one repository with main, two release branches and a local branch.
func targetFixture(t *testing.T) *fleetFixture {
	ff := newFleetFixture(t)
	ff.svc.(*service).intake = work.New(ff.ids)
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Root: "/alice/project", Rev: 1, Targets: []domain.PublicationTarget{
		{Branch: "refs/heads/main", PublishTo: "fake=example.invalid/alice/project:main"},
		{Branch: "refs/heads/release/1", PublishTo: "fake=example.invalid/alice/project:release/1"},
		{Branch: "refs/heads/release/2", PublishTo: "fake=example.invalid/alice/project:release/2"},
		{Branch: "refs/heads/local"},
	}}}
	return ff
}

func (ff *fleetFixture) bindItem(d domain.Dossier, ref string) error {
	repo := unwrap(ff.db.tx.Repository(ff.t.Context(), "repo-1"))(ff.t)
	_, err := ff.svc.BindRef(ff.t.Context(), owner, work.BindRequest{RepoID: repo.ID, RepoRev: repo.Rev, Ref: ref, DossierID: d.ID, BaseRev: ff.dossier(d.ID).Rev})
	return err
}

func (ff *fleetFixture) setTargets(targets ...domain.PublicationTarget) error {
	_, err := ff.svc.RegisterRepositoryWithOptions(ff.t.Context(), owner, work.RegisterRequest{Root: "/alice/project", Targets: targets})
	return err
}

// TestTwoBranchesPublishIndependently has two items of one repository publish to two targets at
// the same time.
func TestTwoBranchesPublishIndependently(t *testing.T) {
	ff := targetFixture(t)
	ctx := t.Context()
	const project = "example.invalid/alice/project:"
	type publication struct {
		d    domain.Dossier
		run  domain.Run
		op   domain.Hash
		want ExternalChange
	}
	start := func(id domain.ID, branch string) publication {
		draft := ff.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		if branch != "main" {
			check(t, ff.bindItem(d, "refs/heads/"+branch))
		}
		commit := artifact(domain.ArtifactCommit, "delivery for "+branch)
		d = ff.dossier(d.ID)
		d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: commit.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
		d = ff.smallDelivery(d)
		delivered := processorEvent(ff.ids, domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID, ff.clock.at)
		delivered.Detail.ReasonCode, delivered.Detail.ArtifactHashes = "run_receipt", []domain.Hash{commit.SHA256}
		check(t, ff.db.tx.AppendEvent(ctx, delivered))
		expires := ff.clock.at.Add(dispatch.LeaseTTL)
		run := domain.Run{
			ID: id, DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID, LeaseEpoch: 1, LeaseExpiresAt: &expires,
			LeaseNonceHash: dispatch.LeaseNonceHash("nonce"), PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at,
		}
		put(&ff.db.tx.runs, run.ID, run)
		leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID, ff.clock.at)
		leased.Detail.ArtifactHashes = []domain.Hash{commit.SHA256}
		check(t, ff.db.tx.AppendEvent(ctx, leased))
		op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, project+branch)
		return publication{d, run, op, ExternalChange{
			OpID: op, RunID: id, RepoID: "repo-1", PublishTo: "fake=" + project + branch, LocalRef: "refs/heads/" + branch,
			DeliverySHA256: commit.SHA256, ExternalRef: "change-" + branch,
		}}
	}
	permit := func(p publication, target string) CheckSideEffectResult {
		return unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, CheckSideEffectRequest{
			OpID: domain.SideEffectOpID(p.d.ID, p.d.Intent.Rev, domain.ActionMerge, target), DossierID: p.d.ID, RunID: p.run.ID,
			LeaseEpoch: 1, LeaseNonce: "nonce", IntentRev: p.d.Intent.Rev, Action: domain.ActionMerge, Target: target,
		}))(t)
	}
	first, second := start("merge-1", "main"), start("merge-2", "release/1")
	for _, target := range []string{project + "main", "refs/heads/release/1", "refs/heads/main"} {
		equal(t, "release item on "+target, permit(second, target).Reason, "invalid_merge_target")
	}
	pubs := []publication{first, second}
	for _, p := range pubs {
		if res := permit(p, project+strings.TrimPrefix(p.want.LocalRef, "refs/heads/")); !res.Allowed {
			t.Fatalf("publication to %s refused: %s", p.want.LocalRef, res.Reason)
		}
	}
	for _, p := range pubs {
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: p.op, RunID: p.run.ID, LeaseEpoch: 1, LeaseNonce: "nonce", State: domain.SideEffectSubmitted, ResultRef: p.want.ExternalRef,
		}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: p.run.ID, LeaseEpoch: 1, Outcome: domain.RunSucceeded}))(t)
	}
	listed := func(want ...ExternalChange) {
		t.Helper()
		got := unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t).External
		if len(got) != len(want) || slices.ContainsFunc(want, func(change ExternalChange) bool { return !slices.Contains(got, change) }) {
			t.Fatalf("listed changes = %+v, want %+v", got, want)
		}
	}
	listed(first.want, second.want)

	// Only the entries with an open change are locked, and so is the branch of their items.
	targets := ff.db.tx.repositories[0].Targets
	moved := slices.Clone(targets)
	moved[2].PublishTo = "fake=example.invalid/bob/project:release/2"
	check(t, ff.setTargets(moved...))
	for i := range 2 {
		locked := slices.Clone(moved)
		locked[i].PublishTo = ""
		if err := ff.setTargets(locked...); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), locked[i].Branch) {
			t.Fatalf("change of %s with an open change = %v", locked[i].Branch, err)
		}
	}
	if err := ff.bindItem(first.d, "refs/heads/release/2"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("binding an item away from its open change = %v", err)
	}

	unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, ResolveSideEffectRequest{
		OpID: second.op, RunID: second.run.ID, State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
	}))(t)
	listed(first.want)
	equal(t, "first change", ff.db.tx.sideEffects[first.op].State, domain.SideEffectSubmitted)
	equal(t, "first item", ff.dossier(first.d.ID).WaitingOn, domain.WaitExternal)
	matches := unwrap(dispatch.DeliveryRuns(ctx, &ff.db.tx, ff.dossier(second.d.ID)))(t)
	published := unwrap(dispatch.PublishedTargets(ctx, &ff.db.tx, ff.dossier(second.d.ID), matches))(t)
	equal(t, "published commit of the second item", published["repo-1"], strings.Repeat("a", 40))
}

// TestUnlistedBranchIsRefused: a non-empty list is complete, for a new item, a binding, a
// removal and the merge itself.
func TestUnlistedBranchIsRefused(t *testing.T) {
	ff := targetFixture(t)
	ctx := t.Context()
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	names := func(what string, err error, branch string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s was accepted", what)
		}
		for _, part := range []string{branch, "repo-1", `teuet repo add --path "/alice/project"`, `--target "` + branch + `:local"`} {
			if !strings.Contains(err.Error(), part) {
				t.Fatalf("%s = %v, want it to name %s", what, err, part)
			}
		}
	}
	names("an unlisted binding", ff.bindItem(d, "refs/heads/other"), "refs/heads/other")
	check(t, ff.bindItem(d, "refs/heads/fleet/worker")) // selects no branch
	release := domain.PublicationTarget{Branch: "refs/heads/release/1"}
	names("removing a branch in use", ff.setTargets(release), "refs/heads/main")
	check(t, ff.bindItem(d, "refs/heads/release/1"))
	check(t, ff.setTargets(release))
	_, err := ff.svc.CreateDossier(ctx, owner, draft)
	names("an item on an unlisted branch", err, "refs/heads/main")
	names("an item on the default repository", func() error { _, err := ff.svc.CreateDossier(ctx, owner, ff.draft()); return err }(), "refs/heads/main")

	// A binding that is suspended later falls back to main, which is not listed.
	ff.db.tx.repositories[0].Bindings = nil
	c := command{ctx: ctx, tx: &ff.db.tx}
	for _, target := range []string{"refs/heads/main", "refs/heads/release/1"} {
		equal(t, "merge into "+target, unwrap(c.invalidMergeTarget(d, target))(t), "invalid_merge_target")
	}

	check(t, ff.setTargets([]domain.PublicationTarget{}...))
	for _, bad := range [][]domain.PublicationTarget{
		{{Branch: "main"}}, {{Branch: ""}}, {{Branch: "refs/heads/fleet/x"}}, {release, release},
		{{Branch: "refs/heads/a", PublishTo: "fake=x"}, {Branch: "refs/heads/b", PublishTo: "fake=x"}},
	} {
		if err := ff.setTargets(bad...); !errors.Is(err, ErrInvalid) {
			t.Fatalf("targets %+v = %v, want invalid", bad, err)
		}
	}
}

// TestExternalPlace registers a place without a checkout. An item for it is no Git item.
func TestExternalPlace(t *testing.T) {
	ff := targetFixture(t)
	ctx := t.Context()
	add := func(root string, targets ...domain.PublicationTarget) (domain.Repository, error) {
		return ff.svc.RegisterRepositoryWithOptions(ctx, owner, work.RegisterRequest{Root: root, Targets: targets})
	}
	target := domain.PublicationTarget{PublishTo: "fake=example.invalid/bob/notes"}
	place := unwrap(add("external:notes", target))(t)
	equal(t, "target", place.Targets[0], target)
	for _, bad := range [][]domain.PublicationTarget{{target, target}, {{}}, {{Branch: "refs/heads/main", PublishTo: target.PublishTo}}} {
		if _, err := add("external:notes", bad...); !errors.Is(err, ErrInvalid) {
			t.Fatalf("targets %+v = %v, want invalid", bad, err)
		}
	}
	if _, err := add("external:../notes"); err == nil {
		t.Fatal("a path was accepted as the name of an external place")
	}
	now := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	if !slices.ContainsFunc(*now.Repositories.Value, func(r domain.RepositoryStatus) bool { return r.RepoID == place.ID && r.Name == "external:notes" }) {
		t.Fatalf("listed repositories = %+v", *now.Repositories.Value)
	}
	for _, gap := range coverageGaps(now) {
		if gap.Item == "last_scan" && gap.Where == string(place.ID) {
			t.Fatalf("a place without refs is reported as unscanned: %+v", gap)
		}
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
	equal(t, "default repository", d.RepoTargets[0].RepoID, "repo-1")
	d.RepoTargets = []domain.RepoTarget{{RepoID: place.ID}}
	c := command{ctx: ctx, tx: &ff.db.tx}
	equal(t, "merge into the place", unwrap(c.invalidMergeTarget(d, "refs/heads/main"))(t), "invalid_merge_target")
	draft := ff.draft()
	draft.RepoTargets = d.RepoTargets
	d = unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	equal(t, "outside target", view.Dossier.Place(), "notes")
	equal(t, "name of the merge stage", view.MergeName, domain.StageNamePublish)
	equal(t, "no target", view.NoTarget, false)

	draft.RepoTargets = append(draft.RepoTargets, domain.RepoTarget{RepoID: "repo-1"})
	if _, err := ff.svc.CreateDossier(ctx, owner, draft); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a place beside a repository = %v, want invalid", err)
	}
	draft.RepoTargets = d.RepoTargets
	draft.Intent.Acceptance = []domain.Check{{ID: "base", Kind: domain.CheckProbe, Spec: "true", Required: true, FailOnBase: true}}
	if _, err := ff.svc.CreateDossier(ctx, owner, draft); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a check against a base commit = %v, want invalid", err)
	}
}

// submittedItem is an item for the one target of repo whose delivery content waits as change-1,
// published by run under op.
func submittedItem(t *testing.T, repo domain.Repository, content domain.Artifact) (*fleetFixture, domain.Dossier, domain.Run, domain.Hash) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.db.tx.repositories = []domain.Repository{repo}
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: repo.ID}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: content.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	put(&ff.db.tx.dossiers, d.ID, d)
	run := domain.Run{
		ID: "merge-1", DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID, LeaseEpoch: 1,
		IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at, EndedAt: &ff.clock.at, Outcome: ptr(domain.RunSucceeded),
	}
	put(&ff.db.tx.runs, run.ID, run)
	delivered := processorEvent(ff.ids, domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID, ff.clock.at)
	delivered.Detail.ReasonCode, delivered.Detail.ArtifactHashes = "run_receipt", []domain.Hash{content.SHA256}
	check(t, ff.db.tx.AppendEvent(ctx, delivered))
	leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID, ff.clock.at)
	leased.Detail.ArtifactHashes = []domain.Hash{content.SHA256}
	check(t, ff.db.tx.AppendEvent(ctx, leased))
	_, target, _ := strings.Cut(repo.Targets[0].PublishTo, "=")
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{
		OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
		Irreversible: true, State: domain.SideEffectSubmitted, ResultRef: "change-1", RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at,
	})
	return ff, d, run, op
}

// TestObservedBundleIsChecked: files found outside are checked like the receipt of a worker, and
// an item takes only the form it delivers itself.
func TestObservedBundleIsChecked(t *testing.T) {
	const target = "example.invalid/alice/notes"
	repository := domain.Repository{ID: "repo-1", Root: "/alice/project", Rev: 1, Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + target}}}
	place := domain.Repository{ID: "repo-1", Root: "external:notes", Rev: 1, Targets: []domain.PublicationTarget{{PublishTo: "fake=" + target}}}
	commit := artifact(domain.ArtifactCommit, "bob's commit")
	for _, tc := range []struct {
		name   string
		repo   domain.Repository
		change func(*ResolveSideEffectRequest)
		want   error
	}{
		{"wrong hash", place, func(r *ResolveSideEffectRequest) { r.BundleFiles[0].Path = "other.txt" }, ErrInvalid},
		{"no file list", place, func(r *ResolveSideEffectRequest) { r.BundleFiles = nil }, ErrInvalid},
		{"missing file", place, func(r *ResolveSideEffectRequest) { r.ObservedFiles = nil }, ErrInvalid},
		{"unscanned file", place, func(r *ResolveSideEffectRequest) { r.ObservedFiles[0].SecretScan = "" }, ErrInvalid},
		{"commit for files", place, func(r *ResolveSideEffectRequest) {
			r.ObservedArtifact, r.ObservedFiles, r.BundleFiles = &commit, nil, nil
		}, ErrInvalid},
		{"files for a commit", repository, func(*ResolveSideEffectRequest) {}, ErrInvalid},
		{"valid", place, func(*ResolveSideEffectRequest) {}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			kind := domain.ArtifactBundle
			if !tc.repo.External() {
				kind = domain.ArtifactCommit
			}
			ff, d, run, op := submittedItem(t, tc.repo, artifact(kind, "alice's delivery"))
			artifacts, files := testutil.Bundle(t, "bob's edit")
			req := ResolveSideEffectRequest{
				OpID: op, RunID: run.ID, State: domain.SideEffectCommitted, ResultRef: "version-2",
				ObservedArtifact: &artifacts[0], ObservedFiles: artifacts[1:], BundleFiles: files,
			}
			tc.change(&req)
			before := len(ff.db.tx.events)
			_, err := ff.svc.ResolveSideEffect(ctx, ff.nodeAct, req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			equal(t, "operation", ff.db.tx.sideEffects[op].State, domain.SideEffectSubmitted)
			if tc.want != nil {
				equal(t, "delivery", ff.dossier(d.ID).Delivery.ArtifactSHA256, d.Delivery.ArtifactSHA256)
				equal(t, "events", len(ff.db.tx.events), before)
				return
			}
			equal(t, "delivery", ff.dossier(d.ID).Delivery.ArtifactSHA256, artifacts[0].SHA256)
			links := unwrap(ff.db.tx.ArtifactLinks(ctx, d.ID))(t)
			for _, a := range artifacts {
				equal(t, "linked", slices.ContainsFunc(links, func(l domain.ArtifactLink) bool {
					return l.ArtifactSHA256 == a.SHA256 && *l.RunID == run.ID
				}), true)
			}
			listed := unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t).External
			equal(t, "listed changes", len(listed), 1)
			equal(t, "content to compare with", listed[0].DeliverySHA256, artifacts[0].SHA256)
		})
	}
}

// TestResolvedByHandStillCompares: a person who says that an unknown publication landed only
// makes a node ask the publisher. What the node compared settles the item.
func TestResolvedByHandStillCompares(t *testing.T) {
	const target = "example.invalid/alice/notes"
	repository := domain.Repository{ID: "repo-1", Root: "/alice/project", Rev: 1, Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + target}}}
	place := domain.Repository{ID: "repo-1", Root: "external:notes", Rev: 1, Targets: []domain.PublicationTarget{{PublishTo: "fake=" + target}}}
	for name, tc := range map[string]struct {
		repo     domain.Repository
		content  domain.ArtifactType
		version  string
		answered bool // through the Ask, not side-effect resolve
	}{
		"commit, answer":  {repository, domain.ArtifactCommit, strings.Repeat("a", 40), true},
		"commit, resolve": {repository, domain.ArtifactCommit, strings.Repeat("a", 40), false},
		"files, answer":   {place, domain.ArtifactBundle, "version-1", true},
		"files, resolve":  {place, domain.ArtifactBundle, "version-1", false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, run, op := submittedItem(t, tc.repo, artifact(tc.content, "alice's delivery"))
			report := func(state domain.SideEffectState, ref, reason string) {
				t.Helper()
				unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, ResolveSideEffectRequest{OpID: op, RunID: run.ID, State: state, ResultRef: ref, Reason: reason}))(t)
			}
			listed := func() ExternalChange {
				t.Helper()
				changes := unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t).External
				equal(t, "listed changes", len(changes), 1)
				return changes[0]
			}
			sayLanded := func() {
				t.Helper()
				if !tc.answered {
					unwrap(ff.svc.ResolveSideEffect(ctx, owner, ResolveSideEffectRequest{
						OpID: op, State: domain.SideEffectCommitted, ResultRef: tc.version, Reason: "bob saw it",
					}))(t)
					return
				}
				asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
				i := slices.IndexFunc(asks, func(ask domain.Ask) bool { return ask.State == domain.AskOpen })
				unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: asks[i].ID, Option: "resolved_committed"}))(t)
			}
			published := func() int {
				t.Helper()
				matches := unwrap(dispatch.DeliveryRuns(ctx, &ff.db.tx, ff.dossier(d.ID)))(t)
				return len(unwrap(dispatch.PublishedTargets(ctx, &ff.db.tx, ff.dossier(d.ID), matches))(t))
			}

			report(domain.SideEffectOutcomeUnknown, "", "external_unreachable")
			equal(t, "asked at once before anybody answers", listed().AskNow, false)
			sayLanded()
			equal(t, "operation", ff.db.tx.sideEffects[op].State, domain.SideEffectSubmitted)
			equal(t, "external reference", ff.db.tx.sideEffects[op].ResultRef, "change-1")
			equal(t, "item", ff.dossier(d.ID).State, domain.DossierDelivered)
			equal(t, "wait", ff.dossier(d.ID).WaitingOn, domain.WaitExternal)
			equal(t, "published targets", published(), 0)
			equal(t, "asked at once", listed().AskNow, true)

			// Without a node the item stays and says so.
			wait := func() string { return unwrap(ff.svc.DossierView(ctx, d.ID))(t).Wait.Detail.Token }
			equal(t, "wait with a node", wait(), "change-1")
			node := ff.db.tx.nodes[ff.node.ID]
			lost := node
			lost.LostAt = &ff.clock.at
			put(&ff.db.tx.nodes, node.ID, lost)
			equal(t, "wait without a node", wait(), "change-1: no node can ask the publisher")
			put(&ff.db.tx.nodes, node.ID, node)

			// The publisher still does not know: the question comes back.
			report(domain.SideEffectOutcomeUnknown, "", "external_unreachable")
			sayLanded()
			report(domain.SideEffectCommitted, tc.version, "external content compared")
			equal(t, "operation after the comparison", ff.db.tx.sideEffects[op].State, domain.SideEffectCommitted)
			equal(t, "published targets after the comparison", published(), 1)
		})
	}
}

// externalEdit is an item whose reviewed delivery waits as change-1 on the external system.
type externalEdit struct {
	*fleetFixture
	d      domain.Dossier
	report ResolveSideEffectRequest // of the unchanged open change
}

func newExternalEdit(t *testing.T) *externalEdit {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	const target = "example.invalid/alice/project:main"
	ff.db.tx.repositories[0].Targets = []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + target}}
	x := &externalEdit{fleetFixture: ff, d: d}
	completeReviewProbe(t, ff, *pullReviewFixtureRole(t, ff, domain.RunVerifier).Run, commit.SHA256)
	x.review(commit, domain.DecisionApprove)
	merging := pullReviewFixtureRole(t, ff, domain.RunMerge)
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	permit := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, CheckSideEffectRequest{
		OpID: op, DossierID: d.ID, RunID: merging.Run.ID, LeaseEpoch: merging.Run.LeaseEpoch, LeaseNonce: merging.LeaseNonce,
		IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
	}))(t)
	equal(t, "publication refused because of", permit.Reason, "")
	unwrap(ff.svc.RecordSideEffect(t.Context(), ff.nodeAct, RecordSideEffectRequest{
		OpID: op, RunID: merging.Run.ID, LeaseEpoch: merging.Run.LeaseEpoch, LeaseNonce: merging.LeaseNonce,
		State: domain.SideEffectSubmitted, ResultRef: "change-1",
	}))(t)
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{RunID: merging.Run.ID, LeaseEpoch: merging.Run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
	x.report = ResolveSideEffectRequest{OpID: op, RunID: merging.Run.ID, State: domain.SideEffectSubmitted, ResultRef: "change-1"}
	return x
}

// review finishes the queued review of commit.
func (x *externalEdit) review(commit domain.Artifact, decision domain.Decision) {
	x.t.Helper()
	run := pullReviewFixtureRole(x.t, x.fleetFixture, domain.RunReviewer).Run
	req := dispositionReceipt(x.t, *run, commit.SHA256, decision)
	req.Review.Reason = "Cover the second case"
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "review of "+string(commit.SHA256))}
	unwrap(x.svc.RecordReceipt(x.t.Context(), x.nodeAct, req))(x.t)
}

// land reports that content landed for the change, and returns it.
func (x *externalEdit) land(name string) domain.Artifact {
	x.t.Helper()
	content := artifact(domain.ArtifactCommit, name)
	x.report.State, x.report.ResultRef, x.report.ObservedArtifact = domain.SideEffectCommitted, strings.Repeat("a", 40), &content
	unwrap(x.svc.ResolveSideEffect(x.t.Context(), x.nodeAct, x.report))(x.t)
	return content
}

func (x *externalEdit) runs(role domain.RunRole) (n int) {
	for _, run := range x.db.tx.runs {
		if run.Role == role {
			n++
		}
	}
	return n
}

func TestPublisherCheckWaitMatchesDispatch(t *testing.T) {
	x := newExternalEdit(t)
	ctx := t.Context()
	x.report.State, x.report.ResultRef = domain.SideEffectCommitted, strings.Repeat("a", 40)
	unwrap(x.svc.ResolveSideEffect(ctx, x.nodeAct, x.report))(t)

	d := x.dossier(x.d.ID)
	const block = dispatch.RoutingBlockPrefix + "check under the current rules"
	wait := unwrap(routingWait(ctx, &x.db.tx, d, nil, map[domain.RunRole]string{domain.RunVerifier: block}, domain.DossierWait{}))(t)
	verifier := pullReviewFixtureRole(t, x.fleetFixture, domain.RunVerifier)
	if wait.WaitingOn != domain.WaitNode || wait.Detail == nil || wait.Detail.Token != block {
		t.Fatalf("dispatch leased a verifier for the published result, but the routing wait was %+v", wait)
	}
	completeReviewProbe(t, x.fleetFixture, *verifier.Run, d.Delivery.ArtifactSHA256)
	equal(t, "item after the published check", x.dossier(d.ID).State, domain.DossierConfirmed)
}

// TestExternalEditIsReviewedDirectly: bob solves a conflict and adds a commit outside, and one
// review of that content is all the item needs.
func TestExternalEditIsReviewedDirectly(t *testing.T) {
	x := newExternalEdit(t)
	ctx := t.Context()
	author := domain.PoolVendor(unwrap(genome.AuthorPool(ctx, &x.db.tx, x.dossier(x.d.ID), domain.RunReviewer))(t))
	reviews, workers, merges := x.runs(domain.RunReviewer), x.runs(domain.RunWorker), x.runs(domain.RunMerge)

	content := x.land("bob's solution and one more commit")
	d := x.dossier(x.d.ID)
	equal(t, "item", d.State, domain.DossierDelivered)
	equal(t, "delivery", d.Delivery.ArtifactSHA256, content.SHA256)
	equal(t, "goal revision", d.Delivery.IntentRev, x.d.Intent.Rev)
	if author == "" {
		t.Fatal("the worker's delivery had no author")
	}
	equal(t, "vendor of the author", domain.PoolVendor(unwrap(genome.AuthorPool(ctx, &x.db.tx, d, domain.RunReviewer))(t)), "")
	equal(t, "origin", unwrap(x.svc.DossierView(ctx, d.ID))(t).Change.Closeout.Changed, "Changed on the external system")
	links := unwrap(x.db.tx.ArtifactLinks(ctx, d.ID))(t)
	if !slices.ContainsFunc(links, func(l domain.ArtifactLink) bool {
		return l.ArtifactSHA256 == content.SHA256 && *l.RunID == x.report.RunID
	}) {
		t.Fatalf("links = %+v, want the content under the publishing run", links)
	}

	equal(t, "item before its check", x.dossier(d.ID).State, domain.DossierDelivered)
	completeReviewProbe(t, x.fleetFixture, *pullReviewFixtureRole(t, x.fleetFixture, domain.RunVerifier).Run, content.SHA256)
	x.review(content, domain.DecisionApprove)
	labels := map[domain.ReviewerIndependence]int{}
	for _, run := range unwrap(x.svc.DossierView(ctx, d.ID))(t).Runs {
		if run.Role == domain.RunReviewer {
			labels[run.ReviewerIndependence]++
		}
	}
	if labels[domain.ReviewerSessionOnly] != 1 || labels[""] != 1 {
		t.Errorf("reviewer independence = %v, want it for the worker's delivery only", labels)
	}
	equal(t, "item", x.dossier(d.ID).State, domain.DossierConfirmed)
	equal(t, "further reviews", x.runs(domain.RunReviewer)-reviews, 1)
	equal(t, "further worker runs", x.runs(domain.RunWorker)-workers, 0)
	equal(t, "further merge runs", x.runs(domain.RunMerge)-merges, 0)
}

// TestExternalEditNeedsItsReview: passed checks alone do not confirm changed content, neither
// without a review nor after one that asked for changes.
func TestExternalEditNeedsItsReview(t *testing.T) {
	for _, decision := range []domain.Decision{"", domain.DecisionReject} {
		t.Run("decision "+string(decision), func(t *testing.T) {
			x := newExternalEdit(t)
			ctx := t.Context()
			x.svc.(*service).cfg.Coord = coord.New(x.ids)
			content := x.land("bob's commit")

			// The landed commit is also seen on the local branch. That makes it nobody's own commit.
			x.observeCommit(x.dossier(x.d.ID), content)
			c := command{s: x.svc.(*service), ctx: ctx, tx: &x.db.tx}
			equal(t, "own delivery", unwrap(c.ownDelivery(x.dossier(x.d.ID)))(t), false)

			completeReviewProbe(t, x.fleetFixture, *pullReviewFixtureRole(t, x.fleetFixture, domain.RunVerifier).Run, content.SHA256)
			review := pullReviewFixtureRole(t, x.fleetFixture, domain.RunReviewer).Run
			check(t, x.svc.Sweep(ctx))
			equal(t, "item without a review", x.dossier(x.d.ID).State, domain.DossierDelivered)
			if decision == "" {
				return
			}
			req := dispositionReceipt(t, *review, content.SHA256, decision)
			req.Review.Reason = "Cover the second case"
			req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "review of bob's commit")}
			unwrap(x.svc.RecordReceipt(ctx, x.nodeAct, req))(t)
			check(t, x.svc.Sweep(ctx))
			d := x.dossier(x.d.ID)
			equal(t, "item after the review", d.State, domain.DossierRunning)
			equal(t, "wait", d.WaitingOn, domain.WaitL2) // routes the rework to a worker, as for any delivery

			// The next delivery is a further change, not an update of the one that landed.
			worker := x.start(d, domain.RunWorker)
			unwrap(x.svc.RecordReceipt(ctx, actorFor(worker), receipt(worker, artifact(domain.ArtifactCommit, "second case"))))(t)
			d = x.dossier(d.ID)
			target := unwrap(dispatch.PublicationTarget(ctx, &x.db.tx, d, x.db.tx.repositories[0], "refs/heads/main"))(t)
			equal(t, "target", target, "example.invalid/alice/project:main@"+string(d.Delivery.ArtifactSHA256))
		})
	}
}

func TestRejectedExternalEditLandsDuringRework(t *testing.T) {
	x := newExternalEdit(t)
	ctx := t.Context()
	x.svc.(*service).cfg.Coord = coord.New(x.ids)
	edit := artifact(domain.ArtifactCommit, "rejected edit")
	x.report.ObservedArtifact = &edit
	unwrap(x.svc.ResolveSideEffect(ctx, x.nodeAct, x.report))(t)
	passReviewProbe(t, x.fleetFixture, edit.SHA256)
	x.review(edit, domain.DecisionReject)
	worker := pullReviewFixtureRole(t, x.fleetFixture, domain.RunWorker)

	// The publisher reports the same content it showed before the rejection.
	landed := strings.Repeat("a", 40)
	x.report.State, x.report.ResultRef, x.report.ObservedArtifact = domain.SideEffectCommitted, landed, nil
	change := unwrap(x.svc.ResolveSideEffect(ctx, x.nodeAct, x.report))(t)
	equal(t, "change", change.State, domain.SideEffectCommitted)
	equal(t, "landed commit", change.ResultRef, landed)
	equal(t, "item", x.dossier(x.d.ID).State, domain.DossierRunning)
	run := unwrap(x.db.tx.Run(ctx, worker.Run.ID))(t)
	if run.EndedAt != nil {
		t.Fatal("the landing ended the writer's rework")
	}
}

// TestExternalEditRepeatedAndStale: a repeated report writes nothing, and a parked item takes
// the content when it resumes.
func TestExternalEditRepeatedAndStale(t *testing.T) {
	x := newExternalEdit(t)
	ctx := t.Context()
	open := artifact(domain.ArtifactCommit, "bob's first commit")
	x.report.ObservedArtifact = &open
	unwrap(x.svc.ResolveSideEffect(ctx, x.nodeAct, x.report))(t)
	equal(t, "wait", x.dossier(x.d.ID).WaitingOn, domain.WaitExternal)
	events := len(x.db.tx.events)
	unwrap(x.svc.ResolveSideEffect(ctx, x.nodeAct, x.report))(t)
	equal(t, "events after a repeated report", len(x.db.tx.events), events)
	equal(t, "delivery history", unwrap(x.svc.DossierView(ctx, x.d.ID))(t).Deliveries, 2)

	x.steer(x.dossier(x.d.ID), domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Wait for bob"}})
	landed := x.land("bob's second commit")
	equal(t, "delivery while parked", x.dossier(x.d.ID).Delivery.ArtifactSHA256, open.SHA256)
	equal(t, "change while parked", x.db.tx.sideEffects[x.report.OpID].State, domain.SideEffectSubmitted)
	x.steer(x.dossier(x.d.ID), domain.SteerReactivate, domain.SteerPayload{})
	x.land("bob's second commit")
	equal(t, "delivery after resuming", x.dossier(x.d.ID).Delivery.ArtifactSHA256, landed.SHA256)
	equal(t, "change after resuming", x.db.tx.sideEffects[x.report.OpID].State, domain.SideEffectCommitted)
}

func TestWaitTextWithOpenEarlierChangeAndNewerVersion(t *testing.T) {
	x := newExternalEdit(t)
	ctx := t.Context()

	// Revise the goal while change-1 from rev 1 is still open at the code host.
	x.steer(x.dossier(x.d.ID), domain.SteerGoalAcceptance, domain.SteerPayload{
		Intent: &domain.IntentDraft{Goal: "Revised goal", Acceptance: x.dossier(x.d.ID).Intent.Acceptance},
	})
	d := x.dossier(x.d.ID)
	equal(t, "state after goal revision", d.State, domain.DossierRunning)

	wantInWork := "change-1: a newer version is in work; it is published once this change is merged or closed"
	view := unwrap(x.svc.DossierView(ctx, d.ID))(t)
	if view.Wait == nil || view.Wait.WaitingOn != domain.WaitExternal || view.Wait.Detail == nil {
		t.Fatalf("in-work wait = %+v, want external wait", view.Wait)
	}
	equal(t, "in-work wait text", view.Wait.Detail.Token, wantInWork)
	equal(t, "recorded wait", d.WaitingOn, domain.WaitExternal)
	now := unwrap(x.svc.Now(ctx, owner.ID))(t)
	i := slices.IndexFunc(now.Status, func(line domain.StatusLine) bool { return line.DossierID == d.ID })
	if i < 0 || now.Status[i].Detail == nil {
		t.Fatal("status omits the in-work wait detail")
	}
	equal(t, "in-work status detail", now.Status[i].Detail.Token, wantInWork)

	// Deliver a newer version for rev 2 while change-1 is still open.
	worker := x.start(d, domain.RunWorker)
	commit2 := artifact(domain.ArtifactCommit, "rev-2 commit")
	unwrap(x.svc.RecordReceipt(ctx, actorFor(worker), receipt(worker, commit2)))(t)
	completeReviewProbe(t, x.fleetFixture, *pullReviewFixtureRole(t, x.fleetFixture, domain.RunVerifier).Run, commit2.SHA256)
	x.review(commit2, domain.DecisionApprove)

	view = unwrap(x.svc.DossierView(ctx, x.d.ID))(t)
	if view.Wait == nil || view.Wait.WaitingOn != domain.WaitExternal || view.Wait.Detail == nil {
		t.Fatalf("wait = %+v, want external wait", view.Wait)
	}
	wantReady := "change-1: a newer version is ready; it is published once this change is merged or closed"
	equal(t, "ready wait text", view.Wait.Detail.Token, wantReady)
}
