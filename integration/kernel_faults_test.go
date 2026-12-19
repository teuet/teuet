package integration

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestM1NodeDrop(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	node1 := f.registerNode("node-1", nil)
	node2 := f.registerNode("node-2", nil)
	f.reportProbe(node1.ID, "pool-1", 10, true, "", nil)
	f.reportProbe(node2.ID, "pool-2", 1, true, "", nil)
	f.heartbeat(node1.ID, nil)
	var heartbeats int
	f.view(func(r store.Reader) error {
		rows, err := r.NodeHeartbeats(f.ctx())
		heartbeats = len(rows)
		return err
	})
	equal(t, "heartbeat rows", heartbeats, 1)
	for _, row := range f.audit() {
		if row.Kind == "node.heartbeat" || row.Detail.ReasonCode == "heartbeat" {
			t.Fatalf("heartbeat wrote an audit row: %+v", row)
		}
	}

	d := f.openDossier("Survive a dropped node", nil, nil, nil)
	reworkBefore := d.ReworkCount
	f.sweep()
	leased := f.pull(node1.ID)
	if !leased.Leased || leased.Run == nil || leased.Run.LeaseEpoch <= 0 {
		t.Fatalf("node 1 did not receive a lease: %+v", leased)
	}
	original := *leased.Run
	if original.LeaseExpiresAt == nil {
		t.Fatal("lease has no expiry")
	}

	f.advance(dispatch.LeaseTTL)
	f.heartbeat(node2.ID, nil)
	f.sweep()

	lost := runByID(t, f.runs(d.ID), original.ID)
	equal(t, "lost outcome", mustOutcome(t, lost), domain.RunLeaseLost)
	equal(t, "bumped epoch", lost.LeaseEpoch, original.LeaseEpoch+1)
	equal(t, "lease_lost events", countEvents(f.audit(), domain.EventRunLeaseLost, original.ID), 1)
	d = f.dossier(d.ID)
	equal(t, "rework unchanged", d.ReworkCount, reworkBefore)
	if d.ConfirmBasis != nil || d.State == domain.DossierConfirmed {
		t.Fatalf("dropped lease confirmed the dossier: %+v", d)
	}
	var envAttempts int
	for _, attempt := range d.Attempts {
		if attempt.FailureClass != nil && *attempt.FailureClass == domain.FailureEnvironment {
			envAttempts++
			if attempt.CountsAgainstBudget {
				t.Fatalf("environment attempt counts against budget: %+v", attempt)
			}
		}
	}
	equal(t, "environment attempts", envAttempts, 1)

	var replacement *domain.Run
	for _, run := range f.runs(d.ID) {
		if run.ID != original.ID && run.EndedAt == nil && run.LeaseEpoch == 0 {
			cp := run
			replacement = &cp
		}
	}
	if replacement == nil {
		t.Fatalf("no replacement queued: %+v", f.runs(d.ID))
	}

	_, err := f.l0.RecordReceipt(f.ctx(), nodePrincipal(node1.ID), kernel.RunReceipt{
		RunID: original.ID, LeaseEpoch: original.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{fixtureArtifact(domain.ArtifactCommit, "stale")},
	})
	if !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("old-epoch receipt error = %v, want ErrStaleEpoch", err)
	}
	links := f.viewDossier(d.ID).ArtifactLinks
	if len(links) != 0 {
		t.Fatalf("stale receipt linked artifacts: %+v", links)
	}
	if f.dossier(d.ID).State == domain.DossierConfirmed {
		t.Fatal("stale receipt confirmed the dossier")
	}

	again := f.pull(node1.ID)
	if again.Leased {
		t.Fatalf("lost node pulled a lease: %+v", again)
	}
	next := f.pull(node2.ID)
	if !next.Leased || next.Run == nil || next.Run.ID != replacement.ID {
		t.Fatalf("node 2 did not take the replacement: %+v", next)
	}
	if next.Run.LeaseEpoch <= replacement.LeaseEpoch {
		t.Fatalf("replacement epoch = %d, want a grant above %d", next.Run.LeaseEpoch, replacement.LeaseEpoch)
	}

	// Replay the original nonce with the replacement's current run ID and epoch.
	equal(t, "original lease has a nonce", leased.LeaseNonce != "", true)
	equal(t, "replacement lease has a fresh nonce", next.LeaseNonce != "" && next.LeaseNonce != leased.LeaseNonce, true)
	actor := nodePrincipal(node2.ID)
	req := kernel.CheckSideEffectRequest{
		DossierID: d.ID, RunID: next.Run.ID, LeaseEpoch: next.Run.LeaseEpoch,
		LeaseNonce: leased.LeaseNonce, IntentRev: d.Intent.Rev, Action: domain.ActionPush, Target: "refs/heads/fleet/work",
	}
	denied, err := f.l0.CheckSideEffect(f.ctx(), actor, req)
	check(t, err)
	equal(t, "old nonce is stale ownership", denied.Allowed, false)
	equal(t, "stale ownership reason", denied.Reason, "stale_lease_epoch")
	req.LeaseNonce = next.LeaseNonce
	grant, err := f.l0.CheckSideEffect(f.ctx(), actor, req)
	check(t, err)
	equal(t, "current nonce passes", grant.Allowed, true)
	f.advance(time.Second)
	repeat, err := f.l0.CheckSideEffect(f.ctx(), actor, req)
	check(t, err)
	equal(t, "repeat returns the original grant", repeat, grant)
	receipt := kernel.RecordSideEffectRequest{
		OpID: grant.SideEffect.OpID, RunID: req.RunID, LeaseEpoch: req.LeaseEpoch,
		LeaseNonce: leased.LeaseNonce, State: domain.SideEffectCommitted,
	}
	_, err = f.l0.RecordSideEffect(f.ctx(), actor, receipt)
	equal(t, "receipt with stale nonce rejected", errors.Is(err, kernel.ErrStaleEpoch), true)
	receipt.LeaseNonce = next.LeaseNonce
	committed, err := f.l0.RecordSideEffect(f.ctx(), actor, receipt)
	check(t, err)
	equal(t, "matching receipt commits", committed.State, domain.SideEffectCommitted)
	equal(t, "op retains nonce hash", committed.LeaseNonceHash, dispatch.LeaseNonceHash(next.LeaseNonce))
	equal(t, "op retains node ID", committed.NodeID, node2.ID)
	pairedEvents(t, f.db)
}

func TestM1QuotaFailover(t *testing.T) {
	fakeBin := fakeBinary(t)
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode("node-quota", nil)
	// Stay inside the 10-minute probe freshness window and inside the 120s lease
	// so the held pool-B unit still counts as in flight when A becomes eligible.
	retry := fleetStart.Add(2 * time.Minute)
	msg := "usage limit reached, try again at " + retry.Format(time.RFC3339)

	for _, spec := range []struct {
		pool      string
		remaining string
	}{{"pool-a", "10"}, {"pool-b", "1"}} {
		resp := probeFake(t, fakeBin, map[string]string{
			"TEUET_FAKE_REMAINING_UNITS": spec.remaining,
			"TEUET_FAKE_CAPACITY_UNITS":  "10",
		})
		if !resp.OK || resp.RemainingUnits == nil {
			t.Fatalf("fake probe %s = %+v", spec.pool, resp)
		}
		f.reportProbe(node.ID, spec.pool, *resp.RemainingUnits, true, "", nil)
	}

	d1 := f.openDossier("Quota dossier one", nil, nil, nil)
	d2 := f.openDossier("Quota dossier two", nil, nil, nil)
	f.sweep()
	for _, d := range []domain.Dossier{d1, d2} {
		runs := f.runs(d.ID)
		if len(runs) != 1 || runs[0].PoolID != "pool-a" || runs[0].LeaseEpoch != 0 {
			t.Fatalf("dossier %s did not queue on pool A: %+v", d.ID, runs)
		}
	}
	first := f.pull(node.ID)
	second := f.pull(node.ID)
	if !first.Leased || !second.Leased || first.Run == nil || second.Run == nil {
		t.Fatalf("expected two leases before the quota receipts: %+v %+v", first, second)
	}
	if first.Run.PoolID != "pool-a" || second.Run.PoolID != "pool-a" {
		t.Fatalf("leases were not on pool A: %s %s", first.Run.PoolID, second.Run.PoolID)
	}

	adapterErr := quotaFromFake(t, fakeBin, msg, retry)
	if adapterErr.Message != msg {
		t.Fatalf("adapter message = %q", adapterErr.Message)
	}
	for _, run := range []domain.Run{*first.Run, *second.Run} {
		finished := f.receipt(node.ID, run, kernel.RunReceipt{
			Outcome: domain.RunFailed, ErrorClass: string(plugin.ErrorQuota),
			ErrorMessage: adapterErr.Message, RetryAt: &retry,
		})
		equal(t, "quota outcome", mustOutcome(t, finished), domain.RunFailed)
	}

	equal(t, "circuit opened once", countEvents(f.audit(), domain.EventPoolCircuitOpened, "pool-a"), 1)
	poolA := f.pool("pool-a")
	equal(t, "pool A circuit", poolA.Circuit, domain.CircuitOpen)
	if poolA.RetryAt == nil || !poolA.RetryAt.Equal(retry) {
		t.Fatalf("pool A retry = %v", poolA.RetryAt)
	}
	poolB := f.pool("pool-b")
	if poolB.RemainingUnits.Value == nil || *poolB.RemainingUnits.Value != 1 {
		t.Fatalf("pool B remaining = %+v", poolB.RemainingUnits)
	}

	var failovers int
	for _, id := range []domain.ID{d1.ID, d2.ID} {
		d := f.dossier(id)
		equal(t, "rework after quota", d.ReworkCount, 0)
		for _, run := range f.runs(id) {
			if run.FailoverFrom != nil && run.EndedAt == nil {
				failovers++
				if run.PoolID != "pool-b" {
					t.Fatalf("failover landed on %s, want pool-b", run.PoolID)
				}
			}
		}
	}
	equal(t, "failover runs", failovers, 2)
	if countEvents(f.audit(), domain.EventRunFailover, "") < 2 {
		t.Fatal("missing run.failover events")
	}

	groups := readValue(t, "inbox", f.now().Inbox)
	if !slices.ContainsFunc(groups, func(g domain.InboxGroup) bool {
		if g.RootCauseKey != "quota_exhausted:pool-a" {
			return false
		}
		have := append([]domain.ID{}, g.DossierIDs...)
		for _, alert := range g.Alerts {
			have = append(have, alert.DossierIDs...)
		}
		return slices.Contains(have, d1.ID) && slices.Contains(have, d2.ID)
	}) {
		t.Fatalf("inbox missing the shared pool A group: %+v", groups)
	}

	admitted := f.pull(node.ID)
	if !admitted.Leased || admitted.Run == nil || admitted.Run.PoolID != "pool-b" {
		t.Fatalf("expected one pool B admission: %+v", admitted)
	}
	held := f.pull(node.ID)
	if held.Leased {
		t.Fatalf("second pull herded onto a full pool: %+v", held)
	}

	f.reportProbe(node.ID, "pool-a", 10, false, string(domain.FailureQuota), nil)
	equal(t, "circuit still opened once", countEvents(f.audit(), domain.EventPoolCircuitOpened, "pool-a"), 1)
	groups = readValue(t, "inbox", f.now().Inbox)
	quotaGroups := 0
	for _, g := range groups {
		if g.RootCauseKey == "quota_exhausted:pool-a" {
			quotaGroups++
		}
	}
	equal(t, "quota inbox groups", quotaGroups, 1)

	cResp := probeFake(t, fakeBin, map[string]string{
		"TEUET_FAKE_PROBE_OK":          "false",
		"TEUET_FAKE_PROBE_ERROR_CLASS": "quota",
		"TEUET_FAKE_PROBE_ERROR_MSG":   "usage limit reached",
		"TEUET_FAKE_REMAINING_UNITS":   "0",
		"TEUET_FAKE_CAPACITY_UNITS":    "1",
	})
	if cResp.OK || cResp.Error == nil || cResp.Error.Class != plugin.ErrorQuota || cResp.Error.RetryAt != nil {
		t.Fatalf("pool C probe = %+v", cResp)
	}
	snap := f.reportProbe(node.ID, "pool-c", 0, false, string(domain.FailureQuota), nil)
	delay := f.broker.Backoff(snap.ID, snap.IncidentID, 1)
	if delay < 0 || delay > broker.BackoffCap {
		t.Fatalf("backoff %s outside [0, %s]", delay, broker.BackoffCap)
	}
	want := f.clock.at.Add(delay).UTC().Truncate(time.Microsecond)
	if snap.RetryAt == nil || !snap.RetryAt.Equal(want) {
		t.Fatalf("jitter retry = %v, want %v (delay %s)", snap.RetryAt, want, delay)
	}
	same := f.broker.Backoff(snap.ID, snap.IncidentID, 1)
	if same != delay {
		t.Fatalf("backoff not stable: %s vs %s", same, delay)
	}
	spread := []time.Duration{
		f.broker.Backoff("pool-a", "incident-1", 1),
		f.broker.Backoff("pool-b", "incident-1", 1),
		f.broker.Backoff("pool-a", "incident-2", 1),
		f.broker.Backoff("pool-a", "incident-1", 2),
	}
	uniform := true
	for _, d := range spread[1:] {
		if d != spread[0] {
			uniform = false
		}
		if d < 0 || d > broker.BackoffCap {
			t.Fatalf("spread delay %s exceeds the cap", d)
		}
	}
	if uniform {
		t.Fatalf("backoff did not spread across pool/incident/attempt: %v", spread)
	}

	f.clock.at = retry
	recovered := f.pull(node.ID)
	if !recovered.Leased || recovered.Run == nil || recovered.Run.PoolID != "pool-a" {
		t.Fatalf("queued run did not return to pool A after retry_at: %+v", recovered)
	}
	pairedEvents(t, f.db)
}

func TestM1ReclaimPreservesUnknownMergeOutcome(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	g, _, _ := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("node-merge", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-merge", 8, true, "", nil)
	d := f.openDossier("Land the change", nil, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
	run, d, _ := f.deliverThroughMerge(node.ID, d, 0.05)
	grant := f.sideEffect(owner, run, d, run.LeaseEpoch)
	if !grant.Allowed {
		t.Fatalf("merge fence refused: %+v", grant)
	}
	_, err := f.l0.RecordSideEffect(f.ctx(), nodePrincipal(node.ID), kernel.RecordSideEffectRequest{
		OpID: grant.SideEffect.OpID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: f.nonces[run.ID],
		State: domain.SideEffectOutcomeUnknown,
	})
	check(t, err)
	// The node drops after persisting the side effect but before its run receipt.
	f.advance(dispatch.LeaseTTL)
	f.sweep()
	lost := runByID(t, f.runs(d.ID), run.ID)
	equal(t, "run retains its unknown outcome", mustOutcome(t, lost), domain.RunOutcomeUnknown)
	equal(t, "lease epoch advanced", lost.LeaseEpoch, run.LeaseEpoch+1)
	pairedEvents(t, f.db)
}

func TestM1StaleEpochSideEffect(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	g, base, tip := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("node-fence", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-fence", 8, true, "", nil)
	d := f.openDossier("Fence the protected ref", nil, []domain.RepoTarget{{
		RepoID: repo.ID, PathsHint: []string{"delivery.txt"},
	}}, nil)
	mergeRun, d, _ := f.deliverThroughMerge(node.ID, d, 0.05)
	epoch := mergeRun.LeaseEpoch

	passed := f.sideEffect(owner, mergeRun, d, epoch)
	if !passed.Allowed || passed.SideEffect.State != domain.SideEffectRequested {
		t.Fatalf("first fence check = %+v", passed)
	}

	peer := domain.Principal{ID: "second-human", Kind: domain.PrincipalHuman}
	parked, err := f.l0.ApplySteer(f.ctx(), peer, parkRequest(f.dossier(d.ID)))
	check(t, err)
	equal(t, "park", parked.Outcome, steer.Applied)
	revoked := runByID(t, f.runs(d.ID), mergeRun.ID)
	if revoked.LeaseEpoch <= epoch || revoked.Cost != nil {
		t.Fatalf("park did not bump the epoch and leave cost unset: %+v", revoked)
	}
	equal(t, "revoked outcome", mustOutcome(t, revoked), domain.RunCancelled)

	result, err := f.runner(node.ID).Execute(f.leaseContext(mergeRun), g.root, mergeRun.ID, epoch, mergeBatch(d, mergeRun, tip))
	check(t, err)
	if len(result.Rejected) != 1 || len(result.Committed) != 0 {
		t.Fatalf("stale runner result = %+v", result)
	}
	equal(t, "protected ref", g.run("rev-parse", "HEAD"), base)
	rejected := f.sideEffect(nodePrincipal(node.ID), mergeRun, f.dossier(d.ID), epoch)
	if rejected.Allowed || rejected.Reason != "stale_lease_epoch" || rejected.SideEffect.State != domain.SideEffectRequested {
		t.Fatalf("stale fence = %+v", rejected)
	}
	if countEvents(f.audit(), domain.EventSideEffectFenceRejected, "") < 1 {
		t.Fatal("missing side_effect.fence_rejected")
	}

	cost, basis := measuredPtr(0)
	_, err = f.l0.RecordReceipt(f.ctx(), nodePrincipal(node.ID), kernel.RunReceipt{
		RunID: mergeRun.ID, LeaseEpoch: epoch, Outcome: domain.RunSucceeded, Cost: cost, CostBasis: basis,
	})
	if !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("old merge receipt error = %v, want ErrStaleEpoch", err)
	}
	if f.dossier(d.ID).State == domain.DossierConfirmed {
		t.Fatal("stale merge receipt confirmed the dossier")
	}
	pairedEvents(t, f.db)
}

type revokeAfterFinalCheck struct {
	merge.Fence
	checks int
	revoke func()
}

func (f *revokeAfterFinalCheck) Check(ctx context.Context, req merge.FenceCheckRequest) (merge.FenceCheckResult, error) {
	result, err := f.Fence.Check(ctx, req)
	f.checks++
	if f.checks == 2 && result.Allowed {
		f.revoke()
	}
	return result, err
}

func TestM1RevocationAfterFinalCheckCannotMoveProtectedRef(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	g, base, tip := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("node-ref-fence", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-ref-fence", 8, true, "", nil)
	d := f.openDossier("Fence the ref transaction", nil, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
	run, d, _ := f.deliverThroughMerge(node.ID, d, 0.05)
	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: "side_effect_authorization:" + string(opID), Question: "Authorize the merge?",
		Options: []string{"approve", "deny"},
	})
	check(t, err)
	_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
	check(t, err)

	client := kernelClient{f: f, node: nodePrincipal(node.ID)}
	fence := &revokeAfterFinalCheck{Fence: nodeagent.NewFence(client), revoke: func() {
		parked, err := f.l0.ApplySteer(f.ctx(), owner, parkRequest(f.dossier(d.ID)))
		check(t, err)
		equal(t, "park", parked.Outcome, steer.Applied)
	}}
	runner := merge.NewRunner(merge.NewPlanner(), nodeagent.NewLocalGit(client), fence)
	result, err := runner.Execute(f.leaseContext(run), g.root, run.ID, run.LeaseEpoch, mergeBatch(d, run, tip))
	equal(t, "protected ref after park", g.run("rev-parse", "HEAD"), base)
	// The park revoked the lease, so the run cannot even record the refused publish (K6).
	expectError(t, err, kernel.ErrStaleEpoch)
	equal(t, "nothing published", len(result.Committed), 0)
	equal(t, "no operation marker", g.run("for-each-ref", "refs/teuet-ops"), "")
}

func TestM1OutstandingIrreversibleGrantSurvivesReclaim(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode("node-lost-grant", nil)
	f.reportProbe(node.ID, "pool-lost-grant", 8, true, "", nil)
	d := f.openDossier("Recover an outstanding deploy", nil, nil, nil)
	// No repository is registered, so a commit delivery must not lease a merge.
	// A deploy receipt still reaches delivery, and ActionDeploy does not require
	// a merge run. The reviewer stays leased so reclaim can recover its grant.
	f.sweep()
	worker, _ := f.pullRole(node.ID, domain.RunWorker)
	art := fixtureArtifact(domain.ArtifactDeployReceipt, "m1 deploy "+string(d.ID))
	f.succeed(node.ID, worker, []domain.Artifact{art}, &art.SHA256, nil, 0.05)
	d = f.dossier(d.ID)
	run, _ := f.pullRole(node.ID, domain.RunReviewer)
	initial := kernel.CheckSideEffectRequest{
		DossierID: d.ID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: f.nonces[run.ID], IntentRev: d.Intent.Rev,
		Action: domain.ActionDeploy, Target: "prod/first",
	}
	grant, err := f.l0.CheckSideEffect(f.ctx(), owner, initial)
	check(t, err)
	equal(t, "first grant", grant.Allowed, true)
	other := initial
	other.Target = "prod/second"
	blocked, err := f.l0.CheckSideEffect(f.ctx(), owner, other)
	check(t, err)
	equal(t, "different deploy is held while grant is outstanding", blocked.Reason, "prior_outcome_requested")
	f.advance(dispatch.LeaseTTL)
	f.sweep()

	var saved domain.SideEffect
	f.view(func(r store.Reader) error {
		var err error
		saved, err = r.SideEffect(f.ctx(), grant.SideEffect.OpID)
		return err
	})
	equal(t, "unreported grant calls for recovery", saved.State, domain.SideEffectOutcomeUnknown)
	if !slices.ContainsFunc(f.asks(&d.ID), func(a domain.Ask) bool {
		return a.State == domain.AskOpen && a.RootCauseKey == "outcome_unknown:"+string(saved.OpID)
	}) {
		t.Fatal("reclaim left no open resolution Ask")
	}
	lost := runByID(t, f.runs(d.ID), run.ID)
	equal(t, "run held for recovery", mustOutcome(t, lost), domain.RunOutcomeUnknown)
	f.advance(24 * time.Hour)
	f.sweep()
	equal(t, "unresolved timeout still blocks", f.dossier(d.ID).WaitingOn, domain.WaitHuman)
	resolved, err := f.l0.ResolveSideEffect(f.ctx(), owner, kernel.ResolveSideEffectRequest{
		OpID: saved.OpID, State: domain.SideEffectCommitted, ResultRef: "deployment-1",
	})
	check(t, err)
	equal(t, "operator resolution persists", resolved.State, domain.SideEffectCommitted)
	if f.dossier(d.ID).WaitingOn == domain.WaitHuman {
		t.Fatal("resolved operation still held by its timed-out Ask")
	}
	pairedEvents(t, f.db)
}

func TestM1MultiSteerConflict(t *testing.T) {
	for _, tc := range []struct {
		name   string
		winner domain.Principal
	}{
		{"two L3 steers", domain.Principal{ID: "l3-a", Kind: domain.PrincipalL3}},
		{"owner precedence", owner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testMultiSteerConflict(t, tc.winner)
		})
	}
}

func testMultiSteerConflict(t *testing.T, winner domain.Principal) {
	t.Helper()
	f := newFleet(t)
	f.setCap(1000)
	g, base, tip := protectableRepo(t)
	repo := f.registerRepo(g)
	l3b := domain.Principal{ID: "l3-b", Kind: domain.PrincipalL3}
	d := f.openDossier("Ship the integration gate", nil, nil, nil)

	held := domain.IntentDraft{Goal: "Hold the fleet branch"}
	first, err := f.l0.ApplySteer(f.ctx(), l3b, goalRequest(d, held))
	check(t, err)
	equal(t, "first L3 steer", first.Outcome, steer.Applied)
	if first.Steer == nil {
		t.Fatal("missing first steer")
	}
	d = f.dossier(d.ID)
	baseRev := d.Rev
	land := domain.IntentDraft{Goal: "Land the reviewed delivery"}
	rewrite := domain.IntentDraft{Goal: "Rewrite the delivery"}
	winReq := goalRequest(d, land, first.Steer.ID)
	loseReq := goalRequest(d, rewrite)
	loseReq.BaseRev = &baseRev

	won, err := f.l0.ApplySteer(f.ctx(), winner, winReq)
	check(t, err)
	equal(t, "same-base winner", won.Outcome, steer.Applied)
	if won.Steer == nil {
		t.Fatal("missing winning steer")
	}
	lost, err := f.l0.ApplySteer(f.ctx(), l3b, loseReq)
	check(t, err)
	equal(t, "same-base loser", lost.Outcome, steer.Stale)
	if !slices.ContainsFunc(lost.Delta, func(row domain.AuditRow) bool {
		return row.DossierRev != nil && *row.DossierRev == lost.CurrentRev
	}) {
		t.Fatalf("stale delta missing the winning revision: %+v", lost.Delta)
	}

	d = f.dossier(d.ID)
	equal(t, "winner goal", d.Intent.Goal, land.Goal)
	rebased, err := f.l0.ApplySteer(f.ctx(), l3b, goalRequest(d, held, won.Steer.ID))
	check(t, err)
	if rebased.Outcome != steer.Contested || rebased.Conflict == nil || rebased.Conflict.ResolvedAt != nil {
		t.Fatalf("counter-override did not leave an open contest: %+v, conflict=%+v", rebased, rebased.Conflict)
	}
	d = f.dossier(d.ID)
	equal(t, "owner goal still the winner", d.Intent.Goal, land.Goal)
	equal(t, "contest rev", rebased.CurrentRev, d.Rev)
	groups := readValue(t, "inbox", f.now().Inbox)
	if !slices.ContainsFunc(groups, func(g domain.InboxGroup) bool {
		return slices.ContainsFunc(g.Conflicts, func(c domain.SteerConflict) bool {
			return c.ID == rebased.Conflict.ID && c.ResolvedAt == nil
		})
	}) {
		t.Fatalf("inbox hid the open contest: %+v", groups)
	}

	node := f.registerNode("node-steer", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-steer", 8, true, "", nil)
	mergeRun, d, _ := f.deliverThroughMerge(node.ID, d, 0.05)
	epoch := mergeRun.LeaseEpoch
	blocked := f.sideEffect(owner, mergeRun, d, epoch)
	if blocked.Allowed || blocked.Reason != "open_steer_contest" {
		t.Fatalf("fence during contest = %+v", blocked)
	}
	result, err := f.runner(node.ID).Execute(f.leaseContext(mergeRun), g.root, mergeRun.ID, epoch, mergeBatch(d, mergeRun, tip))
	check(t, err)
	if len(result.Committed) != 0 {
		t.Fatalf("contest allowed a publish: %+v", result)
	}
	equal(t, "protected ref during contest", g.run("rev-parse", "HEAD"), base)
	groups = readValue(t, "inbox", f.now().Inbox)
	if !slices.ContainsFunc(groups, func(g domain.InboxGroup) bool {
		return slices.ContainsFunc(g.Conflicts, func(c domain.SteerConflict) bool {
			return c.ID == rebased.Conflict.ID
		})
	}) {
		t.Fatalf("inbox dropped the contest after the refused fence: %+v", groups)
	}

	deadline := f.clock.at.Add(time.Millisecond)
	ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskIrreversibleRisk, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
		Question: "Approve the irreversible merge during the contest?", Options: []string{"approve", "deny"},
		Deadline: &deadline, TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP0,
	})
	check(t, err)
	f.advance(time.Millisecond)
	f.sweep()
	asks := f.asks(&d.ID)
	var timed domain.Ask
	for _, item := range asks {
		if item.ID == ask.ID {
			timed = item
		}
	}
	equal(t, "ask state", timed.State, domain.AskTimedOut)
	if timed.AnswerOption != nil || timed.AnswerVerdict != nil {
		t.Fatalf("timed-out irreversible ask was approved: %+v", timed)
	}
	if runByID(t, f.runs(d.ID), mergeRun.ID).LeaseEpoch != epoch {
		t.Fatal("1ms sweep revoked the merge lease")
	}

	d = f.dossier(d.ID)
	resolved, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		BaseRev: &d.Rev, ResolvesConflictID: &rebased.Conflict.ID,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: d.Intent.Goal}},
	})
	check(t, err)
	equal(t, "owner resolution", resolved.Outcome, steer.Applied)
	d = f.dossier(d.ID)
	equal(t, "resolved revision", resolved.CurrentRev, d.Rev)
	if d.Rev == baseRev {
		t.Fatalf("reaffirm did not advance the dossier revision: %d", d.Rev)
	}
	live := runByID(t, f.runs(d.ID), mergeRun.ID)
	equal(t, "merge epoch after reaffirm", live.LeaseEpoch, epoch)
	if live.EndedAt != nil {
		t.Fatalf("reaffirm revoked the merge lease: %+v", live)
	}
	if resolved.Steer == nil || !slices.ContainsFunc(f.conflicts(d.ID), func(conflict domain.SteerConflict) bool {
		return conflict.ID == rebased.Conflict.ID && conflict.ResolvedAt != nil &&
			conflict.ResolutionSteerID != nil && *conflict.ResolutionSteerID == resolved.Steer.ID
	}) {
		t.Fatal("explicit owner steer did not resolve the contest")
	}
	allowed := f.sideEffect(owner, live, d, epoch)
	if !allowed.Allowed {
		t.Fatalf("fence after resolution = %+v", allowed)
	}
	// A merge is reversible by a normal revert, so the policy needs no authorization once the contest is resolved.
	published, err := f.runner(node.ID).Execute(f.leaseContext(live), g.root, live.ID, epoch, mergeBatch(d, live, tip))
	check(t, err)
	if len(published.Committed) != 1 {
		t.Fatalf("resolved contest did not publish: %+v", published)
	}
	equal(t, "protected ref after resolution", g.run("rev-parse", "HEAD"), tip)
	pairedEvents(t, f.db)
}

// TestM1CostIsObservedNeverABreaker drives spend through and far past the team cap end to
// end (SPEC §10.1): every run keeps its requested tier, nothing parks, waits on budget, or
// raises a budget alert, and the spend stays recorded and shown against the cap.
func TestM1CostIsObservedNeverABreaker(t *testing.T) {
	f := newFleet(t)
	f.setCap(100)
	node := f.registerNode("node-cost", nil)
	f.reportProbe(node.ID, "pool-cost", 8, true, "", nil)
	mid := domain.TierMid
	d := f.openDossier("Spend past every old breaker", nil, nil, &mid)
	for _, spend := range []float64{70, 15, 15, 100} {
		f.sweep()
		run := mustPull(t, f, node.ID)
		equal(t, "requested tier at every spend level", tierOf(run), "mid")
		near(t, "tier estimate", run.ReservedCost, 0.10)
		equal(t, "no run hard cap", run.CostCapUSD == nil, true)
		f.succeed(node.ID, run, nil, nil, nil, spend)
	}

	f.sweep()
	d = f.dossier(d.ID)
	if d.State == domain.DossierParked || d.WaitingOn == domain.WaitBudget {
		t.Fatalf("$200 against a $100 cap held the dossier: state=%s waiting_on=%s", d.State, d.WaitingOn)
	}
	mustPull(t, f, node.ID)
	view := f.now()
	if v := view.Budget.Value; v == nil || *v != 0 || view.Budget.Basis == nil {
		t.Fatalf("remaining team budget = %+v, want a shown $0 (spend is past the cap)", view.Budget)
	}
	for _, g := range readValue(t, "inbox", view.Inbox) {
		for _, a := range g.Alerts {
			if a.Kind == domain.AlertBudgetStop || a.Kind == domain.AlertBudgetWarning {
				t.Fatalf("observe-only cost raised %s: %+v", a.Kind, a)
			}
		}
	}
	pairedEvents(t, f.db)
}

func TestM1LeaseGrantOutboxRollback(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode("node-rollback", nil)
	f.reportProbe(node.ID, "pool-rollback", 8, true, "", nil)
	d := f.openDossier("Roll back a failed grant", nil, nil, nil)
	f.sweep()
	queued := f.runs(d.ID)
	if len(queued) != 1 || queued[0].LeaseEpoch != 0 {
		t.Fatalf("expected one queued run: %+v", queued)
	}
	before := len(f.audit())

	raw, err := sql.Open("sqlite", ledgerDSN(f.path))
	check(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER abort_outbox BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'injected outbox failure'); END`)
	check(t, err)
	t.Cleanup(func() {
		_, _ = raw.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS abort_outbox`)
	})

	_, err = f.l0.PullLease(f.ctx(), nodePrincipal(node.ID), kernel.PullLeaseRequest{NodeID: node.ID})
	if err == nil {
		t.Fatal("lease grant succeeded while outbox inserts were aborted")
	}
	afterFail := f.runs(d.ID)
	if len(afterFail) != 1 || afterFail[0].LeaseEpoch != 0 || afterFail[0].NodeID != "" {
		t.Fatalf("grant was not rolled back: %+v", afterFail)
	}
	equal(t, "dossier still open", f.dossier(d.ID).State, domain.DossierOpen)
	equal(t, "audit length after rollback", len(f.audit()), before)

	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS abort_outbox`)
	check(t, err)
	granted := f.pull(node.ID)
	if !granted.Leased || granted.Run == nil || granted.Run.LeaseEpoch <= 0 {
		t.Fatalf("lease did not grant after the trigger was dropped: %+v", granted)
	}
	pairedEvents(t, f.db)
}

func runByID(t *testing.T, runs []domain.Run, id domain.ID) domain.Run {
	t.Helper()
	for _, run := range runs {
		if run.ID == id {
			return run
		}
	}
	t.Fatalf("run %s not found", id)
	return domain.Run{}
}

func mustPull(t *testing.T, f *fleet, node domain.ID) domain.Run {
	t.Helper()
	res := f.pull(node)
	if !res.Leased || res.Run == nil {
		t.Fatalf("expected a lease: %+v", res)
	}
	return *res.Run
}

func tierOf(run domain.Run) string {
	if run.ModelTier == nil {
		return ""
	}
	return *run.ModelTier
}
