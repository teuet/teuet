package nodeagent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

func raceCandidate(tip string) merge.Candidate {
	return merge.Candidate{
		DossierID: "delivery", RunID: "worker", IntentRev: 1, Branch: "fleet/delivery", CommitOID: tip, TargetRef: "refs/heads/main",
	}
}

// Main moves between approval and publish: the merge run must rebuild onto the new tip and
// publish from the same Execute call, never releasing the grant as fence_rejected for a
// race it can resolve itself (SPEC §4.9).
func TestMergeRaceRecordsNotApplied(t *testing.T) {
	root := testRepository(t)
	tip := deliver(t, root, "fleet/delivery", "main", "delivery.txt", "d", "A <a@example.invalid>")
	testGit(t, root, "checkout", "main")
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	var moved string
	fence := &advancingFence{Fence: NewFence(client), advance: func() {
		testGit(t, root, "commit", "--allow-empty", "-m", "other dossier merged")
		moved = testGit(t, root, "rev-parse", "main")
	}}
	runner := merge.NewRunner(NewLocalGit(client), fence)

	res, err := runner.Execute(t.Context(), root, "merge-1", 1, "", raceCandidate(tip))
	if err != nil {
		t.Fatal(err)
	}
	if res.State != domain.SideEffectCommitted {
		t.Fatalf("result = %+v, want a clean auto-rebased commit, no rejection", res)
	}
	// The delivery landed replayed onto the concurrent commit, not onto the base it was
	// originally built from: the runner refetched and replayed before the
	// second push.
	if got := testGit(t, root, "rev-parse", "main~1"); got != moved {
		t.Fatalf("main~1 = %s, want the concurrent tip %s", got, moved)
	}
	if len(client.recordSideEffect) != 1 || client.recordSideEffect[0].State != domain.SideEffectCommitted {
		t.Fatalf("recorded = %+v, want exactly one committed outcome and no stale-base rejection", client.recordSideEffect)
	}
	last := client.checkRequests[len(client.checkRequests)-1].Publish
	if last == nil || last.NotAppliedOID != tip || last.NewOID != res.PublishedOID {
		t.Fatalf("final publication = %+v, want stale candidate %s and published head %s", last, tip, res.PublishedOID)
	}
}

func TestAlreadyPresentIgnoresTargetMessage(t *testing.T) {
	t.Run("target", func(t *testing.T) {
		root, delivery, _ := alreadyPresentDelivery(t, "wi"+"p: earlier delivery")
		client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
		runner := merge.NewRunner(NewLocalGit(client), NewFence(client))
		res, err := runner.Execute(t.Context(), root, "merge-1", 1, "", raceCandidate(delivery))
		if err != nil || res.State != domain.SideEffectCommitted {
			t.Fatalf("merge = %+v, %v, want committed", res, err)
		}
	})

	t.Run("earlier delivery commit", func(t *testing.T) {
		root := testRepository(t)
		testGit(t, root, "checkout", "-b", "fleet/delivery")
		writeFile(t, root, "first.txt", "first")
		testGit(t, root, "add", "first.txt")
		testGit(t, root, "commit", "-m", "wi"+"p: first commit")
		delivery := deliver(t, root, "", "", "second.txt", "second", "alice <alice@example.invalid>")
		testGit(t, root, "checkout", "main")
		client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
		runner := merge.NewRunner(NewLocalGit(client), NewFence(client))
		res, err := runner.Execute(t.Context(), root, "merge-1", 1, "", raceCandidate(delivery))
		if err != nil || res.State != domain.SideEffectFenceRejected || len(client.recordSideEffect) != 1 ||
			client.recordSideEffect[0].Reason != merge.ReasonForbiddenCommitMessage {
			t.Fatalf("merge = %+v, %v, outcomes = %+v, want forbidden message rejection", res, err, client.recordSideEffect)
		}
	})
}

func TestAlreadyPresentRecordsNoLanding(t *testing.T) {
	root, delivery, tip := alreadyPresentDelivery(t, "earlier delivery")
	ctx := t.Context()
	l0, db, d, actor, run, nonce := leaseTestMerge(t, root, nil,
		domain.Check{ID: "probe", Kind: domain.CheckProbe, Spec: "git diff --check", Required: true})
	client := &kernelForwardingClient{fakeKernelClient: &fakeKernelClient{}, l0: l0, actor: actor}
	candidate := raceCandidate(delivery)
	candidate.DossierID, candidate.RunID, candidate.IntentRev = d.ID, run.ID, d.Intent.Rev
	runner := merge.NewRunner(NewLocalGit(client), NewFence(client))
	res, err := runner.Execute(WithLeaseNonce(ctx, nonce), root, run.ID, run.LeaseEpoch, "", candidate)
	if err != nil || res.State != domain.SideEffectCommitted || res.PublishedOID != "" {
		t.Fatalf("merge = %+v, %v, want committed without a published commit", res, err)
	}
	op := merge.FenceRequest(run.ID, run.LeaseEpoch, candidate).OpID
	if err := db.View(ctx, func(r store.Reader) error {
		se, err := r.SideEffect(ctx, op)
		if err == nil && (se.State != domain.SideEffectCommitted || se.ResultRef != tip || se.Reason != "already present on the branch") {
			t.Errorf("side effect = %+v, want committed as already present", se)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if replayed, err := runner.Execute(WithLeaseNonce(ctx, nonce), root, run.ID, run.LeaseEpoch, "", candidate); err != nil || replayed != res {
		t.Fatalf("retry = %+v, %v, want %+v", replayed, err, res)
	}
	if marker, err := merge.ReadOperation(ctx, root, op); err != nil || marker != "" {
		t.Fatalf("operation ref = %q, %v, want no publication marker", marker, err)
	}
	if head := testGit(t, root, "rev-parse", "main"); head != tip {
		t.Fatalf("main = %s, want %s", head, tip)
	}
	view, err := l0.DossierView(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.LandedCommits) != 0 || len(view.SideEffects) != 1 || view.SideEffects[0].ResultRef != "" ||
		view.SideEffects[0].Reason != "already present on the branch" {
		t.Fatalf("view commits = %+v, side effects = %+v, want already present without a commit", view.LandedCommits, view.SideEffects)
	}
	if _, err := l0.RecordReceipt(ctx, actor, kernel.RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}); err != nil {
		t.Fatal(err)
	}
	reviewer, _ := pullKernelRole(t, ctx, l0, actor, actor.ID, domain.RunReviewer)
	if _, err := l0.RecordReceipt(ctx, actor, kernel.RunReceipt{
		RunID: reviewer.ID, LeaseEpoch: reviewer.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{fixtureKernelArtifact(domain.ArtifactReview, "approved")},
		Review:    &kernel.ReviewDisposition{ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: domain.DecisionApprove},
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := l0.Dossier(ctx, d.ID)
	if err != nil || pending.State != domain.DossierDelivered {
		t.Fatalf("dossier state = %s, %v, want delivered before verification", pending.State, err)
	}
	verifier, _ := pullKernelRole(t, ctx, l0, actor, actor.ID, domain.RunVerifier)
	log := fixtureKernelArtifact(domain.ArtifactLog, "probe passed")
	if _, err := l0.RecordReceipt(ctx, actor, kernel.RunReceipt{
		RunID: verifier.ID, LeaseEpoch: verifier.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{log}, Probes: []kernel.ProbeEvidence{{
			CheckID: "probe", DeliverySHA256: d.Delivery.ArtifactSHA256, EvidenceSHA256: log.SHA256, Result: domain.VerificationPass,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	confirmed, err := l0.Dossier(ctx, d.ID)
	if err != nil || confirmed.State != domain.DossierConfirmed {
		t.Fatalf("dossier state = %s, %v, want confirmed", confirmed.State, err)
	}
}

func alreadyPresentDelivery(t *testing.T, tipMessage string) (root, delivery, tip string) {
	t.Helper()
	root = testRepository(t)
	delivery = deliver(t, root, "fleet/delivery", "main", "delivery.txt", "d", "alice <alice@example.invalid>")
	testGit(t, root, "checkout", "main")
	testGit(t, root, "cherry-pick", delivery)
	testGit(t, root, "commit", "--amend", "-m", tipMessage)
	return root, delivery, testGit(t, root, "rev-parse", "main")
}

// A failure before any ref update (here: the temporary ref cannot be built) is not applied.
func TestMergeRaceFailureBeforeUpdateIsNotApplied(t *testing.T) {
	root := testRepository(t)
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	runner := merge.NewRunner(NewLocalGit(client), NewFence(client))
	candidate := raceCandidate(strings.Repeat("a", 40)) // not a commit: applying it fails
	if _, err := runner.Execute(t.Context(), root, "merge-1", 1, "", candidate); err == nil {
		t.Fatal("expected an apply failure")
	}
	if len(client.recordSideEffect) != 1 || client.recordSideEffect[0].State != domain.SideEffectFenceRejected {
		t.Fatalf("recorded = %+v, want one fence_rejected", client.recordSideEffect)
	}
}

// unreadableGit loses the push reply and cannot read the target back afterwards.
type unreadableGit struct{ merge.Git }

func (unreadableGit) PushFastForward(context.Context, string, string, string, domain.Hash) (string, error) {
	return "", merge.ErrOutcomeUnknown
}

func (unreadableGit) QueryOpID(context.Context, string, string, domain.Hash) (bool, bool, string, error) {
	return false, false, "", errors.New("target unreadable")
}

func TestMergeRaceUnreadablePostUpdateStaysUnknown(t *testing.T) {
	root := testRepository(t)
	tip := deliver(t, root, "fleet/delivery", "main", "delivery.txt", "d", "A <a@example.invalid>")
	testGit(t, root, "checkout", "main")
	client := &fakeKernelClient{checkResult: kernel.CheckSideEffectResult{Allowed: true}}
	// QueryOpID fails only after the push, so preflight must see a readable target.
	git := &lateUnreadable{unreadableGit{NewLocalGit(client)}, 0}
	runner := merge.NewRunner(git, NewFence(client))
	res, err := runner.Execute(t.Context(), root, "merge-1", 1, "", raceCandidate(tip))
	if !errors.Is(err, merge.ErrOutcomeUnknown) || res.State != domain.SideEffectOutcomeUnknown {
		t.Fatalf("err = %v, result = %+v, want outcome unknown", err, res)
	}
	last := client.recordSideEffect[len(client.recordSideEffect)-1]
	if last.State != domain.SideEffectOutcomeUnknown {
		t.Fatalf("recorded = %+v, want outcome_unknown", client.recordSideEffect)
	}
}

type lateUnreadable struct {
	unreadableGit
	queries int
}

func (g *lateUnreadable) QueryOpID(ctx context.Context, root, ref string, op domain.Hash) (bool, bool, string, error) {
	g.queries++
	if g.queries <= 2 { // preflight and the pre-push check
		return g.Git.QueryOpID(ctx, root, ref, op)
	}
	return g.unreadableGit.QueryOpID(ctx, root, ref, op)
}

// kernelForwardingClient is a KernelClient that forwards the two calls the merge runner
// actually makes against the fence -- CheckSideEffect and RecordSideEffect -- to a real
// kernel.Service, so a genuine replay conflict's confirmed report is routed by L0 itself
// rather than only recorded on a fake request (dossier goal, requirement 3). Every other
// KernelClient method falls back to the embedded fake, since Execute never calls them.
type kernelForwardingClient struct {
	*fakeKernelClient
	l0        kernel.Service
	actor     domain.Principal
	recordErr error // loses every recorded publication, as a node that dies after publishing
}

func (c *kernelForwardingClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	return c.l0.Heartbeat(ctx, c.actor, req)
}

func (c *kernelForwardingClient) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	return c.l0.LiveMessages(ctx, c.actor, req)
}

func (c *kernelForwardingClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	return c.l0.PullLease(ctx, c.actor, req)
}

func (c *kernelForwardingClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	return c.l0.RecordReceipt(ctx, c.actor, req)
}

func (c *kernelForwardingClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	return c.l0.CheckSideEffect(ctx, c.actor, req)
}

func (c *kernelForwardingClient) ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	return c.l0.ResolveSideEffect(ctx, c.actor, req)
}

func (c *kernelForwardingClient) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	if c.recordErr != nil {
		return domain.SideEffect{}, c.recordErr
	}
	return c.l0.RecordSideEffect(ctx, c.actor, req)
}

// pullKernelRole pulls leases from a real kernel.Service until it sees one for role,
// returning the leased run and its plaintext nonce (the same loop integration/fleet_harness_test.go's
// pullRole uses against the fake-store fleet fixture, here against a real store).
func pullKernelRole(t *testing.T, ctx context.Context, l0 kernel.Service, actor domain.Principal, nodeID domain.ID, role domain.RunRole) (domain.Run, string) {
	t.Helper()
	for range 6 {
		res, err := l0.PullLease(ctx, actor, kernel.PullLeaseRequest{NodeID: nodeID})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Leased || res.Run == nil {
			t.Fatalf("pull returned no %s lease", role)
		}
		if res.Run.Role == role {
			return *res.Run, res.LeaseNonce
		}
	}
	t.Fatalf("did not pull a %s run", role)
	return domain.Run{}, ""
}

func fixtureKernelArtifact(kind domain.ArtifactType, content string) domain.Artifact {
	hash := domain.Hash(fmt.Sprintf("%x", sha256.Sum256([]byte(string(kind)+"\x001\x00"+content))))
	return domain.Artifact{
		SHA256: hash, Type: kind, SchemaVer: 1, CASRef: "cas:sha256:" + string(hash),
		Size: int64(len(content)), RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
}

// rejectedConflictingMerge drives two deliveries that touch the same file through a real kernel
// over a real (SQLite) store: the other delivery lands on main first, then this dossier's
// delivery is worked, reviewed and merged by the production runner, which rejects it as a
// confirmed conflict, and the merge run reports the receipt a real node sends. caps are the
// fleet's declared models.
func rejectedConflictingMerge(t *testing.T, caps []domain.ModelCapability) (kernel.Service, store.Database, domain.Dossier, domain.Principal, domain.ID) {
	t.Helper()
	root := testRepository(t)
	tip := deliver(t, root, "fleet/delivery", "main", "conflict.txt", "delivery", "alice <alice@example.invalid>")
	testGit(t, root, "checkout", "main")
	deliver(t, root, "other", "main", "conflict.txt", "other", "bob <bob@example.invalid>")
	testGit(t, root, "checkout", "main")
	testGit(t, root, "merge", "--ff-only", "other")

	ctx := t.Context()
	l0, db, d, nodeActor, mergeRun, mergeNonce := leaseTestMerge(t, root, caps)

	client := &kernelForwardingClient{fakeKernelClient: &fakeKernelClient{}, l0: l0, actor: nodeActor}
	runner := merge.NewRunner(NewLocalGit(client), NewFence(client))
	runCtx := WithLeaseNonce(ctx, mergeNonce)
	candidate := merge.Candidate{
		DossierID: d.ID, RunID: mergeRun.ID, IntentRev: d.Intent.Rev, Branch: "fleet/delivery", CommitOID: tip, TargetRef: "refs/heads/main",
	}
	result, err := runner.Execute(runCtx, root, mergeRun.ID, mergeRun.LeaseEpoch, "", candidate)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != domain.SideEffectFenceRejected {
		t.Fatalf("result = %+v, want the conflicting delivery rejected", result)
	}

	// The merge run's own overall receipt arrives after the side-effect report, the same
	// two-call shape a real node agent reports; the rework decision (below) is already made
	// by RecordSideEffect, inside Execute, before this ever lands.
	if _, err := l0.RecordReceipt(ctx, nodeActor, kernel.RunReceipt{
		RunID: mergeRun.ID, LeaseEpoch: mergeRun.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: "failure", ErrorMessage: "merge batch rejected",
	}); err != nil {
		t.Fatal(err)
	}
	if d, err = l0.Dossier(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	return l0, db, d, nodeActor, nodeActor.ID
}

func leaseTestMerge(t *testing.T, root string, caps []domain.ModelCapability, checks ...domain.Check) (kernel.Service, store.Database, domain.Dossier, domain.Principal, domain.Run, string) {
	t.Helper()

	ctx := t.Context()
	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	db := openTestLedger(t)
	ids := &testIDs{}
	cfg := kernel.Config{
		Audit: testutil.QuietAudit{Engine: audit.New(ids)},
	}
	l0 := kernel.New(db, fixedClock{baseTime}, ids, cfg, steer.New(ids), work.New(ids))

	obj, err := l0.CreateObjective(ctx, owner, "Merge a delivery", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := l0.CreateKeyResult(ctx, owner, obj.ID, "Settle a merge against the current branch")
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := observer.NewGit(t.TempDir()).Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := l0.RegisterRepositoryWithOptions(ctx, owner, work.RegisterRequest{Root: repoRoot, All: true})
	if err != nil {
		t.Fatal(err)
	}

	nodeID := domain.ID("node-1")
	nodeActor := domain.Principal{ID: nodeID, Kind: domain.PrincipalNode}
	if _, err := l0.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
		ID: nodeID, Owner: owner.ID, TokenHash: domain.Hash(strings.Repeat("a", 64)),
		AcceptFrom: []domain.ID{owner.ID}, Repos: []domain.ID{repo.ID}, Runtimes: []string{"fake"},
		QuotaSharing: domain.QuotaOwnOnly,
	}); err != nil {
		t.Fatal(err)
	}
	remaining, capacity := 8, 8
	if caps == nil {
		caps = []domain.ModelCapability{{Name: "low", Tier: domain.TierLow}, {Name: "mid", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}
	}
	if _, err := l0.ReportProbe(ctx, nodeActor, kernel.ReportProbeRequest{
		PoolID: "pool-1", NodeID: nodeID, Runtime: "fake", ModelCapabilities: caps,
		AllowedRepos: []domain.ID{repo.ID}, OK: true, RemainingUnits: &remaining, CapacityUnits: &capacity,
	}); err != nil {
		t.Fatal(err)
	}

	d, err := l0.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID,
		Intent:      domain.IntentDraft{Goal: "Deliver a change", Acceptance: checks},
		RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"delivery.txt", "conflict.txt"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := l0.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	worker, _ := pullKernelRole(t, ctx, l0, nodeActor, nodeID, domain.RunWorker)
	delivery := fixtureKernelArtifact(domain.ArtifactCommit, "d")
	if _, err := l0.RecordReceipt(ctx, nodeActor, kernel.RunReceipt{
		RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{delivery}, DeliverySHA256: &delivery.SHA256,
		DeliveryBases: map[domain.ID]string{repo.ID: testGit(t, root, "merge-base", "main", "fleet/delivery")},
	}); err != nil {
		t.Fatal(err)
	}

	d, err = l0.Dossier(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.State != domain.DossierDelivered {
		t.Fatalf("dossier state = %s, want delivered before the merge run leases", d.State)
	}

	mergeRun, mergeNonce := pullKernelRole(t, ctx, l0, nodeActor, nodeID, domain.RunMerge)

	return l0, db, d, nodeActor, mergeRun, mergeNonce
}

// TestRealRunnerConflictingDeliveryGoesToRework covers the fix-forward of W74 (dossier goal):
// the production speculative-rejection path replays a genuinely conflicting delivery onto the
// current tip right away, confirms the textual conflict, and reports it, and L0 routes the real
// dossier to rebase-only rework on this very first rejection -- not merely a flag on a stubbed
// kernel request.
func TestRealRunnerConflictingDeliveryGoesToRework(t *testing.T) {
	ctx := t.Context()
	_, db, d, _, _ := rejectedConflictingMerge(t, nil)

	// L0 must route the real dossier to rework on this very first confirmed conflict
	// (dossier goal, requirement 3): running again, exactly one worker run carrying rework
	// provenance queued, no fresh merge run, and no open Ask -- the same assertions
	// TestSpeculativeConflictReworkOnFirstRejection (internal/kernel/merge_speculative_requeue_test.go)
	// makes for a stubbed report.
	if d.State != domain.DossierRunning {
		t.Fatalf("dossier state = %s, want running after a confirmed conflict", d.State)
	}
	if d.WaitingOn == domain.WaitHuman {
		t.Fatal("a confirmed conflict held the dossier on a human instead of rebasing")
	}

	var runs []domain.Run
	if err := db.View(ctx, func(r store.Reader) error {
		var err error
		runs, err = r.Runs(ctx, &d.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var reworkRuns, queuedMergeRuns int
	for _, run := range runs {
		if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
			reworkRuns++
		}
		if run.Role == domain.RunMerge && run.EndedAt == nil {
			queuedMergeRuns++
		}
	}
	if reworkRuns != 1 {
		t.Fatalf("want exactly one rebase rework queued on the first confirmed conflict, got %d", reworkRuns)
	}
	if queuedMergeRuns != 0 {
		t.Fatalf("want no fresh merge run once the node confirmed a conflict, got %d", queuedMergeRuns)
	}

	var asks []domain.Ask
	if err := db.View(ctx, func(r store.Reader) error {
		var err error
		asks, err = r.Asks(ctx, &d.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, ask := range asks {
		if ask.State == domain.AskOpen {
			t.Fatalf("routing to rework opened an ask %+v", ask)
		}
	}
}

// TestConflictingMergeQueuesOneRebaseOnlyRework: when another delivery touching the same file
// lands first and this delivery's merge is rejected, L0 queues exactly one rework, and the run
// a node actually leases is still the rebase-only one -- lowest effort on the cheapest model and
// a short brief naming the new base -- not a full-brief worker at the role's normal tier. The
// rework's lowest-effort marker used to live only on the in-memory run (the runs table has no
// column for it), so the run Pull read back from the store had lost it: the pull-time re-filter
// asked for the role's normal tier and the lease rendered the full worker brief.
func TestConflictingMergeQueuesOneRebaseOnlyRework(t *testing.T) {
	ctx := t.Context()
	caps := []domain.ModelCapability{
		{Name: "small", Tier: domain.TierLow, Efforts: []domain.EffortProfile{{Name: "low"}, {Name: "medium"}}},
		{Name: "big", Tier: domain.TierMid, Efforts: []domain.EffortProfile{{Name: "medium", Tier: domain.TierMid}, {Name: "high", Tier: domain.TierHigh}}},
	}
	l0, db, d, nodeActor, nodeID := rejectedConflictingMerge(t, caps)

	var runs []domain.Run
	var effects []domain.SideEffect
	var wakes []domain.AuditRow
	if err := db.View(ctx, func(r store.Reader) error {
		var err error
		if runs, err = r.Runs(ctx, &d.ID); err != nil {
			return err
		}
		if wakes, err = r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{
			domain.EventL2WakeRequested, domain.EventL3Escalated,
		}}); err != nil {
			return err
		}
		effects, err = r.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// L0 handled the rejection mechanically; the merge receipt must not also wake L2.
	if len(wakes) != 0 {
		t.Fatalf("merge rejection woke the coordinator: %+v", wakes)
	}
	var queuedWorkers []domain.Run
	for _, run := range runs {
		if run.Role == domain.RunWorker && run.EndedAt == nil {
			queuedWorkers = append(queuedWorkers, run)
		}
	}
	if len(queuedWorkers) != 1 || queuedWorkers[0].Provenance == nil || *queuedWorkers[0].Provenance != domain.RunFromRework {
		t.Fatalf("queued workers = %+v, want exactly one rework run", queuedWorkers)
	}
	if len(effects) != 1 || !domain.ValidOID(effects[0].ResultRef) {
		t.Fatalf("side effects = %+v, want one rejected merge recording the new main", effects)
	}
	newBase := effects[0].ResultRef

	lease, err := l0.PullLease(ctx, nodeActor, kernel.PullLeaseRequest{NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	if !lease.Leased || lease.Run == nil || lease.Run.ID != queuedWorkers[0].ID {
		t.Fatalf("lease = %+v, want the rework run %s", lease, queuedWorkers[0].ID)
	}
	model := "<none>"
	if lease.Run.Model != nil {
		model = *lease.Run.Model
	}
	if !lease.Run.LowestEffort || model != "small" {
		t.Fatalf("rework leased lowest_effort=%v model=%s, want the lowest-effort rebase on the cheapest model",
			lease.Run.LowestEffort, model)
	}
	for _, want := range []string{"Rebase-only rework", "onto " + newBase, "conflict.txt"} {
		if !strings.Contains(lease.Brief, want) {
			t.Fatalf("rework brief lacks %q:\n%s", want, lease.Brief)
		}
	}
	for _, full := range []string{"Goal:", "Prior attempts", "Stay lean"} {
		if strings.Contains(lease.Brief, full) {
			t.Fatalf("rework brief carries the full worker brief (%q):\n%s", full, lease.Brief)
		}
	}
}

func TestTiersDerivedFromScores(t *testing.T) {
	const declaration = `{
		"name":"fake", "command":"fake", "tier_lines":{"low":10,"mid":20,"high":30,"strong":40},
		"source":"Owner benchmark", "date":"2026-05-01",
		"models":[
			{"name":"alice","efforts":[{"name":"low","score":9,"cost":0}]},
			{"name":"bob","efforts":[
				{"name":"low","score":10,"cost":3}, {"name":"medium","score":20,"cost":2},
				{"name":"high","score":30,"cost":4}, {"name":"xhigh","score":40,"cost":5}
			]}
		]
	}`
	var spec RuntimeSpec
	if err := json.Unmarshal([]byte(declaration), &spec); err != nil {
		t.Fatal(err)
	}
	caps := spec.ModelCapabilities
	if len(caps) != 2 || caps[0].Tier != domain.TierLow || len(caps[0].Efforts) != 0 ||
		!reflect.DeepEqual(caps[0].Tags, []string{"rebase"}) || caps[1].Tier != domain.TierStrong {
		t.Fatalf("model tiers = %+v", caps)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var joined RuntimeSpec
	if err := json.Unmarshal(data, &joined); err != nil || !reflect.DeepEqual(joined.ModelProfiles(), spec.ModelProfiles()) {
		t.Fatalf("joined spec lost profile facts: %+v, %v", joined, err)
	}

	ctx := t.Context()
	l0, _, original, node, nodeID := rejectedConflictingMerge(t, caps)
	rebased, _ := pullKernelRole(t, ctx, l0, node, nodeID, domain.RunWorker)
	if !rebased.LowestEffort || rebased.Model == nil || *rebased.Model != "alice" || rebased.ModelTier == nil ||
		*rebased.ModelTier != string(domain.TierLow) {
		t.Fatalf("rebase run = %+v, want alice at low tier", rebased)
	}
	owner := original.CreatedBy
	for _, tt := range []struct {
		floor, picked domain.ModelTier
		effort        string
	}{
		{domain.TierLow, domain.TierMid, "medium"},
		{domain.TierMid, domain.TierMid, "medium"},
		{domain.TierHigh, domain.TierHigh, "high"},
		{domain.TierStrong, domain.TierStrong, "xhigh"},
	} {
		t.Run(string(tt.floor), func(t *testing.T) {
			size := domain.ComplexityS
			var floor *domain.ModelTier
			if tt.floor != domain.TierLow {
				floor = &tt.floor
			}
			d, err := l0.CreateDossier(ctx, owner, domain.DossierDraft{
				KRID: original.KRID, Owner: owner.ID,
				Intent:         domain.IntentDraft{Goal: "Check " + string(tt.floor) + " routing"},
				ComplexityTier: &size, MinModelTier: floor,
				RepoTargets: []domain.RepoTarget{{RepoID: original.RepoTargets[0].RepoID, PathsHint: []string{string(tt.floor) + ".txt"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := l0.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
			run, _ := pullKernelRole(t, ctx, l0, node, nodeID, domain.RunWorker)
			if run.DossierID == nil || *run.DossierID != d.ID || run.Model == nil || *run.Model != "bob" ||
				run.ModelTier == nil || *run.ModelTier != string(tt.picked) || run.Effort != tt.effort {
				t.Fatalf("run = %+v, want bob@%s at tier %s", run, tt.effort, tt.picked)
			}
		})
	}
}

func TestScoreAndTierTogetherRejected(t *testing.T) {
	var spec RuntimeSpec
	err := json.Unmarshal([]byte(`{"models":[{"name":"alice","efforts":[{"name":"medium","score":0,"tier":"mid"}]}]}`), &spec)
	if err == nil || !strings.Contains(err.Error(), `model "alice" effort "medium" declares both score and tier`) {
		t.Fatalf("load error = %v", err)
	}
}
