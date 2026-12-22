package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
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
		LeaseNonceHash: dispatch.LeaseNonceHash("nonce"), IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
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
	equal(t, "questions to close the change", asks(":close"), 1)
	report.State, report.Reason = domain.SideEffectFenceRejected, merge.ReasonExternalClosed+": bob closed it"
	equal(t, "reason", unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t).Reason, merge.ReasonExternalWithdrawn)
	equal(t, "questions after the end", asks(""), 0)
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
		draft.Weight, draft.RepoTargets = domain.WeightLight, []domain.RepoTarget{{RepoID: "repo-1"}}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		if branch != "main" {
			check(t, ff.bindItem(d, "refs/heads/"+branch))
		}
		commit := artifact(domain.ArtifactCommit, "delivery for "+branch)
		d = ff.dossier(d.ID)
		d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: commit.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
		put(&ff.db.tx.dossiers, d.ID, d)
		delivered := processorEvent(ff.ids, domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID, ff.clock.at)
		delivered.Detail.ReasonCode, delivered.Detail.ArtifactHashes = "run_receipt", []domain.Hash{commit.SHA256}
		check(t, ff.db.tx.AppendEvent(ctx, delivered))
		expires := ff.clock.at.Add(dispatch.LeaseTTL)
		run := domain.Run{
			ID: id, DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID, LeaseEpoch: 1, LeaseExpiresAt: &expires,
			LeaseNonceHash: dispatch.LeaseNonceHash("nonce"), PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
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
		equal(t, "merge into "+target, unwrap(c.invalidMergeTarget(d, domain.Run{}, target))(t), "invalid_merge_target")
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

// TestExternalPlace registers a place without a checkout. No item merges into it.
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
	now := unwrap(ff.svc.Now(ctx))(t)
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
	equal(t, "merge into the place", unwrap(c.invalidMergeTarget(d, domain.Run{}, "refs/heads/main"))(t), "invalid_merge_target")
	draft := ff.draft()
	draft.RepoTargets = d.RepoTargets
	if _, err := ff.svc.CreateDossier(ctx, owner, draft); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a Git item for the place = %v, want invalid", err)
	}
}
