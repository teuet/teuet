package integration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

type sharedGitFixture struct {
	t     *testing.T
	f     *fleet
	cas   string
	bare  string
	alice string // checkout for nodeA
	bob   string // checkout for nodeB
	repo  domain.Repository
	nodeA domain.Node
	nodeB domain.Node
}

func newSharedGitFixture(t *testing.T, registerTarget bool) *sharedGitFixture {
	t.Helper()
	f := newFleet(t)
	f.setCap(1000)
	dir := t.TempDir()
	bare := filepath.Join(dir, "remote.git")
	alice := filepath.Join(dir, "alice")
	bob := filepath.Join(dir, "bob")

	gitIn(t, dir, "init", "--bare", bare)
	gitIn(t, dir, "clone", bare, alice)
	gitIn(t, alice, "checkout", "-B", "main")
	writeTestFile(t, filepath.Join(alice, "shared.txt"), "base\n")
	gitIn(t, alice, "add", "shared.txt")
	gitIn(t, alice, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "initial")
	gitIn(t, alice, "push", "-u", "origin", "main")
	gitIn(t, dir, "clone", bare, bob)
	gitIn(t, bob, "checkout", "main")

	req := work.RegisterRequest{Root: alice, All: true}
	if registerTarget {
		req.Targets = []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + bare + "#main"}}
	}
	repo, err := f.l0.RegisterRepositoryWithOptions(f.ctx(), owner, req)
	check(t, err)
	check(t, merge.ProtectRepository(f.ctx(), alice))
	check(t, merge.ProtectRepository(f.ctx(), bob))

	nodeA := f.registerNode("node-alice", []domain.ID{repo.ID})
	nodeB := f.registerNode("node-bob", []domain.ID{repo.ID})
	for _, id := range []domain.ID{nodeA.ID, nodeB.ID} {
		f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
		f.heartbeat(id, nil)
	}
	return &sharedGitFixture{t: t, f: f, cas: t.TempDir(), bare: bare, alice: alice, bob: bob, repo: repo, nodeA: nodeA, nodeB: nodeB}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := merge.RunGitCombined(t.Context(), func() *exec.Cmd {
		return exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	})
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	check(t, os.MkdirAll(filepath.Dir(path), 0o755))
	check(t, os.WriteFile(path, []byte(content), 0o644))
}

func (x *sharedGitFixture) newAgent(node domain.Node, checkout string, client nodeagent.KernelClient) nodeagent.Agent {
	x.t.Helper()
	if client == nil {
		client = kernelClient{f: x.f, node: nodePrincipal(node.ID)}
	}
	return nodeagent.New(nodeagent.Config{
		NodeID:    node.ID,
		CASRoot:   x.cas,
		RepoRoots: map[domain.ID]string{x.repo.ID: checkout},
		StateDir:  x.t.TempDir(),
	}, client, nil, nodeagent.NewGitWorktreeManager(x.t.TempDir()),
		merge.NewRunner(nodeagent.NewLocalGit(client), nodeagent.NewFence(client)),
		plugin.NewCommandVerifier(x.cas), x.f.clock)
}

func (x *sharedGitFixture) authorizeOp(d domain.Dossier, target string) {
	x.t.Helper()
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	ask, err := x.f.l0.OpenAsk(x.f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: "side_effect_authorization:" + string(op),
		Question:     "Approve merge for " + d.Intent.Goal, Options: []string{"approve", "deny"},
	})
	check(x.t, err)
	_, err = x.f.l0.AnswerAsk(x.f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
	check(x.t, err)
}

// deliverItem creates a dossier with one probe check, commits file=body on a fleet branch in
// checkout from baseOID, delivers, reviews, pre-merge verifies, and authorizes its merge.
func (x *sharedGitFixture) deliverItem(goal string, node domain.Node, checkout, baseOID, file, body string) (domain.Dossier, string) {
	return x.deliverItemWithCheck(goal, node, checkout, baseOID, file, body, "true")
}

func (x *sharedGitFixture) setDraining(nodeID domain.ID, draining bool) {
	x.t.Helper()
	_, err := x.f.l0.Heartbeat(x.f.ctx(), nodePrincipal(nodeID), kernel.HeartbeatRequest{
		NodeID:   nodeID,
		Draining: draining,
	})
	check(x.t, err)
}

func (x *sharedGitFixture) onlyNode(nodeID domain.ID) func() {
	x.t.Helper()
	other := x.nodeA.ID
	if nodeID == x.nodeA.ID {
		other = x.nodeB.ID
	}
	x.setDraining(nodeID, false)
	x.setDraining(other, true)
	return func() {
		x.setDraining(other, false)
	}
}

func (x *sharedGitFixture) deliverItemWithCheck(goal string, node domain.Node, checkout, baseOID, file, body, probeSpec string, beforeVerify ...func()) (domain.Dossier, string) {
	x.t.Helper()
	defer x.onlyNode(node.ID)()
	d, err := x.f.l0.CreateDossier(x.f.ctx(), owner, domain.DossierDraft{
		KRID: x.f.kr(), Owner: owner.ID,
		Intent: domain.IntentDraft{
			Goal:       goal,
			Acceptance: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: probeSpec, Required: true}},
		},
		RepoTargets: []domain.RepoTarget{{RepoID: x.repo.ID, PathsHint: []string{file}}},
	})
	check(x.t, err)
	_, err = x.f.l0.SetFirst(x.f.ctx(), owner, d.ID, domain.Setting{})
	check(x.t, err)
	x.f.advance(time.Second)
	x.f.sweep()

	pull := func(role domain.RunRole) domain.Run {
		res, err := x.f.l0.PullLease(x.f.ctx(), nodePrincipal(node.ID), kernel.PullLeaseRequest{NodeID: node.ID})
		check(x.t, err)
		if !res.Leased || res.Run == nil || res.Run.Role != role {
			x.t.Fatalf("expected %s lease for %s: %+v", role, goal, res)
		}
		x.f.nonces[res.Run.ID] = res.LeaseNonce
		return *res.Run
	}

	wRun := pull(domain.RunWorker)
	branch := "fleet/" + string(d.ID) + "/" + string(wRun.ID)
	wt := filepath.Join(x.t.TempDir(), "wt")
	gitIn(x.t, checkout, "clone", "--no-hardlinks", checkout, wt)
	gitIn(x.t, wt, "checkout", "-b", branch, baseOID)
	writeTestFile(x.t, filepath.Join(wt, file), body)
	gitIn(x.t, wt, "add", file)
	gitIn(x.t, wt, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", goal)
	commitOID := gitIn(x.t, wt, "rev-parse", "HEAD")
	gitIn(x.t, checkout, "fetch", "--no-tags", wt, "+HEAD:refs/heads/"+branch)

	art, err := plugin.PutCommit(x.cas, commitOID)
	check(x.t, err)
	x.f.receipt(node.ID, wRun, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, DeliverySHA256: &art.SHA256, Artifacts: []domain.Artifact{art},
		ChangedPaths: []string{file},
	})

	reviewer := pull(domain.RunReviewer)
	x.f.approveReview(node.ID, reviewer, art.SHA256, nil)

	if len(beforeVerify) > 0 {
		beforeVerify[0]()
		worked, err := x.newAgent(node, checkout, nil).RunOnce(x.f.ctx())
		check(x.t, err)
		equal(x.t, "verifier ran", worked, true)
	} else {
		verifier := x.f.pullVerifier(node.ID, d, art.SHA256)
		evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "pass "+string(d.ID))
		x.f.succeed(node.ID, verifier, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
			DeliverySHA256: art.SHA256, CheckID: "probe", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
		}}, 0)
	}

	x.authorizeOp(d, "refs/heads/main")
	x.f.sweep()
	return x.f.dossier(d.ID), commitOID
}

func (x *sharedGitFixture) runMergeOn(node domain.Node, checkout string, client nodeagent.KernelClient) {
	x.t.Helper()
	ag := x.newAgent(node, checkout, client)
	worked, err := ag.RunOnce(x.f.ctx())
	check(x.t, err)
	if !worked {
		x.t.Fatalf("expected node %s to lease a merge run", node.ID)
	}
}

// finishReplayMerge checks that publication deferred to a check stack.
func (x *sharedGitFixture) finishReplayMerge(node domain.Node, checkout string, item domain.Dossier) {
	x.t.Helper()
	op := domain.SideEffectOpID(item.ID, item.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	var effect domain.SideEffect
	x.f.view(func(r store.Reader) error {
		var err error
		effect, err = r.SideEffect(x.f.ctx(), op)
		return err
	})
	equal(x.t, "publication deferred", effect.Reason, merge.ReasonVerifyReplay)
	equal(x.t, "publication state", effect.State, domain.SideEffectFenceRejected)
	x.runMergeOn(node, checkout, nil) // the stack checks and publishes the new replay
}

// emptyDeliveryBase makes the landed commit differ from the delivery commit
// without moving the target. Dropping the empty commit leaves the tree intact,
// and a receipt without a tree still needs post-merge verification.
func (x *sharedGitFixture) emptyDeliveryBase() string {
	x.t.Helper()
	gitIn(x.t, x.alice, "checkout", "--detach", "main")
	gitIn(x.t, x.alice, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "--allow-empty", "-m", "empty delivery parent")
	oid := gitIn(x.t, x.alice, "rev-parse", "HEAD")
	gitIn(x.t, x.alice, "checkout", "main")
	return oid
}

func (x *sharedGitFixture) advanceSharedMain() {
	x.t.Helper()
	bob := gitRepo{t: x.t, root: x.bob}
	bob.commit("advance shared main", "-c", "core.hooksPath="+os.DevNull)
	gitIn(x.t, x.bob, "push", x.bare, "HEAD:refs/heads/main")
}

func (x *sharedGitFixture) runRecoveryOn(node domain.Node, checkout string) {
	x.t.Helper()
	runCtx, cancel := context.WithCancel(x.f.ctx())
	defer cancel()
	client := &resolveCancelClient{
		kernelClient: kernelClient{f: x.f, node: nodePrincipal(node.ID), beats: true},
		onResolve:    cancel,
		maxEmpty:     3,
	}
	ag := nodeagent.New(nodeagent.Config{
		NodeID:            node.ID,
		CASRoot:           x.cas,
		RepoRoots:         map[domain.ID]string{x.repo.ID: checkout},
		StateDir:          x.t.TempDir(),
		HeartbeatInterval: 10 * time.Millisecond,
		PollInterval:      time.Hour,
	}, client, nil, nodeagent.NewGitWorktreeManager(x.t.TempDir()),
		merge.NewRunner(nodeagent.NewLocalGit(client), nodeagent.NewFence(client)),
		plugin.NewCommandVerifier(x.cas), x.f.clock)
	if err := ag.Run(runCtx, runCtx); err != nil && !errors.Is(err, context.Canceled) {
		x.t.Fatalf("node %s recovery Run() = %v", node.ID, err)
	}
}

func TestSharedBranchVerifierUsesRepairAndReusesTree(t *testing.T) {
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	counter := filepath.ToSlash(filepath.Join(t.TempDir(), "runs"))
	d, original := x.deliverItemWithCheck("Add delivery", x.nodeA, x.alice, base, "delivery.txt", "delivery\n",
		"echo run >> '"+counter+"'; grep -qx 'advance shared main' fixture.txt && test -f delivery.txt",
		x.advanceSharedMain)
	x.runMergeOn(x.nodeA, x.alice, nil)
	equal(t, "confirmed without another verifier", x.f.dossier(d.ID).State, domain.DossierConfirmed)
	board, err := x.f.l0.BoardView(x.f.ctx(), "")
	check(t, err)
	steps := board.Lanes[0].KeyResults[0].Rows[0].Pipeline
	verify := slices.IndexFunc(steps, func(step domain.PipelineStep) bool { return step.Stage == domain.StageVerify })
	if verify < 0 {
		t.Fatal("board is missing verification")
	}
	equal(t, "board shows the reused pass", steps[verify].Status, domain.PipelinePassed)
	runs, err := os.ReadFile(counter)
	check(t, err)
	equal(t, "command ran once", string(runs), "run\n")
	tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	if tip == original {
		t.Fatal("expected a replayed delivery on the shared branch")
	}
	equal(t, "repair landed with delivery", gitIn(t, x.bare, "show", tip+":fixture.txt"), "advance shared main")
}

// TestSharedBranchTwoNodesLinearAndCrossNodeVerify covers:
//   - one item each on two nodes, both landing on the one shared branch in one linear line;
//   - two merges at once (second node blocked while first holds the repo merge lease);
//   - post-merge verification running on the OTHER machine than the merge, with checks
//     that require the landed files.
func TestSharedBranchTwoNodesLinearReplay(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")

	d1, commit1 := x.deliverItemWithCheck("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n", "test -f alice.txt")
	d2, _ := x.deliverItemWithCheck("Bob change", x.nodeB, x.bob, base, "bob.txt", "bob\n", "test -f bob.txt")
	_, err := x.f.l0.SetFirst(x.f.ctx(), owner, d1.ID, domain.Setting{})
	check(t, err)
	x.f.advance(time.Second)

	// While nodeA holds the merge lease (at CheckSideEffect), nodeB cannot lease a second merge.
	peerBlocked := false
	checkedClient := &turnCheckingClient{
		kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
		onCheckSideEffect: func(ctx context.Context) {
			res, err := x.f.l0.PullLease(ctx, nodePrincipal(x.nodeB.ID), kernel.PullLeaseRequest{NodeID: x.nodeB.ID})
			check(t, err)
			if res.Leased && res.Run.Role == domain.RunMerge {
				t.Errorf("second merge leased on %s while first merge was active", x.repo.ID)
			}
			peerBlocked = true
		},
	}

	x.runMergeOn(x.nodeA, x.alice, checkedClient)
	if !peerBlocked {
		t.Fatal("expected CheckSideEffect to observe peer merge blocked")
	}

	// Node B now merges its item: fetches Alice's landed commit from bare, replays Bob's
	// change onto it, and fast-forward pushes to bare main.
	_, err = x.f.l0.SetFirst(x.f.ctx(), owner, d2.ID, domain.Setting{})
	check(t, err)
	x.f.advance(time.Second)
	x.runMergeOn(x.nodeB, x.bob, nil)
	x.finishReplayMerge(x.nodeB, x.bob, d2)

	// Bare main must contain both commits in one linear history (no merge commits).
	bareTip := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	if merges := gitIn(t, x.bare, "rev-list", "--merges", base+".."+bareTip); merges != "" {
		t.Fatalf("expected linear history on bare main, got merge commits: %s", merges)
	}
	if count := gitIn(t, x.bare, "rev-list", "--count", base+".."+bareTip); count != "2" {
		t.Fatalf("expected 2 linear commits on bare main, got %s", count)
	}
	if _, err := exec.Command("git", "-C", x.bare, "show", bareTip+":alice.txt").Output(); err != nil {
		t.Fatalf("bare main missing alice.txt: %v", err)
	}
	if _, err := exec.Command("git", "-C", x.bare, "show", bareTip+":bob.txt").Output(); err != nil {
		t.Fatalf("bare main missing bob.txt: %v", err)
	}

	// Verify the recorded committed side effect holds the actual landed commit, not base.
	op1 := domain.SideEffectOpID(d1.ID, d1.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	op2 := domain.SideEffectOpID(d2.ID, d2.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	var se1, se2 domain.SideEffect
	x.f.view(func(r store.Reader) error {
		var err error
		if se1, err = r.SideEffect(x.f.ctx(), op1); err != nil {
			return err
		}
		se2, err = r.SideEffect(x.f.ctx(), op2)
		return err
	})
	if se1.ResultRef != commit1 || se2.ResultRef != bareTip {
		t.Fatalf("recorded committed OIDs = (%s, %s), want (%s, %s) (base=%s)", se1.ResultRef, se2.ResultRef, commit1, bareTip, base)
	}

	equal(t, "fast-forward state", x.f.dossier(d1.ID).State, domain.DossierConfirmed)
	equal(t, "replayed state", x.f.dossier(d2.ID).State, domain.DossierConfirmed)
}

// TestSharedBranchHandPushBetweenFetchAndPush covers somebody pushing by hand between fetch and push.
func TestSharedBranchHandPushBetweenFetchAndPush(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	d, _ := x.deliverItem("Alice feature", x.nodeA, x.alice, base, "alice.txt", "alice\n")

	pushedByHand := false
	handClone := filepath.Join(t.TempDir(), "hand")
	gitIn(t, t.TempDir(), "clone", x.bare, handClone)
	gitIn(t, handClone, "checkout", "main")

	client := &hookCheckClient{
		kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
		onPublishCheck: func(req kernel.CheckSideEffectRequest) {
			if pushedByHand {
				return
			}
			pushedByHand = true
			writeTestFile(t, filepath.Join(handClone, "hand.txt"), "manual\n")
			gitIn(t, handClone, "add", "hand.txt")
			gitIn(t, handClone, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-m", "hand push")
			gitIn(t, handClone, "push", "origin", "main")
		},
	}
	x.runMergeOn(x.nodeA, x.alice, client)
	if !pushedByHand {
		t.Fatal("expected hand push hook to trigger")
	}

	x.finishReplayMerge(x.nodeA, x.alice, d)
	bareTip := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	if count := gitIn(t, x.bare, "rev-list", "--count", base+".."+bareTip); count != "2" {
		t.Fatalf("expected hand push + replayed item (2 commits), got %s", count)
	}
	if got := x.f.dossier(d.ID); got.State != domain.DossierConfirmed {
		t.Fatalf("dossier state = %s, want confirmed", got.State)
	}
}

// TestSharedBranchConflictReworksWithoutMovingRemote covers a conflict on the shared branch.
func TestSharedBranchConflictReworksWithoutMovingRemote(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")

	d1, _ := x.deliverItem("Alice edits shared", x.nodeA, x.alice, base, "shared.txt", "alice version\n")
	d2, _ := x.deliverItem("Bob edits shared", x.nodeB, x.bob, base, "shared.txt", "bob version\n")
	_, err := x.f.l0.SetFirst(x.f.ctx(), owner, d1.ID, domain.Setting{})
	check(t, err)
	x.f.advance(time.Second)

	x.runMergeOn(x.nodeA, x.alice, nil)
	tipAfterA := gitIn(t, x.bare, "rev-parse", "refs/heads/main")

	_, err = x.f.l0.SetFirst(x.f.ctx(), owner, d2.ID, domain.Setting{})
	check(t, err)
	x.f.advance(time.Second)
	x.runMergeOn(x.nodeB, x.bob, nil)
	if tipAfterB := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tipAfterB != tipAfterA {
		t.Fatalf("conflicting merge moved bare main from %s to %s", tipAfterA, tipAfterB)
	}
	if got := x.f.dossier(d2.ID); got.State != domain.DossierRunning {
		t.Fatalf("conflicting dossier state = %s, want running (rework queued)", got.State)
	}
}

// TestSharedBranchLostAnswerRecoveredByOtherNode covers lost push answer when the commit
// did land and when it did not land, resolved by another node without pushing twice.
func TestSharedBranchLostAnswerRecoveredByOtherNode(t *testing.T) {
	t.Parallel()
	for _, landed := range []bool{true, false} {
		name := "not_landed"
		if landed {
			name = "landed"
		}
		t.Run(name, func(t *testing.T) {
			x := newSharedGitFixture(t, true)
			base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
			d, commitOID := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

			res, err := x.f.l0.PullLease(x.f.ctx(), nodePrincipal(x.nodeA.ID), kernel.PullLeaseRequest{NodeID: x.nodeA.ID})
			check(t, err)
			if !res.Leased || res.Run == nil || res.Run.Role != domain.RunMerge {
				t.Fatal("expected merge lease")
			}
			run := *res.Run
			opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
			chk, err := x.f.l0.CheckSideEffect(x.f.ctx(), nodePrincipal(x.nodeA.ID), kernel.CheckSideEffectRequest{
				OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: res.LeaseNonce,
				IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main",
				Publish: &kernel.MergeRefUpdate{RepoID: x.repo.ID, Root: x.alice, OldOID: base, NewOID: commitOID, PublishTo: "git=" + x.bare + "#main"},
			})
			check(t, err)
			if !chk.Allowed || chk.SideEffect.ResultRef != commitOID {
				t.Fatalf("CheckSideEffect = (allowed=%v, ref=%s), want (true, %s)", chk.Allowed, chk.SideEffect.ResultRef, commitOID)
			}

			if landed {
				gitIn(t, x.alice, "push", x.bare, commitOID+":refs/heads/main")
			}
			// Simulate lost nodeA: advance past lease expiry and sweep so L0 marks outcome_unknown.
			x.f.advance(10 * time.Minute)
			x.f.sweep()

			var se domain.SideEffect
			x.f.view(func(r store.Reader) error {
				var err error
				se, err = r.SideEffect(x.f.ctx(), opID)
				return err
			})
			if se.State != domain.SideEffectOutcomeUnknown || se.ResultRef != commitOID {
				t.Fatalf("after lost node: state=%s ref=%s, want outcome_unknown/%s", se.State, se.ResultRef, commitOID)
			}

			// Node B heartbeats and resolves the unknown push without pushing again.
			runCtx, cancel := context.WithCancel(x.f.ctx())
			defer cancel()
			clientB := &resolveCancelClient{
				kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeB.ID), beats: true},
				onResolve:    cancel,
			}
			agB := nodeagent.New(nodeagent.Config{
				NodeID:            x.nodeB.ID,
				CASRoot:           x.cas,
				RepoRoots:         map[domain.ID]string{x.repo.ID: x.bob},
				StateDir:          t.TempDir(),
				HeartbeatInterval: 10 * time.Millisecond,
				PollInterval:      time.Hour,
			}, clientB, nil, nodeagent.NewGitWorktreeManager(t.TempDir()),
				merge.NewRunner(nodeagent.NewLocalGit(clientB), nodeagent.NewFence(clientB)),
				plugin.NewCommandVerifier(x.cas), x.f.clock)
			if err := agB.Run(runCtx, runCtx); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("nodeB Run() = %v", err)
			}

			x.f.view(func(r store.Reader) error {
				var err error
				se, err = r.SideEffect(x.f.ctx(), opID)
				return err
			})
			if landed {
				if se.State != domain.SideEffectCommitted || se.ResultRef != commitOID {
					t.Fatalf("expected committed/%s, got %s/%s", commitOID, se.State, se.ResultRef)
				}
			} else {
				if se.State != domain.SideEffectFenceRejected {
					t.Fatalf("expected fence_rejected, got %s", se.State)
				}
			}
		})
	}
}

// TestSharedBranchRemoteUnreachableAtStartAndAtPush covers unreachable remote at fetch and at push.
func TestSharedBranchRemoteUnreachableAtStartAndAtPush(t *testing.T) {
	t.Parallel()
	t.Run("at start", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		d, _ := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")
		check(t, os.RemoveAll(x.bare))
		x.runMergeOn(x.nodeA, x.alice, nil)

		var runs []domain.Run
		x.f.view(func(r store.Reader) error {
			var err error
			runs, err = r.Runs(x.f.ctx(), &d.ID)
			return err
		})
		found := false
		for _, r := range runs {
			if r.Role == domain.RunMerge && r.Outcome != nil && *r.Outcome == domain.RunFailed {
				found = true
			}
		}
		if !found {
			t.Fatal("expected merge run to fail as environment error when remote is unreachable at start")
		}
	})

	t.Run("at push not landed", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		d, commitOID := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

		moved := x.bare + ".offline"
		removed := false
		client := &hookCheckClient{
			kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
			onPublishCheck: func(req kernel.CheckSideEffectRequest) {
				if !removed {
					removed = true
					check(t, os.Rename(x.bare, moved))
				}
			},
		}
		x.runMergeOn(x.nodeA, x.alice, client)
		opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
		var se domain.SideEffect
		x.f.view(func(r store.Reader) error {
			var err error
			se, err = r.SideEffect(x.f.ctx(), opID)
			return err
		})
		if se.State != domain.SideEffectOutcomeUnknown || se.ResultRef != commitOID {
			t.Fatalf("side effect after unreachable push = (%s, %s), want outcome_unknown with candidate OID %s (base=%s)", se.State, se.ResultRef, commitOID, base)
		}

		// Connectivity returns: Bob checks bare main and must report NOT landed.
		check(t, os.Rename(moved, x.bare))
		x.runRecoveryOn(x.nodeB, x.bob)
		x.f.view(func(r store.Reader) error {
			var err error
			se, err = r.SideEffect(x.f.ctx(), opID)
			return err
		})
		if se.State != domain.SideEffectFenceRejected {
			t.Fatalf("after connectivity returns without push landing: state=%s ref=%s, want fence_rejected", se.State, se.ResultRef)
		}
	})

	t.Run("at push landed answer lost", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		d, commitOID := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

		// Push succeeds on bare, but the node cannot report the outcome back to L0.
		client := &dropRecordClient{kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)}}
		x.runMergeOn(x.nodeA, x.alice, client)
		if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != commitOID {
			t.Fatalf("expected push to land on bare: tip=%s want %s", tip, commitOID)
		}
		x.f.advance(10 * time.Minute)
		x.f.sweep()

		opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
		var se domain.SideEffect
		x.f.view(func(r store.Reader) error {
			var err error
			se, err = r.SideEffect(x.f.ctx(), opID)
			return err
		})
		if se.State != domain.SideEffectOutcomeUnknown || se.ResultRef != commitOID {
			t.Fatalf("side effect after lost answer = (%s, %s), want outcome_unknown with candidate OID %s", se.State, se.ResultRef, commitOID)
		}

		x.runRecoveryOn(x.nodeB, x.bob)
		x.f.view(func(r store.Reader) error {
			var err error
			se, err = r.SideEffect(x.f.ctx(), opID)
			return err
		})
		if se.State != domain.SideEffectCommitted || se.ResultRef != commitOID {
			t.Fatalf("after Bob recovers landed push: state=%s ref=%s, want committed/%s", se.State, se.ResultRef, commitOID)
		}
	})
}

// TestSharedBranchRefusedPushGoesToSupervisorWithoutRetry covers a remote hook refusal.
func TestSharedBranchRefusedPushGoesToSupervisorWithoutRetry(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	d, _ := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

	attemptsFile := filepath.Join(t.TempDir(), "push-attempts")
	hook := filepath.Join(x.bare, "hooks", "pre-receive")
	writeTestFile(t, hook, "#!/bin/sh\necho attempt >> "+attemptsFile+"\necho 'protected branch: signed commits required' >&2\nexit 1\n")
	check(t, os.Chmod(hook, 0o755))

	x.runMergeOn(x.nodeA, x.alice, nil)

	if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != base {
		t.Fatalf("bare main moved despite hook refusal: %s != %s", tip, base)
	}
	rawAttempts, err := os.ReadFile(attemptsFile)
	check(t, err)
	if lines := strings.Fields(string(rawAttempts)); len(lines) != 1 {
		t.Fatalf("push attempts = %d, want exactly 1", len(lines))
	}
	x.f.view(func(r store.Reader) error {
		alerts, err := r.Alerts(x.f.ctx(), nil)
		if !slices.ContainsFunc(alerts, func(a domain.Alert) bool {
			return a.State == domain.AlertOpen && slices.Contains(a.DossierIDs, d.ID) && strings.Contains(a.Message, "protected branch: signed commits required")
		}) {
			t.Fatalf("expected an open notice with the remote refusal text, got %+v", alerts)
		}
		return err
	})
	equal(t, "item is held", x.f.dossier(d.ID).WaitingOn, domain.WaitL3)
	res, err := x.f.l0.PullLease(x.f.ctx(), nodePrincipal(x.nodeA.ID), kernel.PullLeaseRequest{NodeID: x.nodeA.ID})
	check(t, err)
	if res.Leased && res.Run.Role == domain.RunMerge {
		t.Fatal("refused push was retried automatically without anything changing")
	}
}

// TestSharedBranchLocalMainWithOwnCommitsNeverDecidesWhatLands covers a diverged local main.
func TestSharedBranchLocalMainWithOwnCommitsNeverDecidesWhatLands(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")

	writeTestFile(t, filepath.Join(x.alice, "local-only.txt"), "local\n")
	gitIn(t, x.alice, "add", "local-only.txt")
	gitIn(t, x.alice, "-c", "core.hooksPath="+os.DevNull, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "local only")
	localMain := gitIn(t, x.alice, "rev-parse", "refs/heads/main")

	x.deliverItem("Alice shared change", x.nodeA, x.alice, base, "alice.txt", "alice\n")
	x.runMergeOn(x.nodeA, x.alice, nil)

	if after := gitIn(t, x.alice, "rev-parse", "refs/heads/main"); after != localMain {
		t.Fatalf("diverged local main changed from %s to %s", localMain, after)
	}
	bareTip := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	if _, err := exec.Command("git", "-C", x.bare, "show", bareTip+":local-only.txt").Output(); err == nil {
		t.Fatal("bare main unexpectedly received diverged local-only.txt")
	}
	if _, err := exec.Command("git", "-C", x.bare, "show", bareTip+":alice.txt").Output(); err != nil {
		t.Fatalf("bare main missing alice.txt: %v", err)
	}
}

// TestSharedBranchRegistrationGuardsAndNoRegistrationDefault covers:
// - a supervisor tries to register;
// - URLs with passwords or tokens are refused;
// - no registration changes nothing and pushes nothing;
// - the warning on a second node/member and its end on --target main:local.
func TestSharedBranchRegistrationGuardsAndNoRegistrationDefault(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, false)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")

	// 1. Supervisor (L3) tries to register a shared target -> ErrForbidden.
	l3 := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), l3, work.RegisterRequest{
		Root:    x.alice,
		Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + x.bare + "#main"}},
	})
	if !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("L3 target registration err = %v, want ErrForbidden", err)
	}

	// 2. URLs with passwords or tokens -> ErrInvalid.
	for _, bad := range []string{
		"git=https://alice:secret@example.invalid/repo.git#main",
		"git=https://ghp_1234567890abcdef1234567890abcdef1234@example.invalid/repo.git#main",
		"git=https://my-token@example.invalid/repo.git#main",
		"git=ssh://alice:password@example.invalid/repo.git#main",
		"git=alice:password@example.invalid:repo.git#main",
		"git=https://example.invalid/repo.git?token=secret#main",
	} {
		_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
			Root:    x.alice,
			Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: bad}},
		})
		if !errors.Is(err, kernel.ErrInvalid) {
			t.Fatalf("RegisterRepositoryWithOptions(%q) err = %v, want ErrInvalid", bad, err)
		}
	}

	// 3. Warning is shown on Now() (teuet status) and Join when 2+ nodes serve an unregistered repo.
	now, err := x.f.l0.Now(x.f.ctx(), "")
	check(t, err)
	if len(now.Warnings) != 1 || !strings.Contains(now.Warnings[0], "each will merge for itself") || !strings.Contains(now.Warnings[0], `main:git=`) {
		t.Fatalf("Now().Warnings = %v, want 1 shared-target warning", now.Warnings)
	}
	hTok, l3Tok, nTok := tokenHash("h-bob"), tokenHash("l3-bob"), tokenHash("n-bob")
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	joined, err := x.f.l0.Join(x.f.ctx(), bob, kernel.JoinRequest{
		MemberID: "bob", Timezone: "UTC", HumanTokenHash: hTok, L3TokenHash: &l3Tok,
		Node: &kernel.RegisterNodeRequest{ID: "node-bob-2", Owner: "bob", TokenHash: nTok, AcceptFrom: []domain.ID{"bob"}, Repos: []domain.ID{x.repo.ID}},
	})
	check(t, err)
	if len(joined.Warnings) != 1 || !strings.Contains(joined.Warnings[0], "each will merge for itself") {
		t.Fatalf("Join().Warnings = %v, want 1 shared-target warning", joined.Warnings)
	}

	// 4. Without registration, merging lands locally and pushes nothing to bare.
	x.deliverItem("Local only change", x.nodeA, x.alice, base, "local.txt", "local\n")
	x.runMergeOn(x.nodeA, x.alice, nil)
	if bareTip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); bareTip != base {
		t.Fatalf("unregistered repo pushed to bare: %s != %s", bareTip, base)
	}
	if localTip := gitIn(t, x.alice, "rev-parse", "refs/heads/main"); localTip == base {
		t.Fatal("unregistered repo did not merge locally")
	}

	// 5. Registering --target "main:local" silences the warning.
	_, err = x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
		Root:    x.alice,
		Targets: []domain.PublicationTarget{{Branch: "refs/heads/main"}},
	})
	check(t, err)
	now, err = x.f.l0.Now(x.f.ctx(), "")
	check(t, err)
	if len(now.Warnings) != 0 {
		t.Fatalf("Now().Warnings after main:local = %v, want empty", now.Warnings)
	}
}

// TestSharedBranchSeveralRepositoriesInOneItem covers one item landing across two shared-Git repositories.
func TestSharedBranchSeveralRepositoriesInOneItem(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	dir := t.TempDir()
	cas := t.TempDir()

	initRepo := func(name string) (bare, alice, bob string, repo domain.Repository) {
		bare = filepath.Join(dir, name+".git")
		alice = filepath.Join(dir, "alice-"+name)
		bob = filepath.Join(dir, "bob-"+name)
		gitIn(t, dir, "init", "--bare", bare)
		gitIn(t, dir, "clone", bare, alice)
		gitIn(t, alice, "checkout", "-B", "main")
		writeTestFile(t, filepath.Join(alice, "base.txt"), name+"\n")
		gitIn(t, alice, "add", "base.txt")
		gitIn(t, alice, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "base "+name)
		gitIn(t, alice, "push", "-u", "origin", "main")
		gitIn(t, dir, "clone", bare, bob)
		gitIn(t, bob, "checkout", "main")
		var err error
		repo, err = f.l0.RegisterRepositoryWithOptions(f.ctx(), owner, work.RegisterRequest{
			Root:    alice,
			All:     true,
			Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + bare + "#main"}},
		})
		check(t, err)
		check(t, merge.ProtectRepository(f.ctx(), alice))
		check(t, merge.ProtectRepository(f.ctx(), bob))
		return
	}

	bare1, alice1, bob1, repo1 := initRepo("svc-a")
	bare2, alice2, bob2, repo2 := initRepo("svc-b")

	nodeA := f.registerNode("node-alice", []domain.ID{repo1.ID, repo2.ID})
	nodeB := f.registerNode("node-bob", []domain.ID{repo1.ID, repo2.ID})
	for _, id := range []domain.ID{nodeA.ID, nodeB.ID} {
		f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
		f.heartbeat(id, nil)
	}

	d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID,
		Intent: domain.IntentDraft{
			Goal:       "Update both services",
			Acceptance: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "grep -qx repair */fixture.txt && test -f */a.txt && test -f */b.txt", Required: true}},
		},
		RepoTargets: []domain.RepoTarget{{RepoID: repo1.ID}, {RepoID: repo2.ID}},
	})
	check(t, err)
	f.sweep()

	pull := func(role domain.RunRole) domain.Run {
		res, err := f.l0.PullLease(f.ctx(), nodePrincipal(nodeA.ID), kernel.PullLeaseRequest{NodeID: nodeA.ID})
		check(t, err)
		if !res.Leased || res.Run == nil {
			t.Fatalf("expected %s lease", role)
		}
		f.nonces[res.Run.ID] = res.LeaseNonce
		return *res.Run
	}

	wRun := pull(domain.RunWorker)
	makeCommit := func(checkout, file, body string) domain.Artifact {
		branch := "fleet/" + string(d.ID) + "/" + string(wRun.ID)
		wt := filepath.Join(t.TempDir(), "wt")
		gitIn(t, checkout, "clone", "--no-hardlinks", checkout, wt)
		gitIn(t, wt, "checkout", "-b", branch, "refs/heads/main")
		writeTestFile(t, filepath.Join(wt, file), body)
		gitIn(t, wt, "add", file)
		gitIn(t, wt, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "update "+file)
		oid := gitIn(t, wt, "rev-parse", "HEAD")
		gitIn(t, checkout, "fetch", "--no-tags", wt, "+HEAD:refs/heads/"+branch)
		art, err := plugin.PutCommit(cas, oid)
		check(t, err)
		return art
	}
	art1 := makeCommit(alice1, "a.txt", "a\n")
	art2 := makeCommit(alice2, "b.txt", "b\n")
	deliveries := []domain.RepositoryDelivery{
		{RepoID: repo1.ID, CommitSHA256: art1.SHA256},
		{RepoID: repo2.ID, CommitSHA256: art2.SHA256},
	}
	manifest, err := plugin.PutDelivery(cas, deliveries)
	check(t, err)
	f.receipt(nodeA.ID, wRun, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, DeliverySHA256: &manifest.SHA256, RepoDeliveries: deliveries,
		Artifacts: []domain.Artifact{manifest, art1, art2}, ChangedPaths: []string{"1-alice-svc-a/a.txt", "2-alice-svc-b/b.txt"},
	})

	reviewer := pull(domain.RunReviewer)
	f.approveReview(nodeA.ID, reviewer, manifest.SHA256, nil)

	// Authorize both repositories.
	for _, id := range []domain.ID{repo1.ID, repo2.ID} {
		target := merge.RepositoryTarget(id, "refs/heads/main")
		op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
		ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
			Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: "side_effect_authorization:" + string(op),
			Question:     "Approve merge for " + string(id), Options: []string{"approve", "deny"},
		})
		check(t, err)
		_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
		check(t, err)
	}
	f.sweep()

	clientA := kernelClient{f: f, node: nodePrincipal(nodeA.ID)}
	agA := nodeagent.New(nodeagent.Config{
		NodeID: nodeA.ID, CASRoot: cas,
		RepoRoots: map[domain.ID]string{repo1.ID: alice1, repo2.ID: alice2},
		StateDir:  t.TempDir(),
	}, clientA, nil, nodeagent.NewGitWorktreeManager(t.TempDir()),
		merge.NewRunner(nodeagent.NewLocalGit(clientA), nodeagent.NewFence(clientA)),
		plugin.NewCommandVerifier(cas), f.clock)

	(gitRepo{t: t, root: bob1}).commit("repair", "-c", "core.hooksPath="+os.DevNull)
	gitIn(t, bob1, "push", bare1, "HEAD:refs/heads/main")

	worked, err := agA.RunOnce(f.ctx())
	check(t, err)
	equal(t, "multi-repo verifier ran", worked, true)

	worked, err = agA.RunOnce(f.ctx())
	check(t, err)
	if !worked {
		t.Fatal("expected nodeA to run multi-repo merge")
	}

	if _, err := exec.Command("git", "-C", bare1, "show", "refs/heads/main:a.txt").Output(); err != nil {
		t.Fatalf("bare1 missing a.txt: %v", err)
	}
	if _, err := exec.Command("git", "-C", bare2, "show", "refs/heads/main:b.txt").Output(); err != nil {
		t.Fatalf("bare2 missing b.txt: %v", err)
	}

	equal(t, "awaits verification of both published checkouts", f.dossier(d.ID).State, domain.DossierDelivered)
	clientB := kernelClient{f: f, node: nodePrincipal(nodeB.ID)}
	agB := nodeagent.New(nodeagent.Config{
		NodeID: nodeB.ID, CASRoot: cas,
		RepoRoots: map[domain.ID]string{repo1.ID: bob1, repo2.ID: bob2},
		StateDir:  t.TempDir(),
	}, clientB, nil, nodeagent.NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(cas), f.clock)
	worked, err = agB.RunOnce(f.ctx())
	check(t, err)
	equal(t, "published workspace verifier ran", worked, true)

	got := f.dossier(d.ID)
	if got.State != domain.DossierConfirmed {
		raw, _ := json.Marshal(got)
		t.Fatalf("multi-repo dossier state = %s, want confirmed (%s)", got.State, raw)
	}
}

type hookCheckClient struct {
	kernelClient
	beforePublishCheck func(kernel.CheckSideEffectRequest)
	onPublishCheck     func(kernel.CheckSideEffectRequest)
}

func (c *hookCheckClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	if req.Publish != nil && c.beforePublishCheck != nil {
		c.beforePublishCheck(req)
	}
	res, err := c.kernelClient.CheckSideEffect(ctx, req)
	if err == nil && res.Allowed && req.Publish != nil && c.onPublishCheck != nil {
		c.onPublishCheck(req)
	}
	return res, err
}

type dropRecordClient struct {
	kernelClient
}

func (c *dropRecordClient) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	return domain.SideEffect{}, errors.New("simulated lost reply")
}

// TestSharedBranchTargetChangedBeforeFinalFence covers Defect 2:
// changing the registered target to local, another URL, or another branch before the final
// fence prevents pushing under the old lease and leases a new merge with the current target.
func TestSharedBranchTargetChangedBeforeFinalFence(t *testing.T) {
	t.Parallel()
	t.Run("to_local", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

		changed := false
		client := &hookCheckClient{
			kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
			beforePublishCheck: func(req kernel.CheckSideEffectRequest) {
				if changed {
					return
				}
				changed = true
				_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
					Root:    x.alice,
					Targets: []domain.PublicationTarget{{Branch: "refs/heads/main"}},
				})
				check(t, err)
			},
		}
		x.runMergeOn(x.nodeA, x.alice, client)
		if !changed {
			t.Fatal("expected target change before final fence")
		}
		if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != base {
			t.Fatalf("bare remote moved after target changed to local: %s != %s", tip, base)
		}

		// The merge must be leased again with the current (local) target and land locally.
		x.runMergeOn(x.nodeA, x.alice, nil)
		if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != base {
			t.Fatalf("bare remote moved on local retry: %s != %s", tip, base)
		}
		if localTip := gitIn(t, x.alice, "rev-parse", "refs/heads/main"); localTip == base {
			t.Fatal("expected retry under local target to advance local main")
		}
	})

	t.Run("to_another_url", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		bare2 := filepath.Join(t.TempDir(), "remote2.git")
		gitIn(t, t.TempDir(), "clone", "--bare", x.bare, bare2)
		x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

		changed := false
		client := &hookCheckClient{
			kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
			beforePublishCheck: func(req kernel.CheckSideEffectRequest) {
				if changed {
					return
				}
				changed = true
				_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
					Root:    x.alice,
					Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + bare2 + "#main"}},
				})
				check(t, err)
			},
		}
		x.runMergeOn(x.nodeA, x.alice, client)
		if !changed {
			t.Fatal("expected target change before final fence")
		}
		if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != base {
			t.Fatalf("old bare remote moved under stale lease: %s != %s", tip, base)
		}
		if tip := gitIn(t, bare2, "rev-parse", "refs/heads/main"); tip != base {
			t.Fatalf("new bare remote moved under stale lease: %s != %s", tip, base)
		}

		// Re-leased merge lands on bare2 and never touches bare1.
		x.runMergeOn(x.nodeA, x.alice, nil)
		if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != base {
			t.Fatalf("old bare remote moved on retry: %s != %s", tip, base)
		}
		if tip := gitIn(t, bare2, "rev-parse", "refs/heads/main"); tip == base {
			t.Fatal("new bare remote did not advance on re-leased merge")
		}
	})

	t.Run("to_another_branch", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		gitIn(t, x.bare, "branch", "release", base)
		x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

		changed := false
		client := &hookCheckClient{
			kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
			beforePublishCheck: func(req kernel.CheckSideEffectRequest) {
				if changed {
					return
				}
				changed = true
				_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
					Root:    x.alice,
					Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + x.bare + "#release"}},
				})
				check(t, err)
			},
		}
		x.runMergeOn(x.nodeA, x.alice, client)
		if !changed {
			t.Fatal("expected branch target change before final fence")
		}
		if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != base {
			t.Fatalf("old branch moved under stale lease: %s != %s", tip, base)
		}
		if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/release"); tip != base {
			t.Fatalf("new branch moved under stale lease: %s != %s", tip, base)
		}
	})
}

// TestSharedBranchRecoveryAsksRecordedRemoteAfterRegistrationChanged covers Defect 2 recovery:
// after a lost answer, replacing or removing the registration still asks the recorded remote.
func TestSharedBranchRecoveryAsksRecordedRemoteAfterRegistrationChanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		landOnOld      bool
		putCommitOnNew bool
		removeToLocal  bool
		wantState      domain.SideEffectState
	}{
		{name: "landed_on_old_replaced_with_unmoved_new", landOnOld: true, putCommitOnNew: false, wantState: domain.SideEffectCommitted},
		{name: "not_landed_on_old_replaced_with_new_having_commit", landOnOld: false, putCommitOnNew: true, wantState: domain.SideEffectFenceRejected},
		{name: "landed_on_old_registration_removed_to_local", landOnOld: true, removeToLocal: true, wantState: domain.SideEffectCommitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newSharedGitFixture(t, true)
			base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
			bare2 := filepath.Join(t.TempDir(), "remote2.git")
			gitIn(t, t.TempDir(), "clone", "--bare", x.bare, bare2)
			d, commitOID := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

			moved := x.bare + ".offline"
			var client nodeagent.KernelClient
			if tc.landOnOld {
				client = &dropRecordClient{kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)}}
			} else {
				removed := false
				client = &hookCheckClient{
					kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
					onPublishCheck: func(req kernel.CheckSideEffectRequest) {
						if !removed {
							removed = true
							check(t, os.Rename(x.bare, moved))
						}
					},
				}
			}
			x.runMergeOn(x.nodeA, x.alice, client)
			if !tc.landOnOld {
				check(t, os.Rename(moved, x.bare))
			} else {
				x.f.advance(10 * time.Minute)
				x.f.sweep()
			}

			if tc.putCommitOnNew {
				gitIn(t, x.alice, "push", bare2, commitOID+":refs/heads/main")
			}

			// Replace or remove the registration while the push outcome is unknown.
			nextTarget := domain.PublicationTarget{Branch: "refs/heads/main", PublishTo: "git=" + bare2 + "#main"}
			if tc.removeToLocal {
				nextTarget.PublishTo = ""
			}
			_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
				Root:    x.alice,
				Targets: []domain.PublicationTarget{nextTarget},
			})
			check(t, err)

			x.runRecoveryOn(x.nodeB, x.bob)

			opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
			var se domain.SideEffect
			x.f.view(func(r store.Reader) error {
				var err error
				se, err = r.SideEffect(x.f.ctx(), opID)
				return err
			})
			if se.State != tc.wantState {
				t.Fatalf("resolved state = %s (ref=%s), want %s", se.State, se.ResultRef, tc.wantState)
			}
			if tc.wantState == domain.SideEffectCommitted && se.ResultRef != commitOID {
				t.Fatalf("resolved ref = %s, want %s", se.ResultRef, commitOID)
			}
			if !tc.putCommitOnNew {
				if tip := gitIn(t, bare2, "rev-parse", "refs/heads/main"); tip != base {
					t.Fatalf("recovery unexpectedly pushed to replacement remote: %s != %s", tip, base)
				}
			}
		})
	}
}

// TestSharedBranchPushIgnoresFollowTags covers Defect 3:
// user Git configuration with push.followTags=true must not push unregistered annotated tags.
func TestSharedBranchPushIgnoresFollowTags(t *testing.T) {
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	_, commitOID := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

	// Add an annotated tag on the candidate commit in Alice's checkout and enable push.followTags=true.
	gitIn(t, x.alice, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid",
		"tag", "-a", "v1.0.0", "-m", "unregistered release tag", commitOID)
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	writeTestFile(t, globalCfg, "[push]\n\tfollowTags = true\n\trecurseSubmodules = on-demand\n")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	x.runMergeOn(x.nodeA, x.alice, nil)

	if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != commitOID {
		t.Fatalf("bare main = %s, want %s", tip, commitOID)
	}
	if tags := gitIn(t, x.bare, "tag", "-l"); tags != "" {
		t.Fatalf("bare remote received unregistered tags: %q", tags)
	}
}

// TestSharedBranchReceiveLockRaceReplays covers Defect 4:
// when the bare branch advances between ref advertisement and ref update (e.g. from a hook),
// Git reports [remote rejected] cannot lock ref; the node must treat it as stale, replay,
// and land both changes on one linear line.
func TestSharedBranchReceiveLockRaceReplays(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	d, _ := x.deliverItemWithCheck("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n", "test -f alice.txt")

	// Prepare Bob's concurrent commit in bare under a side ref so the pre-receive hook can
	// advance refs/heads/main right between advertisement and ref update.
	bobWT := filepath.Join(t.TempDir(), "bob-concurrent")
	gitIn(t, t.TempDir(), "clone", x.bare, bobWT)
	gitIn(t, bobWT, "checkout", "main")
	writeTestFile(t, filepath.Join(bobWT, "bob-race.txt"), "bob race\n")
	gitIn(t, bobWT, "add", "bob-race.txt")
	gitIn(t, bobWT, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-m", "bob concurrent commit")
	bobCommit := gitIn(t, bobWT, "rev-parse", "HEAD")
	gitIn(t, bobWT, "push", x.bare, bobCommit+":refs/tmp/bob-race")

	sentinel := filepath.Join(t.TempDir(), "raced-once")
	hook := filepath.Join(x.bare, "hooks", "pre-receive")
	writeTestFile(t, hook, "#!/bin/sh\n"+
		"if [ ! -f "+sentinel+" ]; then\n"+
		"  touch "+sentinel+"\n"+
		"  unset GIT_QUARANTINE_PATH GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES\n"+
		"  git update-ref refs/heads/main "+bobCommit+" "+base+"\n"+
		"fi\n"+
		"exit 0\n")
	check(t, os.Chmod(hook, 0o755))

	x.runMergeOn(x.nodeA, x.alice, nil)

	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("expected pre-receive race hook to run: %v", err)
	}
	x.finishReplayMerge(x.nodeA, x.alice, d)
	bareTip := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	if merges := gitIn(t, x.bare, "rev-list", "--merges", base+".."+bareTip); merges != "" {
		t.Fatalf("expected linear history, got merge commits: %s", merges)
	}
	if count := gitIn(t, x.bare, "rev-list", "--count", base+".."+bareTip); count != "2" {
		t.Fatalf("expected 2 linear commits (bob race + alice replay), got %s", count)
	}
	if _, err := exec.Command("git", "-C", x.bare, "show", bareTip+":bob-race.txt").Output(); err != nil {
		t.Fatalf("bare main missing bob-race.txt: %v", err)
	}
	if _, err := exec.Command("git", "-C", x.bare, "show", bareTip+":alice.txt").Output(); err != nil {
		t.Fatalf("bare main missing alice.txt: %v", err)
	}
	if got := x.f.dossier(d.ID); got.State != domain.DossierConfirmed {
		t.Fatalf("dossier state = %s, want confirmed", got.State)
	}
}

// TestSharedBranchRewrittenBeforeVerifyNotConfirmed covers Defect 5:
// rewriting the shared branch before Bob verifies while Bob still has the old commit must not
// confirm the item, for both single-repository and multi-repository items.
func TestSharedBranchRewrittenBeforeVerifyNotConfirmed(t *testing.T) {
	t.Parallel()
	readProbeEvidence := func(t *testing.T, casRoot string, f *fleet, dossierID domain.ID) (domain.VerificationResult, string) {
		t.Helper()
		var probes []domain.ProbeResult
		f.view(func(r store.Reader) error {
			var err error
			probes, err = r.ProbeResults(f.ctx(), dossierID)
			return err
		})
		if len(probes) == 0 {
			t.Fatal("expected recorded probe result")
		}
		last := probes[len(probes)-1]
		objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
		check(t, err)
		data, err := objects.Get(f.ctx(), last.EvidenceSHA256)
		check(t, err)
		return last.Result, string(data)
	}

	t.Run("single_repo", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		d, _ := x.deliverItemWithCheck("Alice change", x.nodeA, x.alice, x.emptyDeliveryBase(), "alice.txt", "alice\n", "test -f alice.txt")

		x.runMergeOn(x.nodeA, x.alice, nil)
		landedOID := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		// Bob fetches bare main so Bob still has landedOID locally even after rewrite.
		gitIn(t, x.bob, "fetch", "--no-tags", x.bare, "refs/heads/main")

		// Rewrite bare main to a commit that does not contain landedOID.
		rewriteWT := filepath.Join(t.TempDir(), "rewrite")
		gitIn(t, t.TempDir(), "clone", x.bare, rewriteWT)
		gitIn(t, rewriteWT, "checkout", "-B", "main", base)
		writeTestFile(t, filepath.Join(rewriteWT, "other.txt"), "rewritten\n")
		gitIn(t, rewriteWT, "add", "other.txt")
		gitIn(t, rewriteWT, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-m", "rewrite main")
		gitIn(t, rewriteWT, "push", "--force", x.bare, "HEAD:refs/heads/main")

		// Bob runs post-merge verification.
		worked, err := x.newAgent(x.nodeB, x.bob, nil).RunOnce(x.f.ctx())
		check(t, err)
		if !worked {
			t.Fatal("expected Bob to run post-merge verifier")
		}
		if got := x.f.dossier(d.ID); got.State == domain.DossierConfirmed {
			t.Fatalf("dossier was confirmed despite shared branch rewrite excluding %s", landedOID)
		}
		res, evidence := readProbeEvidence(t, x.cas, x.f, d.ID)
		if res != domain.VerificationInconclusive {
			t.Fatalf("probe result = %s, want inconclusive (evidence: %s)", res, evidence)
		}
		for _, want := range []string{string(x.repo.ID), "main", landedOID} {
			if !strings.Contains(evidence, want) {
				t.Fatalf("probe evidence missing %q: %s", want, evidence)
			}
		}
	})

	t.Run("multi_repo_one_rewritten", func(t *testing.T) {
		f := newFleet(t)
		f.setCap(1000)
		dir := t.TempDir()
		casRoot := t.TempDir()

		initRepo := func(name string) (bare, alice, bob, base string, repo domain.Repository) {
			bare = filepath.Join(dir, name+".git")
			alice = filepath.Join(dir, "alice-"+name)
			bob = filepath.Join(dir, "bob-"+name)
			gitIn(t, dir, "init", "--bare", bare)
			gitIn(t, dir, "clone", bare, alice)
			gitIn(t, alice, "checkout", "-B", "main")
			writeTestFile(t, filepath.Join(alice, "base.txt"), name+"\n")
			gitIn(t, alice, "add", "base.txt")
			gitIn(t, alice, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "base "+name)
			gitIn(t, alice, "push", "-u", "origin", "main")
			base = gitIn(t, bare, "rev-parse", "refs/heads/main")
			gitIn(t, dir, "clone", bare, bob)
			gitIn(t, bob, "checkout", "main")
			var err error
			repo, err = f.l0.RegisterRepositoryWithOptions(f.ctx(), owner, work.RegisterRequest{
				Root:    alice,
				All:     true,
				Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + bare + "#main"}},
			})
			check(t, err)
			check(t, merge.ProtectRepository(f.ctx(), alice))
			check(t, merge.ProtectRepository(f.ctx(), bob))
			return
		}

		bare1, alice1, bob1, _, repo1 := initRepo("svc-a")
		bare2, alice2, bob2, base2, repo2 := initRepo("svc-b")

		nodeA := f.registerNode("node-alice", []domain.ID{repo1.ID, repo2.ID})
		nodeB := f.registerNode("node-bob", []domain.ID{repo1.ID, repo2.ID})
		for _, id := range []domain.ID{nodeA.ID, nodeB.ID} {
			f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
			f.heartbeat(id, nil)
		}

		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID: f.kr(), Owner: owner.ID,
			Intent: domain.IntentDraft{
				Goal:       "Update both services",
				Acceptance: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
			},
			RepoTargets: []domain.RepoTarget{{RepoID: repo1.ID}, {RepoID: repo2.ID}},
		})
		check(t, err)
		f.sweep()

		pull := func(role domain.RunRole) domain.Run {
			res, err := f.l0.PullLease(f.ctx(), nodePrincipal(nodeA.ID), kernel.PullLeaseRequest{NodeID: nodeA.ID})
			check(t, err)
			if !res.Leased || res.Run == nil {
				t.Fatalf("expected %s lease", role)
			}
			f.nonces[res.Run.ID] = res.LeaseNonce
			return *res.Run
		}

		wRun := pull(domain.RunWorker)
		makeCommit := func(checkout, file, body string) (domain.Artifact, string) {
			branch := "fleet/" + string(d.ID) + "/" + string(wRun.ID)
			wt := filepath.Join(t.TempDir(), "wt")
			gitIn(t, checkout, "clone", "--no-hardlinks", checkout, wt)
			gitIn(t, wt, "checkout", "-b", branch, "refs/heads/main")
			writeTestFile(t, filepath.Join(wt, file), body)
			gitIn(t, wt, "add", file)
			gitIn(t, wt, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "update "+file)
			oid := gitIn(t, wt, "rev-parse", "HEAD")
			gitIn(t, checkout, "fetch", "--no-tags", wt, "+HEAD:refs/heads/"+branch)
			art, err := plugin.PutCommit(casRoot, oid)
			check(t, err)
			return art, oid
		}
		art1, _ := makeCommit(alice1, "a.txt", "a\n")
		art2, landed2 := makeCommit(alice2, "b.txt", "b\n")
		deliveries := []domain.RepositoryDelivery{
			{RepoID: repo1.ID, CommitSHA256: art1.SHA256},
			{RepoID: repo2.ID, CommitSHA256: art2.SHA256},
		}
		manifest, err := plugin.PutDelivery(casRoot, deliveries)
		check(t, err)
		f.receipt(nodeA.ID, wRun, kernel.RunReceipt{
			Outcome: domain.RunSucceeded, DeliverySHA256: &manifest.SHA256, RepoDeliveries: deliveries,
			Artifacts: []domain.Artifact{manifest, art1, art2}, ChangedPaths: []string{"1-alice-svc-a/a.txt", "2-alice-svc-b/b.txt"},
		})

		reviewer := pull(domain.RunReviewer)
		f.approveReview(nodeA.ID, reviewer, manifest.SHA256, nil)
		verifier := pull(domain.RunVerifier)
		evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "pass multi")
		f.succeed(nodeA.ID, verifier, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
			DeliverySHA256: manifest.SHA256, CheckID: "probe", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
		}}, 0)
		for _, id := range []domain.ID{repo1.ID, repo2.ID} {
			target := merge.RepositoryTarget(id, "refs/heads/main")
			op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
			ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
				Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: "side_effect_authorization:" + string(op),
				Question:     "Approve merge for " + string(id), Options: []string{"approve", "deny"},
			})
			check(t, err)
			_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
			check(t, err)
		}
		f.sweep()

		clientA := kernelClient{f: f, node: nodePrincipal(nodeA.ID)}
		agA := nodeagent.New(nodeagent.Config{
			NodeID: nodeA.ID, CASRoot: casRoot,
			RepoRoots: map[domain.ID]string{repo1.ID: alice1, repo2.ID: alice2},
			StateDir:  t.TempDir(),
		}, clientA, nil, nodeagent.NewGitWorktreeManager(t.TempDir()),
			merge.NewRunner(nodeagent.NewLocalGit(clientA), nodeagent.NewFence(clientA)),
			plugin.NewCommandVerifier(casRoot), f.clock)
		worked, err := agA.RunOnce(f.ctx())
		check(t, err)
		if !worked {
			t.Fatal("expected nodeA to merge both repos")
		}

		// Bob fetches both bare remotes so Bob still has both commits locally.
		gitIn(t, bob1, "fetch", "--no-tags", bare1, "refs/heads/main")
		gitIn(t, bob2, "fetch", "--no-tags", bare2, "refs/heads/main")

		// Rewrite ONLY bare2's main branch, leaving bare1 untouched.
		rewriteWT := filepath.Join(t.TempDir(), "rewrite2")
		gitIn(t, t.TempDir(), "clone", bare2, rewriteWT)
		gitIn(t, rewriteWT, "checkout", "-B", "main", base2)
		writeTestFile(t, filepath.Join(rewriteWT, "other2.txt"), "rewritten2\n")
		gitIn(t, rewriteWT, "add", "other2.txt")
		gitIn(t, rewriteWT, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-m", "rewrite bare2")
		gitIn(t, rewriteWT, "push", "--force", bare2, "HEAD:refs/heads/main")

		clientB := kernelClient{f: f, node: nodePrincipal(nodeB.ID)}
		agB := nodeagent.New(nodeagent.Config{
			NodeID: nodeB.ID, CASRoot: casRoot,
			RepoRoots: map[domain.ID]string{repo1.ID: bob1, repo2.ID: bob2},
			StateDir:  t.TempDir(),
		}, clientB, nil, nodeagent.NewGitWorktreeManager(t.TempDir()),
			merge.NewRunner(nodeagent.NewLocalGit(clientB), nodeagent.NewFence(clientB)),
			plugin.NewCommandVerifier(casRoot), f.clock)
		worked, err = agB.RunOnce(f.ctx())
		check(t, err)
		if !worked {
			t.Fatal("expected nodeB to run post-merge verifier")
		}
		if got := f.dossier(d.ID); got.State == domain.DossierConfirmed {
			t.Fatalf("multi-repo dossier was confirmed despite %s rewrite excluding %s", repo2.ID, landed2)
		}
		res, evidenceText := readProbeEvidence(t, casRoot, f, d.ID)
		if res != domain.VerificationInconclusive {
			t.Fatalf("probe result = %s, want inconclusive (evidence: %s)", res, evidenceText)
		}
		for _, want := range []string{string(repo2.ID), "main", landed2} {
			if !strings.Contains(evidenceText, want) {
				t.Fatalf("probe evidence missing %q: %s", want, evidenceText)
			}
		}
	})
}

// TestSharedBranchDuplicateBranchRefused covers registering the same branch twice in any form.
func TestSharedBranchDuplicateBranchRefused(t *testing.T) {
	x := newSharedGitFixture(t, false)
	bare2 := filepath.Join(t.TempDir(), "remote2.git")
	gitIn(t, t.TempDir(), "clone", "--bare", x.bare, bare2)

	cases := []struct {
		name    string
		targets []domain.PublicationTarget
	}{
		{
			name: "local_then_shared",
			targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main"},
				{Branch: "refs/heads/main", PublishTo: "git=" + x.bare + "#main"},
			},
		},
		{
			name: "shared_then_local",
			targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main", PublishTo: "git=" + x.bare + "#main"},
				{Branch: "refs/heads/main"},
			},
		},
		{
			name: "publisher_then_shared",
			targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main", PublishTo: "gh=alice/project:main"},
				{Branch: "refs/heads/main", PublishTo: "git=" + x.bare + "#main"},
			},
		},
		{
			name: "shared_then_shared",
			targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main", PublishTo: "git=" + x.bare + "#main"},
				{Branch: "refs/heads/main", PublishTo: "git=" + bare2 + "#main"},
			},
		},
		{
			name: "local_then_local",
			targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main"},
				{Branch: "refs/heads/main"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
				Root:    x.alice,
				Targets: tc.targets,
			})
			if !errors.Is(err, kernel.ErrInvalid) {
				t.Fatalf("RegisterRepositoryWithOptions(%s) err = %v, want ErrInvalid", tc.name, err)
			}
		})
	}
}

// TestSharedBranchPostMergeVerifyUsesRecordedTargetNotCurrentRegistration covers that
// post-merge verification reads the target recorded with the merge operation rather than
// the repository's current registration.
func TestSharedBranchPostMergeVerifyUsesRecordedTargetNotCurrentRegistration(t *testing.T) {
	t.Parallel()
	t.Run("shared_landed_then_changed_to_other_remote", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		bare2 := filepath.Join(t.TempDir(), "remote2.git")
		gitIn(t, t.TempDir(), "clone", "--bare", x.bare, bare2)
		d, _ := x.deliverItemWithCheck("Alice change", x.nodeA, x.alice, x.emptyDeliveryBase(), "alice.txt", "alice\n", "test -f alice.txt")

		x.runMergeOn(x.nodeA, x.alice, nil)

		// Replace registration to bare2 (which does not have Alice's commit) before Bob verifies.
		_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
			Root:    x.alice,
			Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + bare2 + "#main"}},
		})
		check(t, err)

		worked, err := x.newAgent(x.nodeB, x.bob, nil).RunOnce(x.f.ctx())
		check(t, err)
		if !worked {
			t.Fatal("expected Bob to run post-merge verifier")
		}
		if got := x.f.dossier(d.ID); got.State != domain.DossierConfirmed {
			t.Fatalf("dossier state = %s, want confirmed against recorded remote bare1", got.State)
		}
	})

	t.Run("shared_landed_then_changed_to_local_and_rewritten", func(t *testing.T) {
		x := newSharedGitFixture(t, true)
		base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		d, _ := x.deliverItemWithCheck("Alice change", x.nodeA, x.alice, x.emptyDeliveryBase(), "alice.txt", "alice\n", "test -f alice.txt")

		x.runMergeOn(x.nodeA, x.alice, nil)
		landedOID := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
		// Bob caches landedOID locally, then bare1 is rewritten to drop it, and registration changes to local.
		gitIn(t, x.bob, "fetch", "--no-tags", x.bare, "refs/heads/main")
		rewriteWT := filepath.Join(t.TempDir(), "rewrite")
		gitIn(t, t.TempDir(), "clone", x.bare, rewriteWT)
		gitIn(t, rewriteWT, "checkout", "-B", "main", base)
		writeTestFile(t, filepath.Join(rewriteWT, "other.txt"), "rewritten\n")
		gitIn(t, rewriteWT, "add", "other.txt")
		gitIn(t, rewriteWT, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-m", "rewrite")
		gitIn(t, rewriteWT, "push", "--force", x.bare, "HEAD:refs/heads/main")

		_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
			Root:    x.alice,
			Targets: []domain.PublicationTarget{{Branch: "refs/heads/main"}},
		})
		check(t, err)

		worked, err := x.newAgent(x.nodeB, x.bob, nil).RunOnce(x.f.ctx())
		check(t, err)
		if !worked {
			t.Fatal("expected Bob to run post-merge verifier")
		}
		if got := x.f.dossier(d.ID); got.State == domain.DossierConfirmed {
			t.Fatalf("dossier was confirmed despite rewrite on recorded remote (%s) after target changed to local", landedOID)
		}
	})

	t.Run("local_landed_then_changed_to_shared", func(t *testing.T) {
		x := newSharedGitFixture(t, false)
		d, _ := x.deliverItemWithCheck("Alice local change", x.nodeA, x.alice, x.emptyDeliveryBase(), "alice.txt", "alice\n", "test -f alice.txt")

		x.runMergeOn(x.nodeA, x.alice, nil)

		// Register bare1 AFTER the local merge landed (bare1 does not have Alice's commit).
		_, err := x.f.l0.RegisterRepositoryWithOptions(x.f.ctx(), owner, work.RegisterRequest{
			Root:    x.alice,
			Targets: []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "git=" + x.bare + "#main"}},
		})
		check(t, err)

		worked, err := x.newAgent(x.nodeA, x.alice, nil).RunOnce(x.f.ctx())
		check(t, err)
		if !worked {
			t.Fatal("expected nodeA to run post-merge verifier")
		}
		if got := x.f.dossier(d.ID); got.State != domain.DossierConfirmed {
			t.Fatalf("locally-landed dossier state = %s, want confirmed even after shared target registered later", got.State)
		}
	})
}

// TestSharedBranchPushInsteadOfStopsWithoutPushing covers that a user pushInsteadOf rewrite
// sending fetch and push to different URLs stops as an environment error and pushes nothing.
func TestSharedBranchPushInsteadOfStopsWithoutPushing(t *testing.T) {
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	bare2 := filepath.Join(t.TempDir(), "remote2.git")
	gitIn(t, t.TempDir(), "clone", "--bare", x.bare, bare2)
	d, _ := x.deliverItem("Alice change", x.nodeA, x.alice, base, "alice.txt", "alice\n")

	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	writeTestFile(t, globalCfg, "[url \""+bare2+"\"]\n\tpushInsteadOf = "+x.bare+"\n")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	x.runMergeOn(x.nodeA, x.alice, nil)

	if tip := gitIn(t, x.bare, "rev-parse", "refs/heads/main"); tip != base {
		t.Fatalf("bare1 moved despite pushInsteadOf: %s != %s", tip, base)
	}
	if tip := gitIn(t, bare2, "rev-parse", "refs/heads/main"); tip != base {
		t.Fatalf("bare2 moved despite pushInsteadOf: %s != %s", tip, base)
	}
	var runs []domain.Run
	x.f.view(func(r store.Reader) error {
		var err error
		runs, err = r.Runs(x.f.ctx(), &d.ID)
		return err
	})
	found := false
	for _, r := range runs {
		if r.Role == domain.RunMerge && r.Outcome != nil && *r.Outcome == domain.RunFailed {
			found = true
		}
	}
	if !found {
		t.Fatal("expected merge run to fail as environment error on pushInsteadOf divergence")
	}
}

type resolveCancelClient struct {
	kernelClient
	onResolve  func()
	maxEmpty   int
	emptyBeats int
}

func (c *resolveCancelClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := c.kernelClient.Heartbeat(ctx, req)
	if err == nil && len(res.External) == 0 {
		c.emptyBeats++
		if c.maxEmpty > 0 && c.emptyBeats >= c.maxEmpty && c.onResolve != nil {
			c.onResolve()
		}
	}
	return res, err
}

func (c *resolveCancelClient) ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	se, err := c.kernelClient.ResolveSideEffect(ctx, req)
	if err == nil && c.onResolve != nil {
		c.onResolve()
	}
	return se, err
}
