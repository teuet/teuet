package nodeagent

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// TestLocalLandingIsReadBack: when L0 does not know the commit of a merge into a local branch, the
// node of the run reads the mark the merge left, and the next merge run closes the item.
func TestLocalLandingIsReadBack(t *testing.T) {
	lost := func(t *testing.T) (*externalDrill, domain.Dossier) {
		x := newExternalDrill(t, "fake")
		x.bind("")
		d := x.create("Land on the local branch")
		x.deliver(x.commit(x.main(), "a.txt=1"))
		client := x.node.client.(*kernelForwardingClient)
		client.recordErr = errors.New("node died")
		lease := x.pull(domain.RunMerge)
		x.node.executeRun(x.ctx, *lease.Run, lease)
		client.recordErr = nil
		x.clock.at = x.clock.at.Add(dispatch.LeaseTTL + time.Second)
		x.ok(x.node.sendHeartbeat(x.ctx))
		x.ok(x.l0.Sweep(x.ctx))
		x.expect(d, domain.DossierDelivered, domain.WaitHuman, domain.SideEffectOutcomeUnknown)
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
