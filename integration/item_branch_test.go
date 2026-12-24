package integration

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

var buildFakePublisher = sync.OnceValues(func() (string, error) {
	return buildBinary("teuet-publisher-fake", "./plugins/publisher/fake")
})

const outsideProject = "example.invalid/alice/project:"

// branchFixture is one repository with main and two release branches, a node for the work and one
// without a runtime that publishes it, and a supervisor who creates items over HTTP.
type branchFixture struct {
	*fleet
	g          gitRepo
	base       string
	cas        string
	repo       domain.Repository
	node       domain.Node
	publisher  domain.Node
	supervisor *api.Client
}

func newBranchFixture(t *testing.T, targets ...domain.PublicationTarget) *branchFixture {
	return branchFixtureWithL3(t, true, targets...)
}

func branchFixtureWithL3(t *testing.T, withL3 bool, targets ...domain.PublicationTarget) *branchFixture {
	t.Helper()
	f := &branchFixture{fleet: newFleet(t), g: newGitRepo(t), cas: t.TempDir()}
	f.setCap(1000)
	f.base = f.g.commit("alice base")
	for _, branch := range []string{"release/1", "release/2"} {
		f.g.run("branch", branch)
	}
	f.repo = f.registerRepo(f.g)
	if targets != nil {
		var err error
		f.repo, err = f.l0.RegisterRepositoryWithOptions(f.ctx(), owner, work.RegisterRequest{Root: f.repo.Root, Targets: targets})
		check(t, err)
	}
	f.scan()
	f.node = f.registerNode("node-alice", []domain.ID{f.repo.ID})
	f.reportProbe(f.node.ID, "pool-alice", 50, true, "", nil)
	if withL3 {
		const raw = "supervisor-fixture"
		issueTeamToken(t, f.l0, domain.Principal{ID: "l3-bob", Kind: domain.PrincipalL3}, owner.ID, raw, domain.TokenScope{})
		f.supervisor = teamClient(t, teamServer(t, api.Config{Service: f.l0, Clock: f.clock}), raw)
	}
	return f
}

func published(branches ...string) []domain.PublicationTarget {
	var out []domain.PublicationTarget
	for _, branch := range branches {
		out = append(out, domain.PublicationTarget{Branch: "refs/heads/" + branch, PublishTo: "fake=" + outsideProject + branch})
	}
	return out
}

func (f *branchFixture) scan() {
	f.t.Helper()
	check(f.t, f.ingestScan())
}

func (f *branchFixture) ingestScan() error {
	var repo domain.Repository
	if err := f.db.View(f.ctx(), func(r store.Reader) (err error) {
		repo, err = r.Repository(f.ctx(), f.repo.ID)
		return err
	}); err != nil {
		return err
	}
	scan, err := observer.NewGit(f.cas).Scan(f.ctx(), repo)
	if err != nil {
		return err
	}
	return f.l0.Ingest(f.ctx(), scan)
}

func (f *branchFixture) create(goal string, checkKind domain.CheckKind, target domain.RepoTarget) (domain.Dossier, error) {
	return f.supervisor.CreateDossier(f.ctx(), domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID,
		Intent:      domain.IntentDraft{Goal: goal, Acceptance: []domain.Check{{ID: "check", Kind: checkKind, Spec: "true", Required: true}}},
		RepoTargets: []domain.RepoTarget{target},
	})
}

func (f *branchFixture) bind(d domain.Dossier, ref string) error {
	var repo domain.Repository
	f.view(func(r store.Reader) (err error) {
		repo, err = r.Repository(f.ctx(), f.repo.ID)
		return err
	})
	_, err := f.l0.BindRef(f.ctx(), owner, work.BindRequest{
		RepoID: repo.ID, RepoRev: repo.Rev, Ref: ref, BaseOID: f.base, DossierID: d.ID, BaseRev: f.dossier(d.ID).Rev,
	})
	return err
}

func (f *branchFixture) lease(role domain.RunRole) kernel.PullLeaseResult {
	f.t.Helper()
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(f.node.ID), kernel.PullLeaseRequest{NodeID: f.node.ID})
	check(f.t, err)
	if !res.Leased || res.Run.Role != role {
		f.t.Fatalf("want %s, got %+v", role, res.Run)
	}
	return res
}

// deliver hands in a commit that adds file for d, which has to start on branch, with an approving
// review and alice's permission to merge into target.
func (f *branchFixture) deliver(d domain.Dossier, branch, target, file string) domain.Artifact {
	f.t.Helper()
	f.g.run("checkout", "--quiet", "--detach", f.base)
	check(f.t, os.WriteFile(filepath.Join(f.g.root, file), []byte("delivered\n"), 0o600))
	f.g.run("add", file)
	f.g.run("commit", "--quiet", "-m", "add "+file)
	commit, err := plugin.PutCommit(f.cas, f.g.run("rev-parse", "HEAD"))
	check(f.t, err)
	f.g.run("checkout", "--quiet", "main")

	f.sweep()
	worker := f.lease(domain.RunWorker)
	equal(f.t, "item of the worker", *worker.Run.DossierID, d.ID)
	equal(f.t, "branch the worker starts on", worker.BaseRefs[f.repo.ID], "refs/heads/"+branch)
	f.receipt(f.node.ID, *worker.Run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{commit}, DeliverySHA256: &commit.SHA256, ChangedPaths: []string{file},
	})
	f.approveReview(f.node.ID, *f.lease(domain.RunReviewer).Run, commit.SHA256, nil)
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, RootCauseKey: "side_effect_authorization:" + string(op),
		Question: "Publish the delivery?", Options: []string{"approve", "deny"},
	})
	check(f.t, err)
	_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
	check(f.t, err)
	return commit
}

func (f *branchFixture) publications(d domain.Dossier) []domain.SideEffect {
	f.t.Helper()
	var out []domain.SideEffect
	f.view(func(r store.Reader) (err error) {
		out, err = r.SideEffects(f.ctx(), &d.ID)
		return err
	})
	return out
}

// runNode starts the publishing node and stops it once every item has its one publication in state.
func (f *branchFixture) runNode(client nodeagent.KernelClient, state domain.SideEffectState, items ...domain.Dossier) {
	f.t.Helper()
	agent := nodeagent.New(nodeagent.Config{
		NodeID: f.publisher.ID, CASRoot: f.cas, RepoRoots: map[domain.ID]string{f.repo.ID: f.g.root},
		Concurrency: 1, HeartbeatInterval: 100 * time.Millisecond, PollInterval: 20 * time.Millisecond,
	}, client, nil, nil, nodeagent.NewGitWorktreeManager(f.t.TempDir()), f.runner(f.publisher.ID), nil, f.clock)
	ctx, stop := context.WithCancel(f.ctx())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx, f.ctx()) }()
	defer func() {
		stop()
		check(f.t, <-done)
	}()
	awaitM3(f.t, "publications in state "+string(state), func() bool {
		for _, d := range items {
			if all := f.publications(d); len(all) != 1 || all[0].State != state {
				return false
			}
		}
		return true
	})
}

// scanFirst scans the repository after the node moved the local branch and before L0 hears of it.
type scanFirst struct {
	kernelClient
	f *branchFixture
}

func (c scanFirst) ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	if err := c.f.ingestScan(); err != nil {
		return domain.SideEffect{}, err
	}
	return c.kernelClient.ResolveSideEffect(ctx, req)
}

func TestItemNamesItsBranch(t *testing.T) {
	t.Run("landed before the scan", func(t *testing.T) { landReleaseItems(t, false) })
	t.Run("scanned before the report", func(t *testing.T) { landReleaseItems(t, true) })
	t.Run("refusals", refusedBranches)
	t.Run("repeated check", repeatedCheckOnBranch)
}

// landReleaseItems publishes three items for release/1, one for main and one bound to release/2,
// all open outside at the same time. Each lands outside as a merge commit.
func landReleaseItems(t *testing.T, scanBeforeReport bool) {
	bin, err := buildFakePublisher()
	check(t, err)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEUET_FAKE_PUBLISHER_DIR", t.TempDir())
	f := newBranchFixture(t, published("main", "release/1", "release/2")...)
	f.publisher = f.registerNode("bob", []domain.ID{f.repo.ID})

	specs := []struct{ file, names, bound, branch string }{
		{"alice.md", "release/1", "", "release/1"},
		{"bob.md", "refs/heads/release/1", "", "release/1"},
		{"third.md", "release/1", "", "release/1"},
		{"main.md", "", "", "main"},
		{"bound.md", "", "release/2", "release/2"},
	}
	node := kernelClient{f: f.fleet, node: nodePrincipal(f.publisher.ID), beats: true}
	var items []domain.Dossier
	var commits []domain.Artifact
	// submit creates the next items up to end, all before the first of them starts, and opens
	// their outside changes.
	submit := func(end int) {
		t.Helper()
		for _, id := range []domain.ID{f.node.ID, f.publisher.ID} {
			_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(id), kernel.HeartbeatRequest{NodeID: id, Capacity: &domain.NodeCapacity{More: 1}})
			check(t, err)
		}
		for _, spec := range specs[len(items):end] {
			// The person's check keeps the item open after the landing. Documents need no other.
			d, err := f.create("Add "+spec.file, domain.CheckHuman, domain.RepoTarget{RepoID: f.repo.ID, Branch: spec.names, PathsHint: []string{"docs/" + spec.file}})
			check(t, err)
			if spec.names != "" {
				equal(t, "shown branch", f.viewDossier(d.ID).Dossier.RepoTargets[0].Branch, "refs/heads/"+spec.branch)
			}
			if spec.bound != "" {
				check(t, f.bind(d, "refs/heads/"+spec.bound))
			}
			items = append(items, d)
		}
		for i := len(commits); i < end; i++ {
			commits = append(commits, f.deliver(items[i], specs[i].branch, outsideProject+specs[i].branch, specs[i].file))
		}
		f.runNode(node, domain.SideEffectSubmitted, items...)
	}
	submit(2)          // bob.md is created while alice.md waits
	submit(len(specs)) // third.md is created while both have an open change

	tips := map[string]string{}
	for i, spec := range specs {
		se := f.publications(items[i])[0]
		equal(t, "target of "+spec.file, se.Target, outsideProject+spec.branch)
		oid, err := plugin.ReadCommit(f.cas, commits[i].SHA256)
		check(t, err)
		if tips[spec.branch] == "" {
			tips[spec.branch] = f.base
		}
		f.g.run("checkout", "--quiet", "--detach", tips[spec.branch])
		f.g.run("merge", "--quiet", "--no-ff", "-m", "land "+spec.file, oid)
		tips[spec.branch] = f.g.run("rev-parse", "HEAD")
		for _, args := range [][]string{{"merge", "unchanged"}, {"push", tips[spec.branch]}} {
			out, err := exec.CommandContext(f.ctx(), bin, append(args, se.Target, string(se.OpID))...).CombinedOutput()
			if err != nil {
				t.Fatalf("fake %v: %v\n%s", args, err, out)
			}
		}
	}
	f.g.run("checkout", "--quiet", "main")

	f.advance(time.Hour)
	var client nodeagent.KernelClient = node
	if scanBeforeReport {
		client = scanFirst{node, f}
	}
	f.runNode(client, domain.SideEffectCommitted, items...)
	f.advance(time.Minute)
	f.scan()
	f.sweep()
	for branch, tip := range tips {
		equal(t, "local "+branch, f.g.run("rev-parse", branch), tip)
	}
	for _, row := range f.audit() {
		if row.Detail.ReasonCode == "observed_commit" {
			t.Fatalf("a commit of the scan became the delivery of %s", *row.DossierID)
		}
	}
	for i, spec := range specs {
		d := f.dossier(items[i].ID)
		equal(t, "delivery of "+spec.file, d.Delivery.ArtifactSHA256, commits[i].SHA256)
		if d.State != domain.DossierConfirmed {
			_, err := f.l0.RecordVerdict(f.ctx(), owner, kernel.VerdictRequest{
				DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: domain.DecisionApprove,
				Provenance: domain.VerdictHuman, IdempotencyKey: "accept " + spec.file,
			})
			check(t, err)
		}
		f.sweep()
		equal(t, "state of "+spec.file, f.dossier(d.ID).State, domain.DossierConfirmed)
		equal(t, "publications of "+spec.file, len(f.publications(d)), 1)
		equal(t, "worker, review and publication runs of "+spec.file, len(f.runs(d.ID)), 3)
	}
}

func refusedBranches(t *testing.T) {
	f := newBranchFixture(t, published("main", "release/1")...)
	place, err := f.l0.RegisterRepositoryWithOptions(f.ctx(), owner, work.RegisterRequest{Root: "external:notes"})
	check(t, err)
	refused := func(what string, err, want error, text string) {
		t.Helper()
		expectError(t, err, want)
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("%s = %v, want it to say %q", what, err, text)
		}
	}
	for _, tc := range []struct {
		repo         domain.ID
		branch, text string
	}{
		{f.repo.ID, "release/2", "does not list branch refs/heads/release/2; add it with: teuet repo add"},
		{f.repo.ID, "fleet/alice", "fleet branch"},
		{f.repo.ID, "refs/tags/v1", "refs/tags/v1"},
		{place.ID, "main", "is an external place and has no branch refs/heads/main"},
	} {
		_, err := f.create("Refuse "+tc.branch, domain.CheckHuman, domain.RepoTarget{RepoID: tc.repo, Branch: tc.branch})
		refused(tc.branch, err, kernel.ErrInvalid, tc.text)
	}

	local := newBranchFixture(t)
	_, err = local.create("Refuse release/99", domain.CheckHuman, domain.RepoTarget{RepoID: local.repo.ID, Branch: "release/99"})
	refused("release/99", err, kernel.ErrInvalid, "has no branch refs/heads/release/99")
	_, err = local.create("Accept release/1", domain.CheckHuman, domain.RepoTarget{RepoID: local.repo.ID, Branch: "release/1"})
	check(t, err)

	d, err := f.create("Stay on the release", domain.CheckHuman, domain.RepoTarget{RepoID: f.repo.ID, Branch: "release/1"})
	check(t, err)
	apply := func(payload domain.SteerPayload) error {
		d = f.dossier(d.ID)
		_, err := f.supervisor.ApplySteer(f.ctx(), steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Payload: payload,
		})
		return err
	}
	tier := domain.TierHigh
	for _, payload := range []domain.SteerPayload{
		{Intent: &domain.IntentDraft{Goal: "Stay there with another goal", Acceptance: d.Intent.Acceptance}},
		{RepoTargets: &[]domain.RepoTarget{{RepoID: f.repo.ID, PathsHint: []string{"docs"}}}, Intent: &d.Intent.IntentDraft},
		{MinModelTier: &tier},
	} {
		f.advance(25 * time.Hour) // under the rate limit of steers
		check(t, apply(payload))
		equal(t, "branch after a steer", f.dossier(d.ID).RepoTargets[0].Branch, "refs/heads/release/1")
	}
	f.advance(25 * time.Hour)
	refused("a steer to main", apply(domain.SteerPayload{
		RepoTargets: &[]domain.RepoTarget{{RepoID: f.repo.ID, Branch: "main"}}, Intent: &d.Intent.IntentDraft,
	}), kernel.ErrInvalid, "keeps that branch")

	first, err := f.create("Hold the release", domain.CheckHuman, domain.RepoTarget{RepoID: f.repo.ID})
	check(t, err)
	second, err := f.create("Take the release", domain.CheckHuman, domain.RepoTarget{RepoID: f.repo.ID})
	check(t, err)
	check(t, f.bind(first, "refs/heads/release/1"))
	refused("taking a bound branch", f.bind(second, "refs/heads/release/1"), store.ErrConflict, string(first.ID))
	first = f.dossier(first.ID)
	_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: first.ID, BaseRev: &first.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel})
	check(t, err)
	check(t, f.bind(second, "refs/heads/release/1"))
}

// repeatedCheckOnBranch merges locally into release/1. The check repeated after the merge runs on
// the head of that branch, not of main.
func repeatedCheckOnBranch(t *testing.T) {
	const release = "refs/heads/release/1"
	f := newBranchFixture(t)
	d, err := f.create("Check the release", domain.CheckProbe, domain.RepoTarget{RepoID: f.repo.ID, Branch: "release/1"})
	check(t, err)
	commit := f.deliver(d, "release/1", release, "alice.txt")
	verify := func(result domain.VerificationResult) (brief struct {
		BaseRef  string `json:"base_ref"`
		MainHead bool   `json:"main_head"`
	}) {
		t.Helper()
		lease := f.lease(domain.RunVerifier)
		check(t, json.Unmarshal([]byte(lease.Brief), &brief))
		evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "check "+string(lease.Run.ID))
		f.succeed(f.node.ID, *lease.Run, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
			DeliverySHA256: commit.SHA256, CheckID: "check", EvidenceSHA256: evidence.SHA256, Result: result,
		}}, 0)
		return brief
	}
	equal(t, "base of the check before the merge", verify(domain.VerificationPass).BaseRef, release)

	merge := f.lease(domain.RunMerge)
	permit, err := f.l0.CheckSideEffect(f.ctx(), nodePrincipal(f.node.ID), kernel.CheckSideEffectRequest{
		DossierID: d.ID, RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, LeaseNonce: merge.LeaseNonce, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: release,
	})
	check(t, err)
	if !permit.Allowed {
		t.Fatalf("merge into the named branch refused: %s", permit.Reason)
	}
	_, err = f.l0.RecordSideEffect(f.ctx(), nodePrincipal(f.node.ID), kernel.RecordSideEffectRequest{
		OpID: domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, release), RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, LeaseNonce: merge.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: strings.Repeat("a", 40),
	})
	check(t, err)
	f.receipt(f.node.ID, *merge.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded})

	if first := verify(domain.VerificationFail); first.MainHead || first.BaseRef != "" {
		t.Fatalf("first check after the merge = %+v, want the merged commit alone", first)
	}
	if again := verify(domain.VerificationPass); !again.MainHead || again.BaseRef != release {
		t.Fatalf("repeated check = %+v, want the head of %s", again, release)
	}
}
