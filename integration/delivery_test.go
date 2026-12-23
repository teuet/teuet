package integration

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil"
)

// TestM1DeliveryKernel walks objective → KR → dossier → lease → reviewer note →
// verifier probe → fenced fast-forward → confirmed, then repeats the sweep.
func TestM1DeliveryKernel(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	g, base, tip := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("node-delivery", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-delivery", 8, true, "", nil)
	f.heartbeat(node.ID, nil)

	d := f.openDossier("Deliver the reviewed change", []domain.Check{{
		ID: "probe-1", Kind: domain.CheckProbe, Spec: "true", Required: true,
	}}, []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"delivery.txt"}}}, nil)

	mergeRun, d, held := f.deliverThroughMerge(node.ID, d, 0.05)
	if len(held) != 0 {
		t.Fatalf("work leased ahead of protected publication: %+v", held)
	}
	beforePublication, err := f.l0.PullLease(f.ctx(), nodePrincipal(node.ID), kernel.PullLeaseRequest{NodeID: node.ID})
	check(t, err)
	equal(t, "verifier cannot lease before publication", beforePublication.Leased, false)
	equal(t, "unconfirmed before the probe", d.State, domain.DossierDelivered)

	_, err = f.l0.RecordVerdict(f.ctx(), owner, approval(d, "m1-delivery-approve"))
	check(t, err)
	d = f.dossier(d.ID)
	if d.ConfirmBasis != nil || d.State == domain.DossierConfirmed {
		t.Fatalf("human approve must not confirm a pending probe: %+v", d)
	}

	// A protected merge is reversible by a normal revert: the policy proceeds without an authorization Ask.
	result, err := f.runner(node.ID).Execute(f.leaseContext(mergeRun), g.root, mergeRun.ID, mergeRun.LeaseEpoch, "", mergeCandidate(d, mergeRun, tip))
	check(t, err)
	if result.State != domain.SideEffectCommitted {
		t.Fatalf("merge runner result = %+v", result)
	}
	equal(t, "protected ref fast-forward", g.run("rev-parse", "HEAD"), tip)
	equal(t, "protected checkout stays clean", g.run("status", "--porcelain"), "")
	equal(t, "no authorization Ask", len(f.asks(&d.ID)), 0)
	if g.run("rev-parse", "HEAD") == base {
		t.Fatal("protected ref did not move")
	}
	f.succeed(node.ID, mergeRun, nil, nil, nil, 0)

	verifier, _ := f.pullRole(node.ID, domain.RunVerifier)
	evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "probe-1 pass")
	f.succeed(node.ID, verifier, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
		DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "probe-1",
		EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
	}}, 0)

	d = f.dossier(d.ID)
	equal(t, "confirmed", d.State, domain.DossierConfirmed)
	if d.ConfirmBasis == nil || *d.ConfirmBasis != domain.ConfirmProbe {
		t.Fatalf("confirm basis = %v, want probe", d.ConfirmBasis)
	}
	if len(d.Attempts) != 1 {
		t.Fatalf("attempts = %d, want 1: %+v", len(d.Attempts), d.Attempts)
	}
	equal(t, "rework", d.ReworkCount, 0)
	view := f.viewDossier(d.ID)
	if len(view.Attempts) != 1 || view.Attempts[0].RunIDs[0] != d.Attempts[0].RunIDs[0] {
		t.Fatalf("dossier view attempts = %+v", view.Attempts)
	}
	if view.Dossier.Delivery == nil || view.Dossier.Delivery.ArtifactSHA256 != d.Delivery.ArtifactSHA256 {
		t.Fatalf("dossier view missing delivery hash: %+v", view.Dossier.Delivery)
	}
	foundHash := false
	for _, art := range view.Artifacts {
		if art.SHA256 == d.Delivery.ArtifactSHA256 {
			foundHash = true
		}
	}
	if !foundHash {
		t.Fatalf("dossier view artifacts omit the delivery hash: %+v", view.Artifacts)
	}
	cost := view.Cost
	if cost.Value == nil || cost.Basis == nil || *cost.Basis != domain.BasisMeasured {
		t.Fatalf("settled cost = %+v", cost)
	}
	near(t, "settled cost", *cost.Value, 0.05)

	runsBefore := f.runs(d.ID)
	confirmedAt := *d.ConfirmedAt
	f.sweep()
	again := f.dossier(d.ID)
	equal(t, "confirmation stable", again.State, domain.DossierConfirmed)
	if again.ConfirmBasis == nil || *again.ConfirmBasis != domain.ConfirmProbe || !again.ConfirmedAt.Equal(confirmedAt) {
		t.Fatalf("sweep duplicated confirmation: %+v", again)
	}
	equal(t, "attempt count stable", len(again.Attempts), 1)
	equal(t, "run count stable", len(f.runs(d.ID)), len(runsBefore))
	pairedEvents(t, f.db)
}

func TestM1AcceptanceFailureWithoutBaseTierPool(t *testing.T) {
	t.Parallel()
	for _, queued := range []bool{false, true} {
		name := "low tier only"
		if queued {
			name = "mid tier removed after queueing"
		}
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			node := f.registerNode("node-low", nil)
			pool := kernel.ReportProbeRequest{
				PoolID: "pool-low", NodeID: node.ID, Runtime: m1Runtime, ModelCapabilities: fixtureModels(domain.TierLow), OK: true,
			}
			if queued {
				pool.ModelCapabilities = fixtureModels(domain.TierLow, domain.TierMid)
			}
			_, err := f.l0.ReportProbe(f.ctx(), nodePrincipal(node.ID), pool)
			check(t, err)
			complexityS := domain.ComplexityS
			d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
				KRID: f.kr(), Owner: owner.ID,
				Intent:         domain.IntentDraft{Goal: "Retry after failed acceptance"},
				ComplexityTier: &complexityS,
			})
			check(t, err)
			f.sweep()
			var worker domain.Run
			for range 2 { // the first stop resumes, the second wakes L2
				worker, _ = f.pullRole(node.ID, domain.RunWorker)
				_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal(node.ID), kernel.RunReceipt{
					RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, Outcome: domain.RunFailed,
					ErrorClass: string(plugin.ErrorFailure), ErrorMessage: "acceptance check failed: missing output",
					Cost: new(10.0), CostBasis: new(domain.BasisMeasured),
				})
				check(t, err)
			}
			var coordinator domain.ID
			if queued {
				f.advance(time.Minute)
				f.heartbeat(node.ID, nil)
				f.sweep()
				equal(t, "waiting for coordinator", f.dossier(d.ID).WaitingOn, domain.WaitL2)
				for _, row := range f.audit() {
					if row.Kind == domain.EventL2Woken {
						coordinator = row.EntityID
					}
				}
				if coordinator == "" {
					t.Fatal("coordinator was not queued before removing its tier")
				}
				pool.ModelCapabilities = fixtureModels(domain.TierLow)
				_, err = f.l0.ReportProbe(f.ctx(), nodePrincipal(node.ID), pool)
				check(t, err)
			}
			f.sweep()
			view := f.viewDossier(d.ID)
			equal(t, "waiting for human", view.Dossier.WaitingOn, domain.WaitHuman)
			if queued && !slices.ContainsFunc(f.audit(), func(row domain.AuditRow) bool {
				return row.EntityID == coordinator && row.Kind == domain.EventRunRevoked
			}) {
				t.Fatal("unleased coordinator was not revoked")
			}
			inbox := readValue(t, "inbox", f.now().Inbox)
			if len(view.Asks) != 1 || !strings.Contains(view.Asks[0].Question, "L2 unavailable: no mid-tier pool") ||
				!slices.ContainsFunc(inbox, func(group domain.InboxGroup) bool {
					return group.RootCauseKey == view.Asks[0].RootCauseKey && group.Addressee == owner.ID
				}) {
				t.Fatalf("L2 escalation Ask = %+v, inbox = %+v", view.Asks, inbox)
			}
			equal(t, "failure class in dossier", view.Runs[0].ErrorClass, "failure")
			equal(t, "failure message in dossier", view.Runs[0].ErrorMessage, "acceptance check failed: missing output")
			_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: view.Asks[0].ID, Option: "retry"})
			check(t, err)
			f.sweep()
			retry, _ := f.pullRole(node.ID, domain.RunWorker)
			if retry.ID == worker.ID {
				t.Fatal("retry reused the failed run")
			}
		})
	}
}

func TestM1SweepRetriesReviewWhenPoolRecovers(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode("node-review-recovery", nil)
	f.reportProbe(node.ID, "pool-review-recovery", 8, true, "", nil)
	d := f.openDossier("Review after pool recovery", nil, nil, nil)
	f.sweep()
	worker, _ := f.pullRole(node.ID, domain.RunWorker)
	retryAt := f.clock.at.Add(time.Minute)
	f.reportProbe(node.ID, "pool-review-recovery", 0, false, "quota", &retryAt)
	artifacts, files := testutil.Bundle(t, "review after recovery")
	f.receipt(node.ID, worker, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: artifacts, BundleFiles: files, DeliverySHA256: &artifacts[0].SHA256,
	})
	equal(t, "delivery is durable", f.dossier(d.ID).State, domain.DossierDelivered)
	equal(t, "review could not queue", len(f.runs(d.ID)), 1)

	f.advance(time.Minute)
	f.reportProbe(node.ID, "pool-review-recovery", 8, true, "", nil)
	f.sweep()
	f.sweep()
	runs := f.runs(d.ID)
	equal(t, "one reviewer queued on recovery", len(runs), 2)
	_, _ = f.pullRole(node.ID, domain.RunReviewer)
}

func TestM1MultiRepoDelivery(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	first, _, tipA := protectableRepo(t)
	second, _, tipB := protectableRepo(t)
	a, b := f.registerRepo(first), f.registerRepo(second)
	node := f.registerNode("node-multi-repo", []domain.ID{a.ID, b.ID})
	f.reportProbe(node.ID, "pool-multi-repo", 8, true, "", nil)
	probe := domain.Check{ID: "both-repositories", Kind: domain.CheckProbe, Required: true,
		Spec: "test -f " + string(a.ID) + "/delivery.txt && test -f " + string(b.ID) + "/delivery.txt"}
	tier := domain.ComplexityS
	d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
		Intent:      domain.IntentDraft{Goal: "Deliver across two repositories", Acceptance: []domain.Check{probe}},
		RepoTargets: []domain.RepoTarget{{RepoID: b.ID}, {RepoID: a.ID}},
	})
	check(t, err)
	f.sweep()
	worker, _ := f.pullRole(node.ID, domain.RunWorker)
	art := fixtureArtifact(domain.ArtifactCommit, "only the first repository")
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal(node.ID), kernel.RunReceipt{
		RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256,
	})
	if !errors.Is(err, kernel.ErrInvalid) {
		t.Fatalf("partial multi-repository receipt = %v, want ErrInvalid", err)
	}
	equal(t, "partial work cannot deliver", f.dossier(d.ID).State, domain.DossierRunning)

	cas := filepath.Join(filepath.Dir(f.path), "cas")
	artA, err := plugin.PutCommit(cas, tipA)
	check(t, err)
	artB, err := plugin.PutCommit(cas, tipB)
	check(t, err)
	repos := []domain.RepositoryDelivery{{RepoID: b.ID, CommitSHA256: artB.SHA256}, {RepoID: a.ID, CommitSHA256: artA.SHA256}}
	manifest, err := plugin.PutDelivery(cas, repos)
	check(t, err)
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal(node.ID), kernel.RunReceipt{
		RunID: worker.ID, LeaseEpoch: worker.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artA, artB, manifest}, DeliverySHA256: &manifest.SHA256, RepoDeliveries: repos,
		FileStats: []domain.FileStat{
			{Path: string(a.ID) + "/delivery.txt", Added: 1},
			{Path: string(b.ID) + "/delivery.txt", Added: 1},
		},
	})
	check(t, err)
	reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
	revLog := fixtureArtifact(domain.ArtifactLog, "reviewed both repositories")
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal(node.ID), kernel.RunReceipt{
		RunID: reviewer.ID, LeaseEpoch: reviewer.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{revLog},
		Review:    &kernel.ReviewDisposition{ArtifactSHA256: manifest.SHA256, Decision: domain.DecisionApprove},
	})
	check(t, err)
	var expected []domain.ID
	for _, repo := range repos {
		opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, merge.RepositoryTarget(repo.RepoID, "refs/heads/main"))
		expected = append(expected, domain.ID(opID))
		ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
			Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, RootCauseKey: "side_effect_authorization:" + string(opID),
			Question: "Publish the repository delivery?", Options: []string{"approve", "deny"},
		})
		check(t, err)
		_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
		check(t, err)
	}
	client := kernelClient{f: f, node: nodePrincipal(node.ID)}
	agent := nodeagent.New(nodeagent.Config{NodeID: node.ID, CASRoot: cas,
		RepoRoots: map[domain.ID]string{a.ID: first.root, b.ID: second.root}}, client, nil, nil,
		nodeagent.NewGitWorktreeManager(t.TempDir()), f.runner(node.ID), plugin.NewCommandVerifier(cas), f.clock)
	// Command checks gate publication: the verifier checks both worker commits first.
	worked, err := agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "pre-merge verifier executed", worked, true)
	f.sweep()
	worked, err = agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "multi-repository merge executed", worked, true)
	equal(t, "repository A protected commit", first.run("rev-parse", "HEAD"), tipA)
	equal(t, "repository B protected commit", second.run("rev-parse", "HEAD"), tipB)
	var published []domain.ID
	for _, ev := range f.audit() {
		if ev.Kind == domain.EventSideEffectCommitted {
			published = append(published, ev.EntityID)
		}
	}
	if !slices.Equal(expected, published) {
		t.Fatalf("publication order = %v, want %v", published, expected)
	}
	worked, err = agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "probe executed with both published checkouts", worked, true)
	equal(t, "whole delivery confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
}

// TestM1DeliveryProcesses drives the built teuet binary and the fake runtime.
// Deadline-sensitive drills stay in-process: teuet watch hardcodes wallClock.
func TestM1DeliveryProcesses(t *testing.T) {
	t.Parallel()
	g := newGitRepo(t)
	g.commit("anchor")
	p := newCLI(t)
	stopWatch := p.start("50ms")
	p.runJSON("budget", "set", "--scope", "team", "--daily-usd", "1000")

	obj := decodeID(t, p.runJSON("objective", "add", "--title", "Release M1", "--priority", "1"))
	kr := decodeID(t, p.runJSON("kr", "add", "--objective", string(obj), "--title", "End to end"))
	repo := decodeID(t, p.runJSON("repo", "add", "--path", g.root, "--all"))
	checkJSON := `{"id":"probe-1","kind":"probe","spec":"true","required":true}`
	targetJSON := `{"repo_id":"` + string(repo) + `","paths_hint":["delivery.txt"]}`
	dossierID := doEventItem(t, p.runJSON(
		// Declared complexity M, not the tiny derived default: this test exercises the
		// reviewed delivery path end to end; the complexity-S reviewer skip (dossier goal)
		// has its own dedicated kernel-level coverage.
		"do", "--detach", "--kr", string(kr), "--goal", "Write the delivery file",
		"--check", checkJSON, "--repo-target", targetJSON, "--complexity", "M",
	), "created").ID
	p.authorizeMerge(dossierID, "refs/heads/main")
	p.runJSON("node", "register", "--id", "node-proc", "--runtime", "fake", "--repo", string(repo))

	node := p.startNode("node-proc", "fake", "pool-proc", fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh), []string{
		"TEUET_FAKE_REMAINING_UNITS=8",
		"TEUET_FAKE_CAPACITY_UNITS=10",
		"TEUET_FAKE_COST=0.05",
		"TEUET_FAKE_OUTPUT=Reviewed delivery.txt:1.\nReview-Disposition: approve",
	}, repo, g)

	var succeeded m1Show
	var workerID domain.ID
	var workerEpoch int64
	p.poll("succeeded worker", func() bool {
		select {
		case <-node.done:
			body, _ := os.ReadFile(node.logPath)
			text := tail(body, 4000)
			t.Fatalf("node exited before a worker succeeded\n%s", text)
		default:
		}
		view := p.showFleetDossier(dossierID)
		for _, run := range view.Runs {
			if run.Role == domain.RunWorker && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
				succeeded = view
				workerID = run.ID
				workerEpoch = run.LeaseEpoch
				return true
			}
		}
		return false
	})

	refs := g.run("for-each-ref", "--format=%(refname)", "refs/heads/fleet")
	if !strings.Contains(refs, "refs/heads/fleet/") {
		t.Fatalf("fake worker did not publish a fleet ref: %q", refs)
	}
	now := p.snapshot()
	p.poll("node heartbeat", func() bool {
		now = p.snapshot()
		return len(now.Nodes.Value) > 0 && now.Nodes.Value[0].LastHeartbeat.Value != nil
	})
	if len(now.Pools.Value) == 0 || now.Pools.Value[0].Circuit != domain.CircuitClosed {
		t.Fatalf("Now pool circuit = %+v, want closed", now.Pools.Value)
	}
	if now.Budget.Value == nil || *now.Budget.Value < 0 || *now.Budget.Value > 1000 {
		t.Fatalf("budget remaining = %+v", now.Budget)
	}
	db := sqlLedger(t, filepath.Join(p.home, "ledger.sqlite"), true)
	checkSQLPairs(t, db)

	reviewerSeen := false
	deadline := time.Now().Add(testutil.WaitTimeout)
	for time.Now().Before(deadline) {
		view := p.showFleetDossier(dossierID)
		for _, run := range view.Runs {
			if run.Role == domain.RunReviewer {
				reviewerSeen = true
			}
		}
		if reviewerSeen {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	beforeAttempts := len(succeeded.Attempts)
	stopWatch()
	p.start("50ms")
	advanced := p.snapshot().AsOf
	p.poll("restarted watcher scan", func() bool {
		return p.snapshot().AsOf.After(advanced)
	})
	after := p.showFleetDossier(dossierID)
	var found bool
	for _, run := range after.Runs {
		if run.ID == workerID {
			found = true
			equal(t, "worker epoch after restart", run.LeaseEpoch, workerEpoch)
			if run.Outcome == nil || *run.Outcome != domain.RunSucceeded {
				t.Fatalf("worker outcome changed: %+v", run)
			}
		}
	}
	if !found {
		t.Fatal("succeeded worker disappeared after watcher restart")
	}
	equal(t, "attempt count after restart", len(after.Attempts), beforeAttempts)
	if after.Dossier.ConfirmBasis != nil && !verifierSucceeded(after) {
		t.Fatalf("confirmation appeared without a finished verifier: %v", *after.Dossier.ConfirmBasis)
	}
	checkSQLPairs(t, db)

	t.Run("confirmation", func(t *testing.T) {
		if !reviewerSeen {
			t.Fatal("successful delivery did not queue a reviewer")
		}
		var final m1Show
		for end := time.Now().Add(testutil.WaitTimeout); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			if final = p.showFleetDossier(dossierID); final.Dossier.State == domain.DossierConfirmed {
				break
			}
		}
		if final.Dossier.State != domain.DossierConfirmed {
			for _, r := range final.Runs {
				t.Logf("run %s role=%s outcome=%v", r.ID, r.Role, r.Outcome)
			}
			t.Fatalf("dossier state = %s, want confirmed", final.Dossier.State)
		}
		if final.Dossier.ConfirmBasis == nil {
			t.Fatal("confirmed dossier has no confirmation basis")
		}
		checkSQLPairs(t, db)
	})
}

func verifierSucceeded(view m1Show) bool {
	for _, run := range view.Runs {
		if run.Role == domain.RunVerifier && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			return true
		}
	}
	return false
}
