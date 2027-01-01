package kernel

import (
	"slices"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// holdOperation keeps the worker of an operation out of the queue while a person has to decide:
// whether the operation is allowed, or whether an earlier run already did it (SPEC §4.10).
func (c command) holdOperation(d domain.Dossier) (bool, error) {
	c.actor = l0 // a person who steers the item has not authorized its operation
	ready, err := c.readyForDelivery(d)
	if err != nil || !ready {
		return false, err // the queue refuses the run and names the wait
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return false, err
	}
	for _, se := range effects {
		if se.Irreversible && se.State == domain.SideEffectRequested {
			if se, err = c.reconcileIrreversibleGrant(se); err != nil {
				return false, err
			}
			if se.State == domain.SideEffectOutcomeUnknown {
				return true, nil // the question is open now
			}
		}
		if se.State == domain.SideEffectOutcomeUnknown {
			if d.BlockingAsk(domain.RunWorker, asks) != nil {
				return true, nil
			}
			return true, c.openOutcomeAsk(d, se)
		}
	}
	opID, place := d.OperationID(), d.Operation()
	done, err := dispatch.OperationDone(c.ctx, c.tx, d)
	if err != nil || done || approvedSideEffect(asks, d.Owner, opID) {
		return false, err
	}
	decision, err := c.policyDisposition(d, CheckSideEffectRequest{OpID: opID, Action: domain.ActionDeploy, Target: place})
	if err != nil {
		return false, err
	}
	reauth, err := c.needsReauthOnNewRev(d)
	if err != nil {
		return false, err
	}
	if decision.Disposition.Kind != domain.DispositionHold && !reauth {
		return false, nil
	}
	ev := c.event(domain.EventSideEffectFenceRejected, domain.EntitySideEffect, domain.ID(opID), &d.ID)
	ev.Detail.ReasonCode, ev.Detail.Decision = authorizationRequired, &decision
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return false, err
	}
	question := authorizationQuestion(d, domain.ActionDeploy, place, decision.Disposition.HeldPredicate, &decision)
	return true, c.openAuthorizationAsk(d, opID, question)
}

// releaseOperationHold withdraws the question about d's operation once the defect that held it no
// longer does (defectHoldCleared). The hold stands in the event that opened the question.
func (c command) releaseOperationHold(d domain.Dossier) (bool, error) {
	if d.Operation() == "" {
		return false, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventSideEffectFenceRejected}})
	if err != nil {
		return false, err
	}
	for _, row := range slices.Backward(rows) {
		if row.EntityID != domain.ID(d.OperationID()) || row.Detail.Decision == nil {
			continue
		}
		se := domain.SideEffect{OpID: d.OperationID(), DossierID: d.ID, IntentRev: d.Intent.Rev, Action: domain.ActionDeploy,
			Target: d.Operation(), HeldPredicate: row.Detail.Decision.Disposition.HeldPredicate, UpdatedAt: row.At}
		clear, err := c.defectHoldCleared(d, se)
		if err != nil || !clear {
			return false, err
		}
		return true, c.withdrawEffectAsks(se, domain.AboutAuthorization)
	}
	return false, nil
}

// settleOperation records what the receipt of a worker says about the operation it was permitted.
// Only a delivered bundle proves the operation; after any other end it may have happened (unknown).
func (c command) settleOperation(d domain.Dossier, run domain.Run, req RunReceipt) (unknown bool, err error) {
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return false, err
	}
	delivered := req.Outcome == domain.RunSucceeded && req.DeliverySHA256 != nil
	i := slices.IndexFunc(effects, func(se domain.SideEffect) bool {
		return se.OpID == d.OperationID() && se.State == domain.SideEffectRequested && sameSideEffectLease(se, run)
	})
	if i < 0 {
		done, err := dispatch.OperationDone(c.ctx, c.tx, d)
		if err == nil && delivered && !done {
			err = invalid("the run took no permission for its operation on " + d.Operation())
		}
		return false, err
	}
	state, ref, reason := domain.SideEffectOutcomeUnknown, "", "run_"+string(req.Outcome)
	if delivered {
		state, ref, reason = domain.SideEffectCommitted, string(*req.DeliverySHA256), "evidence_delivered"
	}
	_, err = c.saveSideEffectOutcome(effects[i], state, ref, reason, nil)
	return !delivered, err
}

// operationStatus names the state of the item's operation for its view, or is nil without one.
func operationStatus(d domain.Dossier, effects []domain.SideEffect, asks []domain.Ask) *domain.OperationStatus {
	if d.Operation() == "" {
		return nil
	}
	status := &domain.OperationStatus{Place: d.Operation(), State: "not_started"}
	if slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		return isSideEffectAuthorizationAsk(ask, d.Owner, d.OperationID()) && ask.State != domain.AskAnswered && ask.State != domain.AskWithdrawn
	}) {
		status.State = authorizationRequired
	}
	for _, se := range effects {
		if se.State == domain.SideEffectOutcomeUnknown { // of any goal: it holds the item
			status.State = string(se.State)
			break
		}
		if se.OpID == d.OperationID() && se.State != domain.SideEffectFenceRejected {
			status.State = string(se.State)
		}
	}
	return status
}
