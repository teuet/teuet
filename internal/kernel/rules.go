package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

// ruleEvent is one event with a rule in domain.WakeRules. It counts once per subject, the run,
// delivery or item it is about.
type ruleEvent struct {
	cause   domain.WakeCause
	subject domain.ID
	detail  string // what a coordinator needs to know
}

// What a rule did, recorded after the cause in the reason of rule.applied.
const (
	ruleChecks    = "checks_queued"
	ruleResumed   = "resumed"
	ruleRestarted = "restarted"
	ruleRequeued  = "requeued"
	ruleReplayed  = "replayed"
	ruleWokeL2    = "woke_l2"
	ruleEscalated = "escalated"
)

// applyRule handles ev in the transaction of the event (SPEC §4.2): act as often per goal
// revision as domain.WakeRules allows, and then wake L2; at once without act, when L0 did its part.
func (c command) applyRule(d domain.Dossier, ev ruleEvent, act func() (domain.Dossier, string, error)) (domain.Dossier, error) {
	if domain.TerminalState(d.State) || d.State == domain.DossierParked {
		return d, nil
	}
	handled, err := c.handledSubjects(d.ID, ev.cause)
	if err != nil || handled[ev.subject] != "" {
		return d, err
	}
	if act == nil || ev.cause.Final(len(handled)+1) {
		return c.wakeForRule(d, ev)
	}
	d, did, err := act()
	if err != nil {
		return d, err
	}
	return d, c.recordRule(d.ID, ev, did)
}

// handledSubjects returns what was last done about each subject of cause since the last goal change.
func (c command) handledSubjects(id domain.ID, cause domain.WakeCause) (map[domain.ID]string, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{domain.EventRuleApplied, domain.EventIntentRevised, domain.EventDossierReopened}})
	handled := make(map[domain.ID]string)
	for _, row := range rows {
		if row.Kind == domain.EventIntentRevised || row.Kind == domain.EventDossierReopened {
			clear(handled)
		} else if did, ok := strings.CutPrefix(row.Detail.ReasonCode, string(cause)+":"); ok {
			handled[row.Detail.RelatedIDs[0]] = did
		}
	}
	return handled, err
}

func (c command) recordRule(id domain.ID, ev ruleEvent, did string) error {
	return c.tx.AppendEvent(c.ctx, c.ruleRow(domain.EntityDossier, id, id, ev, did))
}

func (c command) ruleRow(kind domain.EntityKind, entity, dossier domain.ID, ev ruleEvent, did string) domain.AuditRow {
	c.actor = l0
	row := c.event(domain.EventRuleApplied, kind, entity, &dossier)
	row.Detail.ReasonCode, row.Detail.RelatedIDs = string(ev.cause)+":"+did, []domain.ID{ev.subject}
	if ev.detail != "" {
		raw, _ := json.Marshal(ev.detail)
		row.Detail.Changes = []domain.FieldChange{{Field: "detail", After: raw}}
	}
	return row
}

func (c command) wakeForRule(d domain.Dossier, ev ruleEvent) (domain.Dossier, error) {
	if err := c.noteWakeTrigger(d, ev.cause, ev.detail); err != nil {
		return d, err
	}
	d, err := c.tx.Dossier(c.ctx, d.ID)
	if err != nil {
		return d, err
	}
	did := ruleWokeL2
	if d.WaitingOn != domain.WaitL2 {
		did = ruleEscalated
	}
	return d, c.recordRule(d.ID, ev, did)
}

// stoppedCommit returns the commit a stopped worker reported, if the item can take it.
func (c command) stoppedCommit(d domain.Dossier, evidence receiptEvidence) (domain.Hash, error) {
	ready, err := c.readyForDelivery(d)
	if err != nil || !ready || len(d.RepoTargets) != 1 {
		return "", err
	}
	for _, hash := range evidence.hashes {
		if evidence.artifacts[hash].Type == domain.ArtifactCommit {
			return hash, nil
		}
	}
	return "", nil
}

// stopEvent describes a worker run that ended without a delivery receipt, by its last message.
func (c command) stopEvent(run domain.Run) (ruleEvent, error) {
	row, err := c.receiptCompletion(run)
	message := "the runtime gave no message"
	for _, change := range row.Detail.Changes {
		if change.Field == domain.ReceiptErrorMessageField {
			err = json.Unmarshal(change.After, &message)
		}
	}
	return ruleEvent{domain.WakeWorkerStopped, run.ID, "The worker stopped without a delivery. Its last message: " + message}, err
}

// workerStopped checks the commit a worker left behind, or resumes its session.
func (c command) workerStopped(d domain.Dossier, run domain.Run, commit domain.Hash) (domain.Dossier, error) {
	ev, err := c.stopEvent(run)
	if err != nil {
		return d, err
	}
	return c.applyRule(d, ev, func() (domain.Dossier, string, error) {
		if commit == "" {
			d, err := c.continueStopped(d, run, true)
			return d, ruleResumed, err
		}
		d, err := c.deliver(d, commit, "run_receipt", nil, run.ID)
		if err == nil {
			d, err = c.reconcileDelivery(d, nil)
		}
		return d, ruleChecks, err
	})
}

// continueStopped queues the worker run after stopped. here is false when the node with its
// session and commit is gone: then the run starts again with the last message in its brief.
func (c command) continueStopped(d domain.Dossier, stopped domain.Run, here bool) (domain.Dossier, error) {
	ev, err := c.stopEvent(stopped)
	if err != nil {
		return d, err
	}
	pools, err := c.currentPools()
	if err != nil {
		return d, err
	}
	design, err := dispatch.DesignState(c.ctx, c.tx, d)
	if err != nil {
		return d, err
	}
	cause := domain.RunCauseInterrupted
	if here && d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		// The brief of the run says what failed.
		failed, err := coord.FailedChecks(c.ctx, c.tx, d)
		if err != nil {
			return d, err
		}
		if failed != "" {
			cause = domain.RunCauseFailedCheck
		}
	}
	req := dispatch.EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Cause: cause, Provenance: domain.RunFromScheduled, Pools: pools}
	if !design.AwaitingDesign() {
		// A design-only run starts again with the full design brief (SPEC §8.7).
		req.BriefOverride = ev.detail + "\nContinue where that run stopped and commit the result."
	}
	if _, err := c.enqueueRun(&d, req); err != nil {
		return d, err
	}
	return c.tx.Dossier(c.ctx, d.ID)
}

// leaveTrial sends a stopped worker's commit back to work: its checks failed, or no node can run
// them. The latter also wakes L2.
func (c command) leaveTrial(d domain.Dossier, stopped domain.Run, failed bool) (domain.Dossier, error) {
	if err := c.revokeRuns(d.ID, string(domain.WakeWorkerStopped)); err != nil {
		return d, err
	}
	ev, err := c.stopEvent(stopped)
	if err != nil {
		return d, err
	}
	if d.State == domain.DossierDelivered {
		if d, err = c.setState(d, domain.DossierRunning, string(domain.WakeWorkerStopped)); err != nil {
			return d, err
		}
	}
	if !failed {
		if err := c.recordRule(d.ID, ev, ruleRestarted); err != nil {
			return d, err
		}
	}
	if d, err = c.continueStopped(d, stopped, failed); err != nil {
		return d, err
	}
	if failed {
		if err := c.observeAcceptance(d, false); err != nil {
			return d, err
		}
		return d, c.recordRule(d.ID, ev, ruleResumed)
	}
	ev.detail += "\nIts commit is on a node that cannot check or continue it. A new run has started without the commit."
	return c.wakeForRule(d, ev)
}

// sweepStoppedCommits ends the wait for a node that is gone or no longer eligible while it alone
// has the commit a queued run needs (SPEC §4.5).
func (c command) sweepStoppedCommits() error {
	runs, err := c.tx.ActiveRuns(c.ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.LeaseEpoch != 0 || run.DossierID == nil {
			continue
		}
		d, err := c.tx.Dossier(c.ctx, *run.DossierID)
		if err != nil {
			return err
		}
		stopped, err := dispatch.PinnedTo(c.ctx, c.tx, d, run)
		if err != nil {
			return err
		}
		if stopped == nil {
			continue
		}
		able, err := c.nodeCanRun(stopped.NodeID, d, run)
		if err != nil {
			return err
		}
		if !able {
			if _, err := c.leaveTrial(d, *stopped, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c command) nodeCanRun(id domain.ID, d domain.Dossier, run domain.Run) (bool, error) {
	retired, err := c.retiredNodes()
	if err != nil || retired[id] != nil {
		return false, err
	}
	node, err := c.tx.Node(c.ctx, id)
	if err != nil {
		return false, err
	}
	pools, err := c.currentPools()
	if err != nil {
		return false, err
	}
	return dispatch.NodeCanRun(c.ctx, c.tx, node, d, run, pools, c.at)
}

// enqueueWorker queues the next worker run of d. After a stop whose continuation found no node
// at the time, that continuation is still owed: never an empty start (SPEC §4.5).
func (c command) enqueueWorker(d domain.Dossier, pools []domain.PoolSnapshot) error {
	handled, err := c.handledSubjects(d.ID, domain.WakeWorkerStopped)
	if err != nil {
		return err
	}
	if len(handled) > 0 {
		runs, err := c.tx.Runs(c.ctx, &d.ID)
		if err != nil {
			return err
		}
		runs = slices.DeleteFunc(runs, func(run domain.Run) bool { return run.Role != domain.RunWorker || run.Kind == domain.KindShadow })
		slices.SortStableFunc(runs, func(a, b domain.Run) int { return a.QueuedAt.Compare(b.QueuedAt) })
		if last := lastRun(runs); last != nil && handled[last.ID] == ruleResumed {
			_, err := c.continueStopped(d, *last, true)
			return err
		}
	}
	_, err = c.tryEnqueue(d, domain.RunWorker, nil, domain.RunFromScheduled, pools)
	return err
}

// recordProcesses keeps the answer of each lease heartbeat to the question of a silent run.
func (s *service) recordProcesses(node domain.ID, leases []domain.LeaseHeartbeat) {
	gone := make(map[domain.ID]bool, len(leases))
	for _, lease := range leases {
		gone[lease.RunID] = lease.ProcessGone
	}
	s.processGoneMu.Lock()
	defer s.processGoneMu.Unlock()
	s.processGone[node] = gone
}

// sweepSilentRuns runs before the run_silent detector. A run whose node says that the process is
// gone loses its lease, so the expiry that follows requeues it; a process that lives wakes L2.
func (c command) sweepSilentRuns(pools []domain.PoolSnapshot) error {
	runs, err := c.tx.ActiveRuns(c.ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.Kind != domain.KindItem || !audit.Silent(run, pools, c.at) {
			continue
		}
		c.s.processGoneMu.Lock()
		gone, answered := c.s.processGone[run.NodeID][run.ID]
		c.s.processGoneMu.Unlock()
		if !answered {
			continue // the next heartbeat answers
		}
		ev := ruleEvent{domain.WakeRunSilent, run.ID, fmt.Sprintf("Worker run %s shows no activity, but its process lives.", run.ID)}
		if gone {
			ev.detail = "The process is gone."
			run.LeaseExpiresAt = &c.at
			if err := c.tx.UpdateRun(c.ctx, run.LeaseEpoch, run, c.ruleRow(domain.EntityRun, run.ID, *run.DossierID, ev, ruleRequeued)); err != nil {
				return err
			}
			continue
		}
		d, err := c.tx.Dossier(c.ctx, *run.DossierID)
		if err != nil {
			return err
		}
		if _, err := c.applyRule(d, ev, nil); err != nil {
			return err
		}
	}
	return nil
}

// wakeForRegressions wakes L2 once per delivery for a check that failed again after the merge. The
// question for the owner waits until L2 leaves it open (SPEC §4.5).
func (c command) wakeForRegressions(d domain.Dossier, regressions []postMergeRegression) (domain.Dossier, error) {
	if runs, err := c.tx.Runs(c.ctx, &d.ID); err != nil || probesRunning(runs, d) {
		return d, err // the check is being repeated: its result decides
	}
	notified := false
	if d.WaitingOn != domain.WaitL2 {
		checks := make([]string, len(regressions))
		for i, reg := range regressions {
			checks[i] = string(reg.CheckID)
		}
		handled, err := c.handledSubjects(d.ID, domain.WakePostMergeFailure)
		if err != nil {
			return d, err
		}
		subject := domain.ID(d.Delivery.ArtifactSHA256)
		wasHandled := handled[subject] != ""
		if d, err = c.applyRule(d, ruleEvent{domain.WakePostMergeFailure, subject,
			"Failed twice on the merged delivery: required check " + strings.Join(checks, ", ")}, nil); err != nil {
			return d, err
		}
		notified = !wasHandled
	}
	if d.WaitingOn != domain.WaitL2 {
		var opened bool
		var err error
		if d, opened, err = c.notePostMergeRegressions(d, regressions); err != nil {
			return d, err
		}
		notified = notified || opened
	}
	if notified {
		if err := c.noteUpstream(d, d.Delivery, string(domain.WakePostMergeFailure)); err != nil {
			return d, err
		}
		if err := c.reconcileDependents(d.ID); err != nil {
			return d, err
		}
	}
	return d, nil
}

// askRegressions opens the question about a check that fails after the merge, in place of a hold,
// once L2 did not settle it. It reports whether there was one to ask.
func (c command) askRegressions(d domain.Dossier) (domain.Dossier, bool, error) {
	if (d.State != domain.DossierDelivered && d.State != domain.DossierParked) || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return d, false, nil
	}
	acc, err := c.acceptance(d)
	if err != nil || len(acc.regressions) == 0 {
		return d, false, err
	}
	if d, err = c.setWaiting(d, domain.WaitNone, string(domain.WakePostMergeFailure)); err != nil {
		return d, false, err
	}
	d, _, err = c.notePostMergeRegressions(d, acc.regressions)
	return d, true, err
}

// upstreamChange names what a direct dependent must know about a changed item, or "".
func upstreamChange(before, after domain.Dossier, reason string) string {
	switch {
	case before.State == domain.DossierConfirmed && after.State == domain.DossierRunning:
		return "reopened"
	case before.Intent.Rev != after.Intent.Rev:
		return "new_goal"
	case before.DueOn != after.DueOn:
		return "new_date"
	case before.State != after.State && after.State == domain.DossierCancelled:
		return "cancelled"
	case before.State != after.State && after.State == domain.DossierParked,
		before.WaitingOn != after.WaitingOn && after.WaitingOn == domain.WaitL3:
		return "held"
	case before.State == domain.DossierDelivered && after.State == domain.DossierRunning && reason != string(domain.WakeWorkerStopped):
		return "rework"
	case after.State == domain.DossierDelivered && before.Delivery != nil && after.Delivery != nil &&
		before.Delivery.ArtifactSHA256 != after.Delivery.ArtifactSHA256:
		return "delivery_replaced"
	}
	return ""
}

// upstreamCanMatter reports whether change on up can affect dep, based on recorded facts
// (SPEC §4.2). A held upstream wakes as before (also when dep has not started); other changes
// skip unstarted dependents because their brief reads the present state when they start.
func (c command) upstreamCanMatter(up domain.Dossier, prevDelivery *domain.Delivery, dep domain.Dossier, change string) (bool, error) {
	if change == "held" {
		return true, nil
	}
	lastBriefAt, started, err := c.dependentStarted(dep)
	if err != nil || !started {
		return false, err
	}
	switch change {
	case "new_goal", "new_decision", "cancelled", "reopened":
		return true, nil
	case "rework", "delivery_replaced", string(domain.WakePostMergeFailure):
		return c.dependentBuiltOn(up, prevDelivery, lastBriefAt)
	default:
		return false, nil
	}
}

// dependentStarted reports whether dep has started or been given a brief, and the latest time
// it received one.
func (c command) dependentStarted(dep domain.Dossier) (time.Time, bool, error) {
	runs, err := c.tx.Runs(c.ctx, &dep.ID)
	if err != nil {
		return time.Time{}, false, err
	}
	var last time.Time
	started := false
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.Kind == domain.KindShadow || (run.LeasedAt == nil && run.LeaseEpoch == 0) {
			continue
		}
		started = true
		at := run.QueuedAt
		if run.LeasedAt != nil {
			at = *run.LeasedAt
		}
		if at.After(last) {
			last = at
		}
	}
	if dep.Delivery != nil {
		started = true
		if dep.Delivery.DeliveredAt.After(last) {
			last = dep.Delivery.DeliveredAt
		}
	}
	if dep.State == domain.DossierRunning || dep.State == domain.DossierDelivered || dep.State == domain.DossierConfirmed || len(dep.Attempts) > 0 {
		started = true
		if last.IsZero() {
			if !dep.LastEventAt.IsZero() {
				last = dep.LastEventAt
			} else {
				last = c.at
			}
		}
	}
	return last, started, nil
}

// dependentBuiltOn reports whether a delivery of up had already landed (or, for a bundled item,
// been delivered) by lastBriefAt so dep could have built on it or have its commit in its base.
func (c command) dependentBuiltOn(up domain.Dossier, prevDelivery *domain.Delivery, lastBriefAt time.Time) (bool, error) {
	if up.Bundled() {
		del := prevDelivery
		if del == nil {
			del = up.Delivery
		}
		return del != nil && !del.DeliveredAt.After(lastBriefAt), nil
	}
	effects, err := c.tx.SideEffects(c.ctx, &up.ID)
	if err != nil {
		return false, err
	}
	for _, se := range effects {
		if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted && !se.UpdatedAt.After(lastBriefAt) {
			return true, nil
		}
	}
	return up.ConfirmedAt != nil && !up.ConfirmedAt.After(lastBriefAt), nil
}

type upstreamAlertItem struct {
	dossier domain.Dossier
	details []string
}

// noteUpstream records a change of d on every direct dependent. Reopening notifies closed
// dependents too (once each); other changes notify active dependents only. Only changes that can
// matter to a dependent wake L2 or alert its owner; the rest stay in the dependent's activity.
func (c command) noteUpstream(d domain.Dossier, prevDelivery *domain.Delivery, change string) error {
	var dossiers []domain.Dossier
	var err error
	if change == "reopened" {
		dossiers, err = c.tx.Dossiers(c.ctx)
	} else {
		dossiers, err = c.tx.ActiveDossiers(c.ctx)
	}
	if err != nil {
		return err
	}
	changeDetail := change
	if change == "new_date" {
		due := d.DueOn
		if due == "" && d.KRID != "" {
			if kr, err := c.tx.KeyResult(c.ctx, d.KRID); err == nil {
				due = kr.DueOn
			}
		}
		if due == "" {
			changeDetail = "new_date (cleared)"
		} else {
			changeDetail = "new_date (" + due + ")"
		}
	}
	if c.actor.Kind == domain.PrincipalL3 {
		changeDetail += bySupervisorOf(c.actor.ID)
	}
	detail := fmt.Sprintf("%s (%s): %s", d.DisplayTitle(), d.ID, changeDetail)
	var switches map[domain.ID]domain.AuditRow
	var configured *bool
	if switches, err = c.l2Switches(); err != nil {
		return err
	}
	byOwner := make(map[domain.ID][]upstreamAlertItem)
	for _, dependent := range dossiers {
		if !slices.Contains(dependent.DependsOn, d.ID) || dependent.State == domain.DossierCancelled || dependent.FoldedInto != nil {
			continue
		}
		if err := c.recordRule(dependent.ID, ruleEvent{cause: domain.WakeUpstreamChanged, subject: d.ID, detail: detail}, change); err != nil {
			return err
		}
		if dependent.State == domain.DossierConfirmed {
			if change == "reopened" {
				byOwner[dependent.Owner] = append(byOwner[dependent.Owner], upstreamAlertItem{dossier: dependent, details: []string{detail}})
			}
			continue
		}
		canMatter, err := c.upstreamCanMatter(d, prevDelivery, dependent, change)
		if err != nil {
			return err
		}
		if !canMatter {
			continue
		}
		off, err := c.l2OffFor(dependent, switches)
		if err != nil {
			return err
		}
		poolOK := true
		if off == "" {
			if configured == nil {
				ok, err := c.coordinatorPoolConfigured()
				if err != nil {
					return err
				}
				configured = &ok
			}
			poolOK = *configured
		}
		if off != "" || !poolOK {
			byOwner[dependent.Owner] = append(byOwner[dependent.Owner], upstreamAlertItem{dossier: dependent, details: []string{detail}})
			continue
		}
		res, err := c.s.cfg.Coord.NoteTrigger(c.ctx, c.tx, coord.TriggerRequest{
			DossierID: dependent.ID, Cause: domain.WakeUpstreamChanged, Detail: detail, Now: c.at,
		})
		if err != nil {
			return err
		}
		if res.EscalatedToL3 {
			if err := c.recordBudgetEscalation(dependent.ID, res.Reason); err != nil {
				return err
			}
			byOwner[dependent.Owner] = append(byOwner[dependent.Owner], upstreamAlertItem{dossier: dependent, details: []string{detail}})
		}
	}
	for _, owner := range domain.OrderedIDs(slices.Collect(maps.Keys(byOwner))) {
		if err := c.emitUpstreamAlert(owner, d.ID, byOwner[owner]); err != nil {
			return err
		}
	}
	return nil
}

// bySupervisorOf ends the detail of an upstream change that the supervisor of owner made. L2 checks
// it like any other, but that supervisor knows it already and is not told.
func bySupervisorOf(owner domain.ID) string {
	return " by the supervisor of " + string(owner)
}

func (c command) recordBudgetEscalation(dossierID domain.ID, reason string) error {
	budgetEv := c.event(domain.EventL2BudgetExhausted, domain.EntityDossier, dossierID, &dossierID)
	budgetEv.Detail.ReasonCode = reason
	if err := c.tx.AppendEvent(c.ctx, budgetEv); err != nil {
		return err
	}
	escEv := c.event(domain.EventL3Escalated, domain.EntityDossier, dossierID, &dossierID)
	escEv.Detail.ReasonCode = reason
	return c.tx.AppendEvent(c.ctx, escEv)
}

func (c command) emitUpstreamAlerts(items []upstreamAlertItem) error {
	grouped := make(map[domain.ID]map[domain.ID][]upstreamAlertItem)
	for _, item := range items {
		if item.dossier.Owner == "" {
			continue
		}
		byUpstream := grouped[item.dossier.Owner]
		if byUpstream == nil {
			byUpstream = make(map[domain.ID][]upstreamAlertItem)
			grouped[item.dossier.Owner] = byUpstream
		}
		for _, detail := range item.details {
			upID := coord.UpstreamIDFromDetail(detail)
			byUpstream[upID] = append(byUpstream[upID], upstreamAlertItem{dossier: item.dossier, details: []string{detail}})
		}
	}
	for _, owner := range domain.OrderedIDs(slices.Collect(maps.Keys(grouped))) {
		byUpstream := grouped[owner]
		for _, upID := range domain.OrderedIDs(slices.Collect(maps.Keys(byUpstream))) {
			if err := c.emitUpstreamAlert(owner, upID, byUpstream[upID]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c command) emitUpstreamAlert(owner, upstreamID domain.ID, items []upstreamAlertItem) error {
	supSuffix := bySupervisorOf(owner)
	filtered := make([]upstreamAlertItem, 0, len(items))
	for _, item := range items {
		var kept []string
		for _, detail := range item.details {
			idx := strings.LastIndex(detail, ": ")
			if idx < 0 {
				if !strings.HasSuffix(detail, supSuffix) {
					kept = append(kept, detail)
				}
				continue
			}
			label := detail[:idx]
			var changes []string
			for _, ch := range strings.Split(detail[idx+2:], ", ") {
				if ch != "" && !strings.HasSuffix(ch, supSuffix) {
					changes = append(changes, ch)
				}
			}
			if len(changes) > 0 {
				kept = append(kept, label+": "+strings.Join(changes, ", "))
			}
		}
		if len(kept) > 0 {
			filtered = append(filtered, upstreamAlertItem{dossier: item.dossier, details: kept})
		}
	}
	items = filtered
	if len(items) == 0 || owner == "" {
		return nil
	}
	batchKey := string(upstreamID)
	if batchKey == "" {
		batchKey = string(c.s.ids.NewID())
	}
	rootKey := "upstream_changed:" + string(owner) + ":" + batchKey
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	var existing *domain.Alert
	for i := range alerts {
		if alerts[i].Kind == domain.AlertUpstreamChanged && alerts[i].RootCauseKey == rootKey {
			existing = &alerts[i]
			break
		}
	}
	var dossierIDs []domain.ID
	var titles []string
	seenTitle := make(map[domain.ID]bool)
	var upstreamOrder []string
	changesByUpstream := make(map[string][]string)
	if existing != nil {
		for _, id := range existing.DossierIDs {
			if !seenTitle[id] {
				if d, err := c.tx.Dossier(c.ctx, id); err == nil {
					seenTitle[id] = true
					dossierIDs = append(dossierIDs, id)
					titles = append(titles, d.DisplayTitle())
				}
			}
		}
		if rest, ok := strings.CutPrefix(existing.Message, "Upstream changed: "); ok {
			if parts, _, found := strings.Cut(rest, " — affects "); found {
				for _, part := range strings.Split(parts, "; ") {
					if idx := strings.LastIndex(part, ": "); idx >= 0 {
						label, cs := part[:idx], part[idx+2:]
						if _, seen := changesByUpstream[label]; !seen {
							upstreamOrder = append(upstreamOrder, label)
						}
						for _, ch := range strings.Split(cs, ", ") {
							if ch != "" && !slices.Contains(changesByUpstream[label], ch) {
								changesByUpstream[label] = append(changesByUpstream[label], ch)
							}
						}
					}
				}
			}
		}
	}
	for _, item := range items {
		if !seenTitle[item.dossier.ID] {
			seenTitle[item.dossier.ID] = true
			dossierIDs = append(dossierIDs, item.dossier.ID)
			titles = append(titles, item.dossier.DisplayTitle())
		}
		for _, detail := range item.details {
			label, change := detail, ""
			if idx := strings.LastIndex(detail, ": "); idx >= 0 {
				label, change = detail[:idx], detail[idx+2:]
			}
			if _, ok := changesByUpstream[label]; !ok {
				upstreamOrder = append(upstreamOrder, label)
			}
			for _, ch := range strings.Split(change, ", ") {
				if ch != "" && !slices.Contains(changesByUpstream[label], ch) {
					changesByUpstream[label] = append(changesByUpstream[label], ch)
				}
			}
		}
	}
	upstreamParts := make([]string, 0, len(upstreamOrder))
	for _, label := range upstreamOrder {
		if cs := changesByUpstream[label]; len(cs) > 0 {
			upstreamParts = append(upstreamParts, label+": "+strings.Join(cs, ", "))
		} else {
			upstreamParts = append(upstreamParts, label)
		}
	}
	msg := fmt.Sprintf("Upstream changed: %s — affects %s", strings.Join(upstreamParts, "; "), strings.Join(titles, ", "))
	_, err = c.upsertOperationalAlert(domain.AlertUpstreamChanged, rootKey, owner, domain.InboxP1, msg, dossierIDs, nil)
	return err
}

func dossierClosed(d domain.Dossier) bool {
	return domain.TerminalState(d.State) || d.FoldedInto != nil
}

// reconcileClosedItemAlerts narrows or resolves open upstream_changed alerts and single-item
// token_waste alerts once the items they name close. Reopened-upstream alerts stay for confirmed
// dependents until the reopened upstream item closes again (SPEC §3.2, §4.2, §5.1).
func (c command) reconcileClosedItemAlerts() error {
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return err
	}
	cache := make(map[domain.ID]*domain.Dossier)
	load := func(id domain.ID) (domain.Dossier, bool, error) {
		if d, ok := cache[id]; ok {
			if d == nil {
				return domain.Dossier{}, false, nil
			}
			return *d, true, nil
		}
		d, err := c.tx.Dossier(c.ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			cache[id] = nil
			return domain.Dossier{}, false, nil
		}
		if err != nil {
			return domain.Dossier{}, false, err
		}
		cache[id] = &d
		return d, true, nil
	}
	for _, a := range alerts {
		switch {
		case a.Kind == domain.AlertTokenWaste && strings.HasPrefix(a.RootCauseKey, metrics.SupervisorTokensRoot):
			ids := a.DossierIDs
			if len(ids) == 0 {
				if id := domain.ID(strings.TrimPrefix(a.RootCauseKey, metrics.SupervisorTokensRoot)); id != "" {
					ids = []domain.ID{id}
				}
			}
			anyOpen := false
			for _, id := range ids {
				d, ok, err := load(id)
				if err != nil {
					return err
				}
				if ok && !dossierClosed(d) {
					anyOpen = true
					break
				}
			}
			if !anyOpen {
				if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, l0, a, c.at, "condition_cleared"); err != nil {
					return err
				}
			}
		case a.Kind == domain.AlertUpstreamChanged:
			reopenedOpen, err := reopenedUpstreamOpen(a, load)
			if err != nil {
				return err
			}
			var keep []domain.ID
			for _, id := range a.DossierIDs {
				d, ok, err := load(id)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				if reopenedOpen {
					if d.State != domain.DossierCancelled && d.FoldedInto == nil {
						keep = append(keep, id)
					}
				} else if !dossierClosed(d) {
					keep = append(keep, id)
				}
			}
			keep = domain.OrderedIDs(keep)
			if len(keep) == 0 {
				if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, l0, a, c.at, "condition_cleared"); err != nil {
					return err
				}
				continue
			}
			if slices.Equal(keep, a.DossierIDs) {
				continue
			}
			titles := make([]string, 0, len(keep))
			for _, id := range keep {
				if d, ok, err := load(id); err != nil {
					return err
				} else if ok {
					titles = append(titles, d.DisplayTitle())
				}
			}
			next := a
			next.DossierIDs = keep
			next.Message = replaceAffectedTitles(a.Message, titles)
			ev := c.event(domain.EventInboxAggregated, domain.EntityAlert, next.ID, domain.FirstIDPtr(next.DossierIDs))
			ev.Detail.RelatedIDs = slices.Clone(next.DossierIDs)
			ev.Detail.ReasonCode = next.RootCauseKey
			if err := c.tx.UpdateAlert(c.ctx, domain.AlertOpen, next, ev); err != nil {
				return err
			}
		}
	}
	return nil
}

func isReopenedChange(ch string) bool {
	return ch == "reopened" || strings.HasPrefix(ch, "reopened"+bySupervisorOf(""))
}

func reopenedUpstreamOpen(a domain.Alert, load func(domain.ID) (domain.Dossier, bool, error)) (bool, error) {
	rest, ok := strings.CutPrefix(a.Message, "Upstream changed: ")
	if !ok {
		return false, nil
	}
	parts, _, _ := strings.Cut(rest, " — affects ")
	for _, part := range strings.Split(parts, "; ") {
		idx := strings.LastIndex(part, ": ")
		if idx < 0 || !slices.ContainsFunc(strings.Split(part[idx+2:], ", "), isReopenedChange) {
			continue
		}
		upID := coord.UpstreamIDFromDetail(part)
		if upID == "" {
			if suffix, ok := strings.CutPrefix(a.RootCauseKey, "upstream_changed:"+string(a.Addressee)+":"); ok {
				upID = domain.ID(suffix)
			}
		}
		if upID == "" {
			continue
		}
		up, found, err := load(upID)
		if err != nil {
			return false, err
		}
		if found && !dossierClosed(up) {
			return true, nil
		}
	}
	return false, nil
}

func replaceAffectedTitles(msg string, titles []string) string {
	if prefix, _, found := strings.Cut(msg, " — affects "); found {
		return prefix + " — affects " + strings.Join(titles, ", ")
	}
	return msg
}
