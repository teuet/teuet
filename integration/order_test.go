package integration

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil"
)

// restart closes the ledger and starts another L0 on the same file.
func (f *fleet) restart() {
	f.t.Helper()
	check(f.t, f.db.Close())
	f.db = openTestLedger(f.t, f.path)
	gm := genome.New(f.ids)
	f.configure(kernel.Config{Dispatch: dispatch.NewWithGenome(f.ids, gm), Genome: gm})
	f.sweep()
}

// pullItem leases one run of role for d, or none when d has to wait.
func (f *fleet) pullItem(node domain.ID, role domain.RunRole, d domain.Dossier) *domain.Run {
	f.t.Helper()
	res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node), kernel.PullLeaseRequest{NodeID: node, OnlyRoles: []domain.RunRole{role}})
	check(f.t, err)
	if !res.Leased {
		return nil
	}
	equal(f.t, "leased item", *res.Run.DossierID, d.ID)
	f.nonces[res.Run.ID] = res.LeaseNonce
	return res.Run
}

func (f *fleet) order(d, after domain.Dossier, atMerge bool) {
	f.t.Helper()
	_, err := f.l0.SetDependencies(f.ctx(), owner, d.ID, f.dossier(d.ID).Rev,
		domain.Order{After: []domain.ID{after.ID}, AtMerge: atMerge, Setting: domain.Setting{Reason: "shared files"}})
	check(f.t, err)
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
	first := f.openDossier("Agree on the format", nil, []domain.RepoTarget{}, nil)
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
	f.approveReview(node, *f.pullItem(node, domain.RunReviewer, merged), commit.SHA256, nil)
	f.passRequiredChecks(node, f.dossier(merged.ID))
	f.restart()
	wait = f.waitOf(merged)
	equal(t, "merge waits", wait.WaitingOn, domain.WaitDeps)
	equal(t, "merge names the item", wait.Detail.Ref, first.ID)
	if held := f.pullItem(node, domain.RunMerge, merged); held != nil {
		t.Fatalf("the ordered merge started: %+v", held)
	}

	artifacts, files := testutil.Bundle(t, "the format")
	f.receipt(node, *worker, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: artifacts, BundleFiles: files, DeliverySHA256: &artifacts[0].SHA256})
	f.approveReview(node, *f.pullItem(node, domain.RunReviewer, first), artifacts[0].SHA256, nil)
	_, err := f.l0.RecordVerdict(f.ctx(), owner, approval(f.dossier(first.ID), "accept-format"))
	check(t, err)
	equal(t, "first landed", f.dossier(first.ID).State, domain.DossierConfirmed)
	f.sweep()
	if f.pullItem(node, domain.RunMerge, merged) == nil || f.pullItem(node, domain.RunWorker, start) == nil {
		t.Fatal("an item still waits after the first one landed")
	}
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
		equal(t, "nothing waits without a limit", f.waitOf(one).Detail == nil, true)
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
