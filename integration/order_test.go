package integration

import (
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// restart closes the ledger and starts another L0 on the same file.
func (f *fleet) restart() {
	f.t.Helper()
	check(f.t, f.db.Close())
	f.db = openTestLedger(f.t, f.path)
	f.configure(kernel.Config{})
	f.sweep()
}

// pullItem leases one run of role for d, or none when d has to wait.
func (f *fleet) pullItem(node domain.ID, role domain.RunRole, d domain.Dossier) *domain.Run {
	f.t.Helper()
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), kernel.PullLeaseRequest{NodeID: node})
	check(f.t, err)
	if !res.Leased {
		return nil
	}
	equal(f.t, "leased role", res.Run.Role, role)
	equal(f.t, "leased item", *res.Run.DossierID, d.ID)
	f.nonces[res.Run.ID] = res.LeaseNonce
	return res.Run
}

func (f *fleet) order(d, after domain.Dossier, atMerge bool) domain.OrderResult {
	f.t.Helper()
	result, err := f.l0.SetDependencies(f.ctx(), owner, d.ID, f.dossier(d.ID).Rev,
		domain.Order{After: []domain.ID{after.ID}, AtMerge: atMerge, Setting: domain.Setting{Reason: "shared files"}})
	check(f.t, err)
	return result
}

func (f *fleet) waitOf(d domain.Dossier) domain.DossierWait {
	f.t.Helper()
	for _, w := range readValue(f.t, "waiting", f.now().Waiting) {
		if w.DossierID == d.ID {
			view := f.viewDossier(d.ID).Wait
			if view == nil || w.Detail == nil || view.Detail == nil || *view.Detail != *w.Detail {
				f.t.Fatalf("item view and Now disagree: %+v, %+v", view, w)
			}
			return w
		}
	}
	return domain.DossierWait{}
}

func TestOrderHoldsStartAndMergeAcrossRestart(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	g, _, _ := protectableRepo(t)
	repo := f.registerRepo(g)
	node := f.registerNode("node-alice", []domain.ID{repo.ID}).ID
	f.reportProbe(node, "pool-alice", 8, true, "", nil)
	targets := []domain.RepoTarget{{RepoID: repo.ID}}
	checks := []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}}
	first := f.openDossier("Agree on the format", checks, targets, nil)
	start := f.openDossier("Use the format", nil, targets, nil)
	merged := f.openDossier("Document the format", []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}}, targets, nil)
	f.order(start, first, false)
	f.order(merged, first, true)
	f.restart()

	wait := f.waitOf(start)
	equal(t, "start waits", wait.WaitingOn, domain.WaitDeps)
	equal(t, "start names the item", wait.Detail.Ref, first.ID)
	worker := f.pullItem(node, domain.RunWorker, first)
	other := f.pullItem(node, domain.RunWorker, merged)
	if held := f.pullItem(node, domain.RunWorker, start); held != nil {
		t.Fatalf("the ordered item started: %+v", held)
	}

	commit := fixtureArtifact(domain.ArtifactCommit, "format documentation")
	f.succeed(node, *other, []domain.Artifact{commit}, &commit.SHA256, nil, 0)
	f.passRequiredChecks(node, f.dossier(merged.ID))
	f.approveReview(node, *f.pullItem(node, domain.RunReviewer, merged), commit.SHA256, nil)
	f.restart()
	wait = f.waitOf(merged)
	equal(t, "merge waits", wait.WaitingOn, domain.WaitDeps)
	equal(t, "merge names the item", wait.Detail.Ref, first.ID)
	if held := f.pullItem(node, domain.RunMerge, merged); held != nil {
		t.Fatalf("the ordered merge started: %+v", held)
	}

	format := fixtureArtifact(domain.ArtifactCommit, "the format")
	f.succeed(node, *worker, []domain.Artifact{format}, &format.SHA256, nil, 0)
	f.passRequiredChecks(node, f.dossier(first.ID))
	f.approveReview(node, *f.pullItem(node, domain.RunReviewer, first), format.SHA256, nil)
	firstMerge := f.pullOnlyRole(node, domain.RunMerge)
	oid := strings.Repeat("a", 40)
	f.commitMerge(node, firstMerge, first, "refs/heads/main", oid)
	f.receipt(node, *firstMerge.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded})
	equal(t, "merge order cleared on landing", f.waitOf(merged).WaitingOn == domain.WaitDeps, false)
	equal(t, "start order cleared on landing", f.waitOf(start).WaitingOn == domain.WaitDeps, false)
	equal(t, "first confirmed", f.dossier(first.ID).State, domain.DossierConfirmed)

	// This merge was ready when the order was met. Reopening must hold it again.
	first, err := f.l0.ReopenDossier(f.ctx(), owner, kernel.ReopenRequest{
		DossierID: first.ID, Reason: "format needs repair", Evidence: []string{"format.go:1"},
	})
	check(t, err)
	lateStart := f.openDossier("Use the format in another report", nil, targets, nil)
	startOrder := f.order(lateStart, first, false)
	equal(t, "start order reports release", startOrder.Released[first.ID], "already released")
	equal(t, "new start order is met", f.waitOf(lateStart).WaitingOn == domain.WaitDeps, false)
	equal(t, "existing merge order holds again", f.waitOf(merged).WaitingOn, domain.WaitDeps)
	mergeOrder := f.order(merged, first, true)
	equal(t, "new merge order holds", len(mergeOrder.Released), 0)
	f.restart()
	wait = f.waitOf(merged)
	equal(t, "merge waits again", wait.WaitingOn, domain.WaitDeps)
	equal(t, "merge names the reopened item", wait.Detail.Ref, first.ID)

	repairWorker := f.pullItem(node, domain.RunWorker, first)
	repair := fixtureArtifact(domain.ArtifactCommit, "the corrected format")
	f.succeed(node, *repairWorker, []domain.Artifact{repair}, &repair.SHA256, nil, 0)
	f.passRequiredChecks(node, f.dossier(first.ID))
	f.approveReview(node, *f.pullItem(node, domain.RunReviewer, first), repair.SHA256, nil)
	wait = f.waitOf(merged)
	equal(t, "new delivery still holds the merge", wait.WaitingOn, domain.WaitDeps)
	repairMerge := f.pullOnlyRole(node, domain.RunMerge)
	equal(t, "reopened item merges first", *repairMerge.Run.DossierID, first.ID)
	f.commitMerge(node, repairMerge, first, "refs/heads/main", strings.Repeat("b", 40))
	equal(t, "merge order clears on the new landing", f.waitOf(merged).WaitingOn == domain.WaitDeps, false)
	equal(t, "current round still awaits confirmation", f.dossier(first.ID).State, domain.DossierDelivered)
	landedOrder := f.order(merged, first, true)
	equal(t, "merge order reports the current landing", landedOrder.Released[first.ID], "current delivery already merged")
	for _, d := range []domain.Dossier{start, merged} {
		equal(t, "goal revision", f.dossier(d.ID).Intent.Rev, d.Intent.Rev)
	}
	for _, ev := range f.audit() {
		if ev.Kind == domain.EventDependencyChanged && (ev.Actor != owner || ev.Detail.ActiveCorrection || ev.Detail.HumanIntervention) {
			t.Fatalf("order event = %+v", ev)
		}
	}
	pairedEvents(t, f.db)
}

func TestLimitsHoldNewWorkersOnly(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode("node-bob", nil).ID
	f.reportProbe(node, "pool-bob", 8, true, "", nil)
	limit := func(scope domain.ID, most *int) {
		t.Helper()
		check(t, f.l0.SetRunLimit(f.ctx(), owner, scope, most, domain.Setting{Reason: "quota"}))
	}
	one := f.openDossier("Write part one", nil, []domain.RepoTarget{}, nil)
	two := f.openDossier("Write part two", nil, []domain.RepoTarget{}, nil)
	three := f.openDossier("Write part three", nil, []domain.RepoTarget{}, nil)
	for _, scope := range []domain.ID{f.kr(), m1Runtime} {
		limit(scope, new(0))
		f.restart()
		if held := f.pullItem(node, domain.RunWorker, one); held != nil {
			t.Fatalf("limit 0 on %s let a worker begin", scope)
		}
		equal(t, "wait names the limit", f.waitOf(one).Detail.Token, kernel.LimitWaitPrefix+string(scope)+":0")
		limit(scope, nil)
		wait := f.waitOf(one)
		if wait.Detail == nil || strings.HasPrefix(wait.Detail.Token, kernel.LimitWaitPrefix) || wait.Until == nil {
			t.Fatalf("removing the limit should leave only the scheduler wait: %+v", wait)
		}
	}
	limit(f.kr(), new(1))
	_, err := f.l0.SetFirst(f.ctx(), owner, three.ID, domain.Setting{})
	check(t, err)
	running := f.pullItem(node, domain.RunWorker, three)
	if running == nil || f.pullItem(node, domain.RunWorker, one) != nil {
		t.Fatal("limit 1 has to let exactly one worker run")
	}
	limit(f.kr(), new(0))
	equal(t, "running work is not touched", runByID(t, f.runs(three.ID), running.ID).EndedAt == nil, true)
	equal(t, "second item waits too", strings.HasPrefix(f.waitOf(two).Detail.Token, kernel.LimitWaitPrefix), true)
	f.advance(dispatch.LeaseTTL / 2)
	limit(f.kr(), nil)
	if f.pullItem(node, domain.RunWorker, one) == nil {
		t.Fatal("the removed limit still holds")
	}
	pairedEvents(t, f.db)
}

func TestMachineTotalAcrossRestart(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode(alice, nil).ID
	f.reportProbe(node, "pool-alice", 5, true, "", nil)
	beat := func(instance string, active, more int, drain bool) {
		t.Helper()
		_, err := f.l0.Heartbeat(f.ctx(), nodePrincipal(node), kernel.HeartbeatRequest{NodeID: node, Instance: instance, Draining: drain, Capacity: &domain.NodeCapacity{Active: active, More: more, Verifiers: 1, Reason: "memory (3 runs at once)"}})
		check(t, err)
	}
	beat("old", 0, 3, false)
	items := make([]domain.Dossier, 20)
	for i := range items {
		items[i] = f.openDossier(fmt.Sprintf("Write part %d", i), nil, []domain.RepoTarget{}, nil)
	}
	_, err := f.l0.SetFirst(f.ctx(), owner, items[19].ID, domain.Setting{})
	check(t, err)
	f.restart()
	start := func(i int) {
		t.Helper()
		if r := f.pullItem(node, domain.RunWorker, items[i]); r == nil {
			t.Fatalf("item %d did not start", i)
		}
	}
	start(19)
	start(0)
	f.restart()
	if f.pull(node).Leased {
		t.Fatal("first rounds took the place reserved for continued work")
	}
	ended := f.clock.Now()
	(&m2Fleet{fleet: f}).insertRun(domain.Run{
		DossierID: &items[1].ID, IntentRev: items[1].Intent.Rev, Role: domain.RunWorker,
		NodeID: node, PoolID: "pool-alice", Runtime: m1Runtime, LeaseEpoch: 1,
		QueuedAt: ended, LeasedAt: &ended, EndedAt: &ended, Outcome: new(domain.RunCancelled),
	})
	start(1)
	if f.pull(node).Leased {
		t.Fatal("exceeded memory")
	}
	waits := readValue(t, "waiting", f.now().Waiting)
	equal(t, "items waiting", len(waits), 17)
	for _, w := range waits {
		if w.Detail == nil || !strings.Contains(w.Detail.Token, "memory") {
			t.Fatalf("missing memory reason: %+v", w)
		}
	}
	set := func(n *int) {
		check(t, f.l0.SetRunLimit(f.ctx(), owner, "node/"+node, n, domain.Setting{}))
		beat("old", 3, 4, false)
	}
	set(new(1))
	if f.pull(node).Leased || len(readValue(t, "running", f.now().ActiveRuns)) != 3 {
		t.Fatal("lowering the total changed existing work or let more start")
	}
	w := f.waitOf(items[2])
	if w.Detail == nil || w.Detail.Ref != owner.ID || !strings.HasPrefix(w.Detail.Token, kernel.LimitWaitPrefix) {
		t.Fatalf("limit wait=%+v", w)
	}
	for _, line := range f.now().Status {
		if line.DossierID == items[2].ID && len(line.WaitsFor) != 0 {
			t.Fatal("limit setter appeared as an item dependency")
		}
	}
	set(nil)
	start(2)
	beat("old", 4, 0, true)
	if f.pull(node).Leased || f.waitOf(items[3]).Detail.Token != "no machine online" {
		t.Fatal("draining machine is still available")
	}
	beat("new", 0, 7, false)
	beat("old", 4, 0, true)
	f.restart()
	start(3)
	if f.pull(node).Leased {
		t.Fatal("exceeded pool quota")
	}
	if w := f.waitOf(items[4]); w.WaitingOn != domain.WaitQuota || w.Detail == nil || !strings.Contains(w.Detail.Token, "pool-alice") {
		t.Fatalf("quota wait=%+v", w)
	}
}
