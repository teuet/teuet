package nodeagent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

func (x *externalDrill) deliverForLanding(checks ...domain.Check) (domain.Dossier, string, string) {
	x.t.Helper()
	x.node.verifier = plugin.NewCommandVerifier(x.node.cfg.CASRoot)
	x.node.worktrees = NewGitWorktreeManager(x.t.TempDir())
	d := x.create("Check the commit", checks...)
	base := x.main()
	commit := x.commit(base, "change.txt=1")
	art, err := plugin.PutCommit(x.node.cfg.CASRoot, commit)
	x.ok(err)
	x.finish(x.pull(domain.RunWorker).Run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256,
		DeliveryBases: map[domain.ID]string{x.repo.ID: base},
	})
	return d, base, commit
}

func TestCheckBeforeLanding(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		rebase        bool
		result        domain.VerificationResult
	}{
		{"refused", "echo rejected-subject >&2; exit 1", false, domain.VerificationFail},
		{"unavailable", "exit 127", false, domain.VerificationInconclusive},
		{"pass", "test -f change.txt", false, domain.VerificationPass},
		{"rebased", "test -f other.txt", true, domain.VerificationPass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newExternalDrill(t, "")
			guard := domain.Check{ID: "subject", Kind: domain.CheckProbe, Required: true, Spec: tc.command, BeforeLanding: true}
			ordinary := domain.Check{ID: "ordinary", Kind: domain.CheckProbe, Required: true, Spec: "exit 1"}
			d, base, commit := x.deliverForLanding(guard, ordinary)
			if tc.rebase {
				base = x.commit(base, "other.txt=1")
				testGit(t, x.root, "merge", "--ff-only", base)
			}
			_, receipt := x.merge()
			if tc.result != domain.VerificationPass {
				x.equal("branch", x.main(), base)
			}
			x.equal("checks", len(receipt.Probes), 1)
			p := receipt.Probes[0]
			x.equal("check", p.CheckID, guard.ID)
			x.equal("result", p.Result, tc.result)
			switch tc.result {
			case domain.VerificationFail:
				x.equal("state", x.dossier(d).State, domain.DossierRunning)
				x.equal("publication", x.effect(d).State, domain.SideEffectFenceRejected)
				if brief := x.pull(domain.RunWorker).Brief; !strings.Contains(brief, "rejected-subject") {
					t.Fatal("worker did not receive check output")
				}
			case domain.VerificationInconclusive:
				x.equal("state", x.dossier(d).State, domain.DossierDelivered)
				x.idle(domain.RunMerge)
				view, err := x.l0.DossierView(x.ctx, d.ID)
				x.ok(err)
				if view.Wait == nil || view.Wait.Until == nil {
					t.Fatalf("missing retry wait: %+v", view.Wait)
				}
			case domain.VerificationPass:
				x.equal("landed", x.main(), p.TestedCommit)
				x.equal("rebased", x.main() != commit, tc.rebase)
				lease := x.pull(domain.RunVerifier)
				payload, err := decodeVerifyBrief(lease.Brief)
				x.ok(err)
				x.equal("remaining checks", len(payload.Checks), 1)
				x.equal("ordinary check", payload.Checks[0].ID, ordinary.ID)
				ordinaryReceipt := x.node.executeRun(x.ctx, *lease.Run, lease)
				if len(ordinaryReceipt.Probes) != 1 {
					t.Fatalf("ordinary verifier: %s", ordinaryReceipt.ErrorMessage)
				}
				x.equal("ordinary result", ordinaryReceipt.Probes[0].Result, domain.VerificationFail)
				x.finish(lease.Run, ordinaryReceipt)
				x.equal("branch after ordinary failure", x.main(), p.TestedCommit)
			}
		})
	}
}

func (x *externalDrill) loseLandingReceipt(d domain.Dossier) {
	x.t.Helper()
	client := x.node.client.(*kernelForwardingClient)
	client.recordErr = errors.New("node died")
	lease := x.pull(domain.RunMerge)
	x.node.executeRun(x.ctx, *lease.Run, lease)
	client.recordErr = nil
	x.clock.at = x.clock.at.Add(dispatch.LeaseTTL + time.Second)
	x.ok(x.node.sendHeartbeat(x.ctx))
	x.ok(x.l0.Sweep(x.ctx))
	x.expect(d, domain.DossierDelivered, domain.WaitHuman, domain.SideEffectOutcomeUnknown)
}

func TestLostLandingCheckReceipt(t *testing.T) {
	x := newExternalDrill(t, "")
	guard := domain.Check{ID: "subject", Kind: domain.CheckProbe, Required: true, Spec: "test -f other.txt", BeforeLanding: true}
	d, base, commit := x.deliverForLanding(guard)
	x.reviewed(commit)
	x.approve(d)
	testGit(t, x.root, "merge", "--ff-only", x.commit(base, "other.txt=1"))
	x.loseLandingReceipt(d)
	landed := x.main()
	x.equal("rebased", landed != commit, true)
	testGit(t, x.root, "show", landed+":change.txt")
	x.pass(x.node, time.Second)
	_, recovered := x.merge()
	x.equal("recovered checks", len(recovered.Probes), 0)
	x.equal("waiting for evidence", x.dossier(d).State, domain.DossierDelivered)
	testGit(t, x.root, "merge", "--ff-only", x.commit(landed, "later.txt=1"))
	lease := x.pull(domain.RunVerifier)
	receipt := x.node.executeRun(x.ctx, *lease.Run, lease)
	x.equal("checks", len(receipt.Probes), 1)
	x.equal("check", receipt.Probes[0].CheckID, guard.ID)
	x.equal("tested commit", receipt.Probes[0].TestedCommit, landed)
	x.equal("result", receipt.Probes[0].Result, domain.VerificationPass)
	x.finish(lease.Run, receipt)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
}

// TestLocalLandingIsReadBack: when L0 does not know the commit of a merge into a local branch, the
// node of the run reads the mark the merge left, and the next merge run closes the item.
func TestLocalLandingIsReadBack(t *testing.T) {
	lost := func(t *testing.T) (*externalDrill, domain.Dossier) {
		x := newExternalDrill(t, "fake")
		x.bind("")
		d := x.create("Land on the local branch")
		x.deliver(x.commit(x.main(), "a.txt=1"))
		x.loseLandingReceipt(d)
		return x, d
	}
	closed := func(x *externalDrill, d domain.Dossier) {
		x.t.Helper()
		x.merge() // the lost run never succeeded; its successor finds the operation committed
		x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
		x.equal("landed commit", x.effect(d).ResultRef, x.main())
		x.equal("open questions", len(x.asks(d, "")), 0)
		x.idle(domain.RunMerge)
	}

	t.Run("nobody has to answer", func(t *testing.T) {
		x, d := lost(t)
		x.pass(x.node, time.Second)
		closed(x, d)
	})
	t.Run("a person said it landed", func(t *testing.T) {
		x, d := lost(t)
		// An earlier version kept no commit for a lost merge.
		x.ok(x.db.Update(x.ctx, func(tx store.Tx) error {
			se, err := tx.SideEffect(x.ctx, x.effect(d).OpID)
			if err != nil {
				return err
			}
			se.ResultRef = ""
			return tx.UpdateSideEffect(x.ctx, se.State, se, domain.AuditRow{EventID: "blank", Kind: domain.EventSideEffectOutcomeUnknown,
				EntityKind: domain.EntitySideEffect, EntityID: domain.ID(se.OpID), DossierID: &d.ID, Actor: x.owner, At: x.clock.at})
		}))
		option := "resolved_committed"
		_, err := x.l0.AnswerAsk(x.ctx, x.owner, kernel.AskAnswer{AskID: x.asks(d, "outcome_unknown:")[0].ID, Option: option})
		x.ok(err)
		x.equal("commit named by the answer", x.effect(d).ResultRef, "")
		x.pass(x.node, time.Second)
		closed(x, d)
	})
	t.Run("without a mark the question stays", func(t *testing.T) {
		x, d := lost(t)
		testGit(t, x.root, "-c", "core.hooksPath=/dev/null", "update-ref", "-d", merge.OperationRef(x.effect(d).OpID))
		x.pass(x.node, time.Second)
		x.expect(d, domain.DossierDelivered, domain.WaitHuman, domain.SideEffectOutcomeUnknown)
	})
}

// TestLandingReportsBranchCount: with each landing the node tells L0 how many commits the branch
// holds and how many the landing put there, so that L0 can count what arrived outside an item
// without a checkout.
func TestLandingReportsBranchCount(t *testing.T) {
	x := newExternalDrill(t, "fake")
	x.bind("")
	land := func(goal, file string) domain.LandingCount {
		t.Helper()
		d := x.create(goal)
		x.deliver(x.commit(x.main(), file))
		_, receipt := x.merge()
		x.equal("merge "+receipt.ErrorMessage, receipt.Outcome, domain.RunSucceeded)
		rows, err := x.l0.Audit(x.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSideEffectCommitted}, EntityIDs: []domain.ID{domain.ID(x.effect(d).OpID)}})
		x.ok(err)
		var count domain.LandingCount
		for _, row := range rows {
			for _, change := range row.Detail.Changes {
				if change.Field == domain.LandingCountField {
					x.ok(json.Unmarshal(change.After, &count))
				}
			}
		}
		return count
	}
	first := land("First", "a.txt=1")
	byHand := x.commit(x.main(), "hand-1.txt=1", "hand-2.txt=1")
	testGit(t, x.root, "update-ref", "refs/heads/main", byHand)
	second := land("Second", "b.txt=1")
	x.equal("repository", second.RepoID, x.repo.ID)
	x.equal("branch", second.Branch, "refs/heads/main")
	x.equal("commits of the first landing", first.Added, 1)
	x.equal("commits outside an item", second.Height-first.Height-second.Added, 2)
}
