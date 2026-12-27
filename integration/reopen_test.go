package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// TestReopenAcrossL0Restart verifies reopening a confirmed item on a real SQLite ledger,
// restarting L0 in between, closing as right or repairing, and verifying persisted counts.
func TestReopenAcrossL0Restart(t *testing.T) {
	ctx := t.Context()
	f := newLedger(t)

	d := f.create(f.draft("Persist reopen across L0 restart"))
	d = f.confirm(f.deliver(d, "first landing"), "approve-1")
	equal(t, "confirmed before reopen", d.State, domain.DossierConfirmed)

	// Reopen on instance 1.
	f.time.at = f.time.at.Add(time.Minute)
	reopened, err := f.l0.ReopenDossier(ctx, owner, kernel.ReopenRequest{
		DossierID: d.ID, Reason: "missed check on restart", Evidence: []string{"file.go:7"},
	})
	check(t, err)
	equal(t, "reopened state", reopened.State, domain.DossierRunning)
	equal(t, "reopened intent rev", reopened.Intent.Rev, domain.Revision(2))

	// Restart L0 against the same SQLite file.
	restartedDB, err := store.OpenSQLite(ctx, f.path)
	check(t, err)
	t.Cleanup(func() { check(t, restartedDB.Close()) })
	restarted := service(restartedDB, f.time, newIDs(t))

	got, err := restarted.Dossier(ctx, d.ID)
	check(t, err)
	equal(t, "state survives restart", got.State, domain.DossierRunning)
	equal(t, "intent rev survives restart", got.Intent.Rev, domain.Revision(2))

	goals, err := restarted.GoalsView(ctx)
	check(t, err)
	equal(t, "KR confirmed dropped", goals.Objectives[0].KeyResults[0].ConfirmedCount, 0)
	equal(t, "KR reopened persisted", goals.Objectives[0].KeyResults[0].ReopenedCount, 1)
	equal(t, "goals reopened persisted", goals.ReopenedCount, 1)

	f.time.at = f.time.at.Add(time.Second)
	eff, err := restarted.EfficiencyView(ctx, domain.TimeRange{})
	check(t, err)
	equal(t, "efficiency reopened persisted", eff.ReopenedCount, 1)

	// Close as right on the restarted L0 instance.
	f.time.at = f.time.at.Add(time.Minute)
	closed, err := restarted.CloseAsRight(ctx, owner, kernel.CloseAsRightRequest{
		DossierID: d.ID, Reason: "confirmed valid after restart", Evidence: []string{"file.go:7"},
	})
	check(t, err)
	equal(t, "closed after restart", closed.State, domain.DossierConfirmed)

	goals, err = restarted.GoalsView(ctx)
	check(t, err)
	equal(t, "KR confirmed rose again", goals.Objectives[0].KeyResults[0].ConfirmedCount, 1)
	equal(t, "KR reopened stays 1", goals.Objectives[0].KeyResults[0].ReopenedCount, 1)
}

func reopenArtifact(kind domain.ArtifactType, content string) domain.Artifact {
	sum := domain.SHA256Hex([]byte(content))
	return domain.Artifact{
		SHA256: sum, Type: kind, SchemaVer: 1, CASRef: "cas:sha256:" + string(sum),
		Size: int64(len(content)), RetentionClass: "standard", SecretScan: domain.ScanClean,
	}
}

func (f *fleet) registerTestRepo(id domain.ID) {
	f.t.Helper()
	check(f.t, f.db.Update(f.ctx(), func(tx store.Tx) error {
		repo := domain.Repository{ID: id, Root: f.t.TempDir(), Rev: 1, RegisteredAt: f.clock.at}
		ev := domain.AuditRow{
			EventID: f.ids.NewID(), Kind: domain.EventRepoRegistered, EntityKind: domain.EntityRepository,
			EntityID: id, Actor: owner, At: f.clock.at,
		}
		return tx.InsertRepository(f.ctx(), repo, ev)
	}))
}

func (f *fleet) pullOnlyRole(node domain.ID, role domain.RunRole) kernel.PullLeaseResult {
	f.t.Helper()
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), kernel.PullLeaseRequest{
		NodeID: node,
	})
	check(f.t, err)
	if !res.Leased || res.Run == nil || res.Run.Role != role {
		f.t.Fatalf("pullOnlyRole(%s) got leased=%v run=%+v", role, res.Leased, res.Run)
	}
	return res
}

func (f *fleet) approveRun(node domain.ID, run domain.Run, delivery domain.Hash) {
	f.t.Helper()
	ev := reopenArtifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")
	_, err := f.l0.RecordReceipt(f.ctx(), nodePrincipal(node), kernel.RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{ev},
		Review:    &kernel.ReviewDisposition{ArtifactSHA256: delivery, Decision: domain.DecisionApprove},
	})
	check(f.t, err)
}

func (f *fleet) recordProbe(node domain.ID, run domain.Run, delivery domain.Hash, checkID domain.ID, res domain.VerificationResult, tag string) {
	f.t.Helper()
	ev := reopenArtifact(domain.ArtifactLog, tag)
	_, err := f.l0.RecordReceipt(f.ctx(), nodePrincipal(node), kernel.RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{ev},
		Probes: []kernel.ProbeEvidence{{
			CheckID: checkID, DeliverySHA256: delivery, Result: res, EvidenceSHA256: ev.SHA256,
		}},
	})
	check(f.t, err)
}

func (f *fleet) commitMerge(node domain.ID, lease kernel.PullLeaseResult, d domain.Dossier, target, oid string) {
	f.t.Helper()
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	chk, err := f.l0.CheckSideEffect(f.ctx(), nodePrincipal(node), kernel.CheckSideEffectRequest{
		OpID: op, DossierID: d.ID, RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
		LeaseNonce: lease.LeaseNonce, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
	})
	check(f.t, err)
	if !chk.Allowed {
		f.t.Fatalf("merge check for %s denied: %+v", target, chk)
	}
	_, err = f.l0.RecordSideEffect(f.ctx(), nodePrincipal(node), kernel.RecordSideEffectRequest{
		OpID: op, RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch,
		LeaseNonce: lease.LeaseNonce, State: domain.SideEffectCommitted, ResultRef: oid,
	})
	check(f.t, err)
}

// TestReopenDependentsLeaseFromProductionScheduler proves Finding 1: after an upstream item is
// reopened, the production scheduler grants real leases to a queued dependent and to the next
// stage of a running dependent, while a dependent whose upstream was never confirmed stays blocked.
func TestReopenDependentsLeaseFromProductionScheduler(t *testing.T) {
	f := newFleet(t)
	ctx := f.ctx()
	f.registerTestRepo("repo-1")
	f.registerNode("node-1", []domain.ID{"repo-1"})
	f.reportProbe("node-1", "pool-1", 10, true, "", nil)

	checks := []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}}
	upstream := f.openDossier("Upstream item", checks, []domain.RepoTarget{{RepoID: "repo-1"}}, nil)
	neverConfirmed := f.openDossier("Never confirmed upstream", checks, []domain.RepoTarget{{RepoID: "repo-1"}}, nil)

	// Deliver, approve, and merge upstream so it becomes confirmed.
	f.sweep()
	var upWorker kernel.PullLeaseResult
	for range 3 {
		p := f.pullOnlyRole("node-1", domain.RunWorker)
		if *p.Run.DossierID == upstream.ID {
			upWorker = p
			break
		}
		// Keep neverConfirmed running (fail its worker once so we release the slot).
		_, err := f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: p.Run.ID, LeaseEpoch: p.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure",
		})
		check(t, err)
	}
	cUp := reopenArtifact(domain.ArtifactCommit, "upstream-c1")
	_, err := f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
		RunID: upWorker.Run.ID, LeaseEpoch: upWorker.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{cUp}, DeliverySHA256: &cUp.SHA256,
	})
	check(t, err)
	f.approveRun("node-1", *f.pullOnlyRole("node-1", domain.RunReviewer).Run, cUp.SHA256)
	f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, cUp.SHA256, "probe-1", domain.VerificationPass, "up-pre")
	m := f.pullOnlyRole("node-1", domain.RunMerge)
	f.commitMerge("node-1", m, f.dossier(upstream.ID), "refs/heads/main", strings.Repeat("a", 40))
	_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
		RunID: m.Run.ID, LeaseEpoch: m.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	})
	check(t, err)
	equal(t, "upstream confirmed", f.dossier(upstream.ID).State, domain.DossierConfirmed)

	// Create dependents: runningDep (delivers before reopen, will need reviewer next),
	// queuedDep (created after, open/queued for worker), and blockedDep (depends on neverConfirmed).
	runningDep, err := f.l0.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Running dependent"},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}}, DependsOn: []domain.ID{upstream.ID},
	})
	check(t, err)
	f.sweep()
	var rw kernel.PullLeaseResult
	for range 3 {
		p := f.pullOnlyRole("node-1", domain.RunWorker)
		if *p.Run.DossierID == runningDep.ID {
			rw = p
			break
		}
		_, err := f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: p.Run.ID, LeaseEpoch: p.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure",
		})
		check(t, err)
	}
	equal(t, "runningDep leased worker", *rw.Run.DossierID, runningDep.ID)
	cRun := reopenArtifact(domain.ArtifactCommit, "running-dep-c1")
	_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
		RunID: rw.Run.ID, LeaseEpoch: rw.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{cRun}, DeliverySHA256: &cRun.SHA256,
	})
	check(t, err)
	equal(t, "runningDep delivered awaiting review", f.dossier(runningDep.ID).State, domain.DossierDelivered)

	queuedDep, err := f.l0.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Queued dependent"},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}}, DependsOn: []domain.ID{upstream.ID},
	})
	check(t, err)
	blockedDep, err := f.l0.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Blocked dependent"},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}}, DependsOn: []domain.ID{neverConfirmed.ID},
	})
	check(t, err)

	// Reopen upstream.
	f.advance(time.Minute)
	_, err = f.l0.ReopenDossier(ctx, owner, kernel.ReopenRequest{
		DossierID: upstream.ID, Reason: "bob found upstream bug", Evidence: []string{"pkg/up.go:10"},
	})
	check(t, err)
	equal(t, "upstream reopened", f.dossier(upstream.ID).State, domain.DossierRunning)

	// Pull real leases from the production scheduler:
	// 1. runningDep gets its next stage (RunReviewer) lease.
	rev := f.pullOnlyRole("node-1", domain.RunReviewer)
	equal(t, "runningDep gets reviewer lease after upstream reopened", *rev.Run.DossierID, runningDep.ID)

	// 2. Sweep queues queuedDep; pull worker leases and confirm queuedDep gets a real lease
	//    while blockedDep (upstream never confirmed) never gets one.
	f.sweep()
	leased := map[domain.ID]bool{}
	for range 4 {
		res, err := f.l0.PullLease(ctx, nodePrincipal("node-1"), kernel.PullLeaseRequest{
			NodeID: "node-1",
		})
		check(t, err)
		if !res.Leased || res.Run == nil {
			break
		}
		if res.Run.Role == domain.RunWorker {
			leased[*res.Run.DossierID] = true
		}
	}
	equal(t, "queuedDep leased worker after upstream reopened", leased[queuedDep.ID], true)
	equal(t, "blockedDep stays blocked", leased[blockedDep.ID], false)
}

// TestReopenedItemWithoutChecksLandsAgainInGit repairs a document item that was created without checks,
// while the merge of the repair is already held by the item's own defect, as an older L0 left it.
func TestReopenedItemWithoutChecksLandsAgainInGit(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	g, _, _ := protectableRepo(t)
	check(t, os.Mkdir(filepath.Join(g.root, "docs"), 0o700))
	write := func(text string) string {
		t.Helper()
		g.run("checkout", "-q", "-B", "fleet/m1-delivery", "main")
		check(t, os.WriteFile(filepath.Join(g.root, "docs", "guide.md"), []byte(text), 0o600))
		g.run("add", "docs/guide.md")
		g.run("commit", "--quiet", "-m", "guide")
		tip := g.run("rev-parse", "HEAD")
		g.run("checkout", "-q", "main")
		return tip
	}
	repo := f.registerRepo(g)
	node := f.registerNode("node-delivery", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-delivery", 8, true, "", nil)
	f.heartbeat(node.ID, nil)
	land := func(run domain.Run, tip string) {
		t.Helper()
		result, err := f.runner(node.ID).Execute(f.leaseContext(run), g.root, run.ID, run.LeaseEpoch, "", mergeCandidate(f.dossier(*run.DossierID), run, tip))
		check(t, err)
		equal(t, "merge", result.State, domain.SideEffectCommitted)
		equal(t, "main", g.run("rev-parse", "main"), tip)
		f.succeed(node.ID, run, nil, nil, nil, 0)
	}

	d := f.openDossier("Deliver the reviewed change", nil, []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"docs/guide.md"}}}, nil)
	first, d, _ := f.deliverThroughMerge(node.ID, d, 0)
	land(first, write("first\n"))
	_, err := f.l0.RecordVerdict(f.ctx(), owner, approval(d, "approve-first"))
	check(t, err)
	equal(t, "closed", f.dossier(d.ID).State, domain.DossierConfirmed)

	f.advance(time.Minute)
	d, err = f.l0.ReopenDossier(f.ctx(), owner, kernel.ReopenRequest{DossierID: d.ID, Reason: "empty input crashes", Evidence: []string{"docs/guide.md:1"}})
	check(t, err)
	repair := write("repaired\n")

	held, d, _ := f.deliverThroughMerge(node.ID, d, 0)
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	check(t, f.db.Update(f.ctx(), func(tx store.Tx) error {
		return tx.InsertSideEffect(f.ctx(), domain.SideEffect{
			OpID: op, DossierID: d.ID, RunID: held.ID, LeaseEpoch: held.LeaseEpoch, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", Irreversible: true,
			State: domain.SideEffectFenceRejected, Reason: domain.SideEffectAuthorizationRequired,
			HeldPredicate: "no further defect reported within the breaker window, or a human authorizes the effect",
			RequestedAt:   f.clock.at, UpdatedAt: f.clock.at,
		}, domain.AuditRow{
			EventID: f.ids.NewID(), Kind: domain.EventSideEffectFenceRejected, EntityKind: domain.EntitySideEffect, EntityID: domain.ID(op),
			DossierID: &d.ID, Actor: nodePrincipal(node.ID), At: f.clock.at,
			Detail: domain.EventDetail{ReasonCode: domain.SideEffectAuthorizationRequired, RelatedIDs: []domain.ID{held.ID}},
		})
	}))
	deadline := f.clock.at.Add(time.Hour)
	_, err = f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskAuthorization, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: "side_effect_authorization:" + string(op), Question: "Authorize the protected merge?",
		Options: []string{"approve", "deny"}, Deadline: &deadline, TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1,
	})
	check(t, err)
	f.receipt(node.ID, held, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "failure", ErrorMessage: domain.SideEffectAuthorizationRequired})

	waiting, err := f.l0.PullLease(f.ctx(), nodePrincipal(node.ID), kernel.PullLeaseRequest{NodeID: node.ID})
	check(t, err)
	equal(t, "the merge is held", waiting.Leased, false)

	f.sweep()
	again, _ := f.pullRole(node.ID, domain.RunMerge)
	land(again, repair)
	asks := f.asks(&d.ID)
	equal(t, "one question", len(asks), 1)
	equal(t, "nobody had to answer it", asks[0].State, domain.AskWithdrawn)
}
