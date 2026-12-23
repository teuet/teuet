package integration

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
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
	restarted := service(restartedDB, f.time, &ids{prefix: "after-restart"})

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
	f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, cUp.SHA256, "probe-1", domain.VerificationPass, "up-post")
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

// TestPostMergeVerifierOnConfirmedItemProductionScheduler proves Finding 2 with the production
// scheduler: a post-merge verifier on a confirmed item can be queued, leased, and marked with
// verifier_published_oid; workers/reviewers/merges on confirmed and verifiers on cancelled stay
// refused; a first failure triggers a retry on the present head (main_head=true); a passing retry
// reopens nothing; a second failure reopens the same item and files no new item.
func TestPostMergeVerifierOnConfirmedItemProductionScheduler(t *testing.T) {
	f := newFleet(t)
	ctx := f.ctx()
	f.registerTestRepo("repo-1")
	f.registerNode("node-1", []domain.ID{"repo-1"})
	f.reportProbe("node-1", "pool-1", 10, true, "", nil)

	checks := []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}}
	confirmItem := func(goal, commitTag, oid string) (domain.Dossier, domain.Artifact) {
		d := f.openDossier(goal, checks, []domain.RepoTarget{{RepoID: "repo-1"}}, nil)
		f.sweep()
		w := f.pullOnlyRole("node-1", domain.RunWorker)
		c := reopenArtifact(domain.ArtifactCommit, commitTag)
		_, err := f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: w.Run.ID, LeaseEpoch: w.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{c}, DeliverySHA256: &c.SHA256,
		})
		check(t, err)
		f.approveRun("node-1", *f.pullOnlyRole("node-1", domain.RunReviewer).Run, c.SHA256)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, c.SHA256, "probe-1", domain.VerificationPass, commitTag+"-pre")
		m := f.pullOnlyRole("node-1", domain.RunMerge)
		f.commitMerge("node-1", m, f.dossier(d.ID), "refs/heads/main", oid)
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: m.Run.ID, LeaseEpoch: m.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, c.SHA256, "probe-1", domain.VerificationPass, commitTag+"-post")
		got := f.dossier(d.ID)
		equal(t, goal+" confirmed", got.State, domain.DossierConfirmed)
		return got, c
	}

	oidA := strings.Repeat("a", 40)
	dPass, cPass := confirmItem("Confirmed item passing retry", "c-pass", oidA)
	oidB := strings.Repeat("b", 40)
	dFail, cFail := confirmItem("Confirmed item failing retry", "c-fail", oidB)
	cancelled := f.openDossier("Cancelled item", checks, []domain.RepoTarget{{RepoID: "repo-1"}}, nil)
	_, err := f.l0.ApplySteer(ctx, owner, steer.Request{
		DossierID: cancelled.ID, BaseRev: &cancelled.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
	})
	check(t, err)

	// Directly verify production scheduler Enqueue rules: workers, reviewers, merges on confirmed
	// items and verifiers on cancelled items stay refused; post-merge verifier on confirmed succeeds.
	sched := dispatch.New(f.ids)
	pools := f.pools()
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunMerge} {
			res, err := sched.Enqueue(ctx, tx, dispatch.EnqueueRequest{
				DossierID: dPass.ID, Role: role, Pools: pools, Now: f.clock.at, Provenance: domain.RunFromScheduled,
			})
			if err != nil {
				return err
			}
			if res.Queued {
				t.Fatalf("expected %s on confirmed item to be refused, got queued", role)
			}
		}
		res, err := sched.Enqueue(ctx, tx, dispatch.EnqueueRequest{
			DossierID: cancelled.ID, Role: domain.RunVerifier, Pools: pools, Now: f.clock.at, Provenance: domain.RunFromScheduled,
		})
		if err != nil {
			return err
		}
		if res.Queued {
			t.Fatal("expected verifier on cancelled item to be refused")
		}
		// Queue initial post-merge verifiers on both confirmed items.
		for _, id := range []domain.ID{dPass.ID, dFail.ID} {
			res, err := sched.Enqueue(ctx, tx, dispatch.EnqueueRequest{
				DossierID: id, Role: domain.RunVerifier, Pools: pools, Now: f.clock.at, Provenance: domain.RunFromScheduled,
			})
			if err != nil {
				return err
			}
			if !res.Queued {
				t.Fatalf("expected post-merge verifier on confirmed item %s to queue, cause=%s", id, res.Cause)
			}
		}
		return nil
	}))

	// Pull both confirmed post-merge verifiers from the production scheduler and verify marker + fail once.
	for range 2 {
		v := f.pullOnlyRole("node-1", domain.RunVerifier)
		var commitHash domain.Hash
		var wantOID string
		if *v.Run.DossierID == dPass.ID {
			commitHash, wantOID = cPass.SHA256, oidA
		} else {
			commitHash, wantOID = cFail.SHA256, oidB
		}
		// Confirm the production scheduler wrote verifier_published_oid on the lease event.
		rows, err := f.l0.Audit(ctx, store.AuditFilter{DossierID: v.Run.DossierID, Kinds: []domain.EventKind{domain.EventRunLeased}})
		check(t, err)
		marked := false
		for _, row := range rows {
			if row.EntityID == v.Run.ID {
				for _, ch := range row.Detail.Changes {
					if ch.Field == "verifier_published_oid" && strings.Contains(string(ch.After), wantOID) {
						marked = true
					}
				}
			}
		}
		equal(t, "confirmed verifier lease marked with published oid", marked, true)
		f.recordProbe("node-1", *v.Run, commitHash, "probe-1", domain.VerificationFail, "confirmed-fail-1")
	}

	equal(t, "dPass stays confirmed while retrying", f.dossier(dPass.ID).State, domain.DossierConfirmed)
	equal(t, "dFail stays confirmed while retrying", f.dossier(dFail.ID).State, domain.DossierConfirmed)

	// Pull both automatic retries from the production scheduler: assert main_head=true and base_ref=refs/heads/main!
	var beforeCount int
	f.view(func(r store.Reader) error {
		all, err := r.Dossiers(ctx)
		beforeCount = len(all)
		return err
	})
	for range 2 {
		retry := f.pullOnlyRole("node-1", domain.RunVerifier)
		var brief struct {
			MainHead bool   `json:"main_head"`
			BaseRef  string `json:"base_ref"`
		}
		check(t, json.Unmarshal([]byte(retry.Brief), &brief))
		equal(t, "retry runs on present head", brief.MainHead, true)
		equal(t, "retry names base_ref", brief.BaseRef, "refs/heads/main")
		if *retry.Run.DossierID == dPass.ID {
			f.recordProbe("node-1", *retry.Run, cPass.SHA256, "probe-1", domain.VerificationPass, "retry-pass")
		} else {
			f.recordProbe("node-1", *retry.Run, cFail.SHA256, "probe-1", domain.VerificationFail, "retry-fail")
		}
	}

	// Passing retry reopens nothing; second failure reopens the same item and files no new item.
	equal(t, "passing retry keeps dPass confirmed", f.dossier(dPass.ID).State, domain.DossierConfirmed)
	equal(t, "passing retry keeps intent rev 1", f.dossier(dPass.ID).Intent.Rev, domain.Revision(1))
	equal(t, "second failure reopens dFail", f.dossier(dFail.ID).State, domain.DossierRunning)
	equal(t, "second failure bumps intent rev 2", f.dossier(dFail.ID).Intent.Rev, domain.Revision(2))
	var afterCount int
	f.view(func(r store.Reader) error {
		all, err := r.Dossiers(ctx)
		afterCount = len(all)
		return err
	})
	equal(t, "no new follow-up item filed", afterCount, beforeCount)
}

// TestL2PostMergePatchAfterFullLandingProductionScheduler proves Finding 4 for both multi-repo
// and single-repo items using the production scheduler and real coordinator:
//   - When all repositories have landed and a post-merge check fails twice, L2 patch opens a new
//     intent revision with the regression as its finding, allowing fresh delivery, review, and a
//     second landing with both landings preserved in DossierView.SideEffects.
//   - While only some repositories have landed, L2 patch stays on the present revision and keeps
//     the landed repository closed to changes.
//   - L2 cannot reopen a confirmed item, and external publication on the new revision needs a new
//     human authorization.
func TestL2PostMergePatchAfterFullLandingProductionScheduler(t *testing.T) {
	checks := []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}}

	t.Run("several repositories", func(t *testing.T) {
		f := newFleet(t)
		ctx := f.ctx()
		f.registerTestRepo("repo-1")
		f.registerTestRepo("repo-2")
		f.registerNode("node-1", []domain.ID{"repo-1", "repo-2"})
		f.reportProbe("node-1", "pool-1", 10, true, "", nil)

		d := f.openDossier("Multi-repo post-merge repair", checks, []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}, nil)
		f.sweep()

		makeManifest := func(c1, c2 domain.Artifact) (domain.Artifact, []domain.RepositoryDelivery) {
			entries := []domain.RepositoryDelivery{
				{RepoID: "repo-1", CommitSHA256: c1.SHA256},
				{RepoID: "repo-2", CommitSHA256: c2.SHA256},
			}
			raw := plugin.DeliveryManifest(entries)
			sum := domain.SHA256Hex(raw)
			return domain.Artifact{SHA256: sum, Type: domain.ArtifactCommit, SchemaVer: 1, CASRef: "cas:sha256:" + string(sum), Size: int64(len(raw)), RetentionClass: "standard", SecretScan: domain.ScanClean}, entries
		}

		// Round 1: deliver both repos, approve, pass pre-merge verifier, land both repos.
		w1 := f.pullOnlyRole("node-1", domain.RunWorker)
		c1v1, c2v1 := reopenArtifact(domain.ArtifactCommit, "r1-v1"), reopenArtifact(domain.ArtifactCommit, "r2-v1")
		m1, e1 := makeManifest(c1v1, c2v1)
		_, err := f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{m1, c1v1, c2v1}, DeliverySHA256: &m1.SHA256, RepoDeliveries: e1,
		})
		check(t, err)
		f.approveRun("node-1", *f.pullOnlyRole("node-1", domain.RunReviewer).Run, m1.SHA256)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, m1.SHA256, "probe-1", domain.VerificationPass, "multi-pre-1")
		mg1 := f.pullOnlyRole("node-1", domain.RunMerge)
		f.commitMerge("node-1", mg1, f.dossier(d.ID), "repo-1:refs/heads/main", strings.Repeat("a", 40))
		f.commitMerge("node-1", mg1, f.dossier(d.ID), "repo-2:refs/heads/main", strings.Repeat("b", 40))
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: mg1.Run.ID, LeaseEpoch: mg1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)

		// Post-merge verifier fails twice -> wakes L2!
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, m1.SHA256, "probe-1", domain.VerificationFail, "multi-post-fail-1")
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, m1.SHA256, "probe-1", domain.VerificationFail, "multi-post-fail-2")
		equal(t, "woke L2", f.dossier(d.ID).WaitingOn, domain.WaitL2)

		f.advance(coord.CoalesceWindow + time.Minute)
		_, err = f.l0.Heartbeat(ctx, nodePrincipal("node-1"), kernel.HeartbeatRequest{NodeID: "node-1"})
		check(t, err)
		f.sweep()
		cp := f.pullOnlyRole("node-1", domain.RunCoordinator)
		cur := f.dossier(d.ID)
		res, err := f.l0.ApplyCoordinatorDecision(ctx, nodePrincipal("node-1"), kernel.ApplyCoordinatorDecisionRequest{
			RunID: cp.Run.ID, LeaseEpoch: cp.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: cur.Rev, Decision: domain.CoordPatch, Brief: "fix cross-repo regression"},
		})
		check(t, err)
		equal(t, "L2 patch applied", res.Applied, true)
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: cp.Run.ID, LeaseEpoch: cp.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)

		// L0 opened rev 2 with the regression as its finding; both repositories are writable again!
		afterPatch := f.dossier(d.ID)
		equal(t, "rev bumped to 2", afterPatch.Intent.Rev, domain.Revision(2))
		equal(t, "state running", afterPatch.State, domain.DossierRunning)

		w2 := f.pullOnlyRole("node-1", domain.RunWorker)
		equal(t, "worker on rev 2", w2.Run.IntentRev, domain.Revision(2))
		equal(t, "brief carries regression finding", strings.Contains(w2.Brief, "Required check probe-1 failed again after the merge"), true)

		c1v2, c2v2 := reopenArtifact(domain.ArtifactCommit, "r1-v2"), reopenArtifact(domain.ArtifactCommit, "r2-v2")
		m2, e2 := makeManifest(c1v2, c2v2)
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: w2.Run.ID, LeaseEpoch: w2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{m2, c1v2, c2v2}, DeliverySHA256: &m2.SHA256, RepoDeliveries: e2,
		})
		check(t, err)
		f.approveRun("node-1", *f.pullOnlyRole("node-1", domain.RunReviewer).Run, m2.SHA256)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, m2.SHA256, "probe-1", domain.VerificationPass, "multi-pre-2")
		mg2 := f.pullOnlyRole("node-1", domain.RunMerge)
		f.commitMerge("node-1", mg2, f.dossier(d.ID), "repo-1:refs/heads/main", strings.Repeat("c", 40))
		f.commitMerge("node-1", mg2, f.dossier(d.ID), "repo-2:refs/heads/main", strings.Repeat("d", 40))
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: mg2.Run.ID, LeaseEpoch: mg2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, m2.SHA256, "probe-1", domain.VerificationPass, "multi-post-pass-2")
		equal(t, "multi-repo confirmed after second landing", f.dossier(d.ID).State, domain.DossierConfirmed)

		view := f.viewDossier(d.ID)
		committed := 0
		for _, se := range view.SideEffects {
			if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted {
				committed++
			}
		}
		equal(t, "all 4 landings (2 repos x 2 rounds) in record", committed, 4)

		// Partial landing case: only repo-1 lands, repo-2 fails merge -> L2 patch stays on rev 1
		// and repo-1 stays closed to changes.
		dPart := f.openDossier("Partial landing item", checks, []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}, nil)
		f.sweep()
		pw := f.pullOnlyRole("node-1", domain.RunWorker)
		pc1, pc2 := reopenArtifact(domain.ArtifactCommit, "p1-v1"), reopenArtifact(domain.ArtifactCommit, "p2-v1")
		pm1, pe1 := makeManifest(pc1, pc2)
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: pw.Run.ID, LeaseEpoch: pw.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{pm1, pc1, pc2}, DeliverySHA256: &pm1.SHA256, RepoDeliveries: pe1,
		})
		check(t, err)
		f.approveRun("node-1", *f.pullOnlyRole("node-1", domain.RunReviewer).Run, pm1.SHA256)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, pm1.SHA256, "probe-1", domain.VerificationPass, "part-pre-1")
		pmg := f.pullOnlyRole("node-1", domain.RunMerge)
		f.commitMerge("node-1", pmg, f.dossier(dPart.ID), "repo-1:refs/heads/main", strings.Repeat("e", 40))
		// Fail merge on repo-2 with a non-conflict failure to wake L2 while only repo-1 landed.
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: pmg.Run.ID, LeaseEpoch: pmg.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure", ErrorMessage: "repo-2 merge failed",
		})
		check(t, err)
		f.advance(coord.CoalesceWindow + time.Minute)
		_, err = f.l0.Heartbeat(ctx, nodePrincipal("node-1"), kernel.HeartbeatRequest{NodeID: "node-1"})
		check(t, err)
		f.sweep()
		pcp := f.pullOnlyRole("node-1", domain.RunCoordinator)
		pcur := f.dossier(dPart.ID)
		_, err = f.l0.ApplyCoordinatorDecision(ctx, nodePrincipal("node-1"), kernel.ApplyCoordinatorDecisionRequest{
			RunID: pcp.Run.ID, LeaseEpoch: pcp.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{DossierID: dPart.ID, BaseRev: pcur.Rev, Decision: domain.CoordPatch, Brief: "fix repo-2"},
		})
		check(t, err)
		equal(t, "partial landing stays on rev 1", f.dossier(dPart.ID).Intent.Rev, domain.Revision(1))
		// Confirm L2 cannot reopen the confirmed item d either.
		_, err = f.l0.ApplyCoordinatorDecision(ctx, nodePrincipal("node-1"), kernel.ApplyCoordinatorDecisionRequest{
			RunID: pcp.Run.ID, LeaseEpoch: pcp.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: f.dossier(d.ID).Rev, Decision: domain.CoordPatch, Brief: "try reopen"},
		})
		if err == nil {
			t.Fatal("expected L2 patch on confirmed item to be refused")
		}
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: pcp.Run.ID, LeaseEpoch: pcp.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)
		f.sweep()
		pw2 := f.pullOnlyRole("node-1", domain.RunWorker)
		equal(t, "partial rework worker stays on rev 1", pw2.Run.IntentRev, domain.Revision(1))
		// Changing landed repo-1 on rev 1 is still refused!
		pc1Bad, pc2New := reopenArtifact(domain.ArtifactCommit, "p1-changed"), reopenArtifact(domain.ArtifactCommit, "p2-v2")
		pmBad, peBad := makeManifest(pc1Bad, pc2New)
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: pw2.Run.ID, LeaseEpoch: pw2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{pmBad, pc1Bad, pc2New}, DeliverySHA256: &pmBad.SHA256, RepoDeliveries: peBad,
		})
		if !errors.Is(err, kernel.ErrInvalid) {
			t.Fatalf("changing landed repo-1 err = %v, want ErrInvalid", err)
		}
	})

	t.Run("one repository and external reauth", func(t *testing.T) {
		f := newFleet(t)
		ctx := f.ctx()
		f.registerTestRepo("repo-1")
		f.registerNode("node-1", []domain.ID{"repo-1"})
		f.reportProbe("node-1", "pool-1", 10, true, "", nil)

		d := f.openDossier("Single-repo post-merge repair", checks, []domain.RepoTarget{{RepoID: "repo-1"}}, nil)
		f.sweep()
		w1 := f.pullOnlyRole("node-1", domain.RunWorker)
		c1 := reopenArtifact(domain.ArtifactCommit, "single-v1")
		_, err := f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: w1.Run.ID, LeaseEpoch: w1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{c1}, DeliverySHA256: &c1.SHA256,
		})
		check(t, err)
		f.approveRun("node-1", *f.pullOnlyRole("node-1", domain.RunReviewer).Run, c1.SHA256)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, c1.SHA256, "probe-1", domain.VerificationPass, "single-pre-1")
		mg1 := f.pullOnlyRole("node-1", domain.RunMerge)
		f.commitMerge("node-1", mg1, f.dossier(d.ID), "refs/heads/main", strings.Repeat("a", 40))
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: mg1.Run.ID, LeaseEpoch: mg1.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)

		// Post-merge fails twice -> L2 patch opens rev 2.
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, c1.SHA256, "probe-1", domain.VerificationFail, "single-post-fail-1")
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, c1.SHA256, "probe-1", domain.VerificationFail, "single-post-fail-2")
		f.advance(coord.CoalesceWindow + time.Minute)
		_, err = f.l0.Heartbeat(ctx, nodePrincipal("node-1"), kernel.HeartbeatRequest{NodeID: "node-1"})
		check(t, err)
		f.sweep()
		cp := f.pullOnlyRole("node-1", domain.RunCoordinator)
		_, err = f.l0.ApplyCoordinatorDecision(ctx, nodePrincipal("node-1"), kernel.ApplyCoordinatorDecisionRequest{
			RunID: cp.Run.ID, LeaseEpoch: cp.Run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{DossierID: d.ID, BaseRev: f.dossier(d.ID).Rev, Decision: domain.CoordPatch, Brief: "repair single repo"},
		})
		check(t, err)
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: cp.Run.ID, LeaseEpoch: cp.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)
		equal(t, "single-repo rev bumped to 2", f.dossier(d.ID).Intent.Rev, domain.Revision(2))

		// Repair, review, verify, and merge on rev 2.
		w2 := f.pullOnlyRole("node-1", domain.RunWorker)
		c2 := reopenArtifact(domain.ArtifactCommit, "single-v2")
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: w2.Run.ID, LeaseEpoch: w2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			Artifacts: []domain.Artifact{c2}, DeliverySHA256: &c2.SHA256,
		})
		check(t, err)
		f.approveRun("node-1", *f.pullOnlyRole("node-1", domain.RunReviewer).Run, c2.SHA256)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, c2.SHA256, "probe-1", domain.VerificationPass, "single-pre-2")
		mg2 := f.pullOnlyRole("node-1", domain.RunMerge)

		// A deployment on rev 2 requires a new authorization.
		extOp := domain.SideEffectOpID(d.ID, 2, domain.ActionDeploy, "prod")
		chk, err := f.l0.CheckSideEffect(ctx, nodePrincipal("node-1"), kernel.CheckSideEffectRequest{
			OpID: extOp, DossierID: d.ID, RunID: mg2.Run.ID, LeaseEpoch: mg2.Run.LeaseEpoch,
			LeaseNonce: mg2.LeaseNonce, IntentRev: 2, Action: domain.ActionDeploy, Target: "prod",
		})
		check(t, err)
		equal(t, "deployment held without new authorization on rev 2", chk.Allowed, false)
		equal(t, "hold reason", chk.Reason, domain.SideEffectAuthorizationRequired)
		// Owner authorizes the rev-2 deployment Ask -> now allowed and hold clears.
		for _, ask := range f.asks(&d.ID) {
			if ask.State == domain.AskOpen {
				_, err = f.l0.AnswerAsk(ctx, owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
				check(t, err)
			}
		}
		chk, err = f.l0.CheckSideEffect(ctx, nodePrincipal("node-1"), kernel.CheckSideEffectRequest{
			OpID: extOp, DossierID: d.ID, RunID: mg2.Run.ID, LeaseEpoch: mg2.Run.LeaseEpoch,
			LeaseNonce: mg2.LeaseNonce, IntentRev: 2, Action: domain.ActionDeploy, Target: "prod",
		})
		check(t, err)
		equal(t, "deployment allowed after rev-2 authorization", chk.Allowed, true)
		_, err = f.l0.RecordSideEffect(ctx, nodePrincipal("node-1"), kernel.RecordSideEffectRequest{
			OpID: extOp, RunID: mg2.Run.ID, LeaseEpoch: mg2.Run.LeaseEpoch,
			LeaseNonce: mg2.LeaseNonce, State: domain.SideEffectCommitted, ResultRef: "deploy-2",
		})
		check(t, err)

		// Local merge proceeds normally and confirms on rev 2 with both landings preserved.
		f.commitMerge("node-1", mg2, f.dossier(d.ID), "refs/heads/main", strings.Repeat("b", 40))
		_, err = f.l0.RecordReceipt(ctx, nodePrincipal("node-1"), kernel.RunReceipt{
			RunID: mg2.Run.ID, LeaseEpoch: mg2.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		})
		check(t, err)
		f.recordProbe("node-1", *f.pullOnlyRole("node-1", domain.RunVerifier).Run, c2.SHA256, "probe-1", domain.VerificationPass, "single-post-pass-2")
		equal(t, "single-repo confirmed after second landing", f.dossier(d.ID).State, domain.DossierConfirmed)

		view := f.viewDossier(d.ID)
		mergedRefs := []string{}
		for _, se := range view.SideEffects {
			if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted {
				mergedRefs = append(mergedRefs, se.ResultRef)
			}
		}
		equal(t, "both landings in record", len(mergedRefs), 2)
		equal(t, "contains first landing", slices.Contains(mergedRefs, strings.Repeat("a", 40)), true)
		equal(t, "contains second landing", slices.Contains(mergedRefs, strings.Repeat("b", 40)), true)
	})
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
