package kernel

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

func (s *service) ReportDefect(ctx context.Context, actor domain.Principal, req DefectReport) error {
	if !canPlan(actor) {
		return ErrForbidden
	}
	return s.plannerUpdate(ctx, actor, func(c command) error {
		d, err := c.tx.Dossier(ctx, req.DossierID)
		if err != nil {
			return err
		}
		if err := c.requireMayChangeItem(d.Owner, d.ID); err != nil {
			return err
		}
		if d.State != domain.DossierConfirmed {
			return invalid("defect reports require a confirmed dossier")
		}
		var hashes []domain.Hash
		if req.EvidenceSHA256 != nil {
			if _, err := c.tx.Artifact(ctx, *req.EvidenceSHA256); err != nil {
				return err
			}
			hashes = []domain.Hash{*req.EvidenceSHA256}
		}
		var repair []domain.ID
		if req.RepairedBy != nil {
			if *req.RepairedBy == d.ID {
				return invalid("a defect repaired in its own item needs a reopening")
			}
			if _, err := c.tx.Dossier(ctx, *req.RepairedBy); err != nil {
				return err
			}
			repair = []domain.ID{*req.RepairedBy}
		}
		rows, err := c.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDefectReported}})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Actor == actor && slices.Equal(row.Detail.ArtifactHashes, hashes) && slices.Equal(row.Detail.RelatedIDs, repair) {
				return nil
			}
		}
		ev := c.event(domain.EventDefectReported, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ArtifactHashes, ev.Detail.RelatedIDs = hashes, repair
		if err := c.tx.AppendEvent(ctx, ev); err != nil {
			return err
		}
		return c.touch(d)
	})
}

const leaseExtended domain.EventKind = "run.lease_extended"

// StartLeases runs before a new leader accepts requests.
func (s *service) StartLeases(ctx context.Context) error {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	return s.extendLeases(ctx)
}

// A receipt can reach the writer before the first tick after a pause.
// Commit the extension independently of the request so a stale epoch or
// rejected receipt cannot roll back the other runs' deadlines.
func (s *service) checkLeases(ctx context.Context, sweep bool) error {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	// A service used without a server has no sweep cadence until its first sweep.
	if !sweep && s.lastSweep.IsZero() {
		return nil
	}
	now := utc(s.clock.Now())
	if s.lastSweep.IsZero() || now.Sub(s.lastSweep) > dispatch.LeaseTTL/2 {
		return s.extendLeases(ctx)
	}
	if sweep {
		s.lastSweep = now
	}
	return nil
}

func (s *service) extendLeases(ctx context.Context) error {
	var at time.Time
	err := s.db.Update(ctx, func(tx store.Tx) error {
		at = utc(s.clock.Now())
		runs, err := tx.ActiveRuns(ctx)
		if err != nil {
			return err
		}
		c := command{s: s, actor: l0, at: at}
		expires := at.Add(dispatch.LeaseTTL)
		for _, run := range runs {
			if run.LeaseEpoch <= 0 || run.LeaseExpiresAt == nil || !run.LeaseExpiresAt.Before(expires) {
				continue
			}
			run.LeaseExpiresAt = &expires
			ev := c.event(leaseExtended, domain.EntityRun, run.ID, run.DossierID)
			ev.Detail.ReasonCode = "server_absence"
			if err := tx.UpdateRun(ctx, run.LeaseEpoch, run, ev); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.lastSweep = at
	}
	return err
}

// Sweep runs periodic maintenance and drains any resulting CAS expiry requests.
func (s *service) Sweep(ctx context.Context) error {
	if err := s.checkLeases(ctx, true); err != nil {
		return err
	}
	cursor, runs, err := readSweepRuns(ctx, s.db)
	if err != nil {
		return err
	}
	return s.sweep(ctx, cursor, runs)
}

func (s *service) sweep(ctx context.Context, cursor int64, runs []domain.Run) error {
	space := s.readLedgerSpace()
	var retentionAt *time.Time
	err := s.update(ctx, l0, func(c command) error {
		tx, err := newSweepTx(ctx, c.tx, cursor, runs)
		if err != nil {
			return err
		}
		c.tx = tx
		if space != nil {
			if err := c.checkLedgerSpace(*space); err != nil {
				return err
			}
		}
		for _, step := range []func() error{c.sweepExpiry, c.sweepProbes, c.sweepUnleasable, c.sweepStoppedCommits, c.sweepCoalesce, c.sweepBatchSuite, c.endFailovers} {
			if err := step(); err != nil {
				return err
			}
		}

		if err := c.withdrawEndedAsks(nil); err != nil {
			return err
		}
		if err := c.sweepTimeouts(); err != nil {
			return err
		}
		if err := c.sweepAskRouting(); err != nil {
			return err
		}
		dossiers, err := c.tx.Dossiers(ctx)
		if err != nil {
			return err
		}
		for _, d := range dossiers {
			if d.State == domain.DossierParked && d.ParkReason != nil && d.ParkReason.ReactivateWhen != nil &&
				!c.at.Before(*d.ParkReason.ReactivateWhen) {
				if _, err := c.reactivate(d, domain.EventDetail{ReasonCode: "scheduled_reactivation"}); err != nil {
					return err
				}
			}
		}
		dossiers, err = c.tx.Dossiers(ctx)
		if err != nil {
			return err
		}
		if err := c.parkInactive(dossiers); err != nil {
			return err
		}

		if err := c.ensureGenome(); err != nil {
			return err
		}
		waits, err := c.currentWaits()
		if err != nil {
			return err
		}
		if err := c.detectWaitAlerts(waits); err != nil {
			return err
		}
		for _, step := range []func() error{
			c.sweepNotices, c.reconcileClosedItemAlerts, c.sweepClosedFindings, c.sweepProposalExpiry, c.sweepBlindSamples,
			c.sweepAuditorTriggers, c.sweepProposerTriggers, c.sweepComparingChanges, c.sweepWaitingProposals, c.reconcileRuleReviews, c.sweepRouterRegression,
		} {
			if err := step(); err != nil {
				return err
			}
		}

		if err := c.sweepDeadlines(dossiers); err != nil {
			return err
		}

		if err := c.sweepRelayedDigests(); err != nil {
			return err
		}

		if err := c.sweepDigests(); err != nil {
			return err
		}
		if err := c.sweepEnqueue(); err != nil {
			return err
		}
		if waits.hasOverdueSystemWait(c.at) {
			// A due retry can start during this sweep. Ask only about waits that remain.
			waits, err = c.currentWaits()
			if err != nil {
				return err
			}
			if err := c.escalateOverdueWaits(waits); err != nil {
				return err
			}
		}
		if err := c.observeRunWaits(); err != nil {
			return err
		}
		if err := c.revokeDrainedNodeTokens(""); err != nil {
			return err
		}
		hour := c.at.Unix() / 3600
		if s.retentionHour.Load() == hour || !s.retentionMu.TryLock() {
			return nil
		}
		if s.retentionHour.Load() == hour {
			s.retentionMu.Unlock()
			return nil
		}
		retentionAt = &c.at
		if err := c.sweepTokenWaste(); err != nil {
			return err
		}
		return nil
	})
	if retentionAt == nil {
		return err
	}
	defer s.retentionMu.Unlock()
	if err != nil {
		return err
	}
	if err := store.PruneOutbox(ctx, s.db, retentionAt.Add(-outboxRetention)); err != nil {
		return err
	}
	if s.cfg.CAS != nil {
		if err := s.updateArtifactExpiry(ctx, *retentionAt); err != nil {
			return err
		}
	}
	// A failed sweep or delete leaves the gate open for the next sweep.
	s.retentionHour.Store(retentionAt.Unix() / 3600)
	return nil
}

func (c command) sweepExpiry() error {
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{})
	if err != nil {
		return err
	}
	for _, se := range effects {
		if se.State == domain.SideEffectOutcomeUnknown && !c.at.Before(se.UpdatedAt.Add(outcomeGrace)) {
			if err := c.openOutcomeAsk(se); err != nil {
				return err
			}
		}
		if se.Irreversible && se.State == domain.SideEffectRequested {
			if _, err := c.reconcileIrreversibleGrant(se); err != nil {
				return err
			}
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	if err := c.sweepSilentRuns(pools); err != nil {
		return err
	}
	expiries, err := c.s.cfg.Dispatch.HeartbeatExpiry(c.ctx, c.tx, pools, c.at, func(run domain.Run) bool {
		return !c.leaseExpired(run)
	})
	if err != nil {
		return err
	}
	for _, exp := range expiries {
		if exp.LostRun.Role == domain.RunCoordinator && exp.LostRun.ShardKey != "" {
			if err := c.finishCoordinator(exp.LostRun, "lease_lost"); err != nil {
				return err
			}
		}
		if exp.LostRun.Kind == domain.KindItem {
			d, err := c.tx.Dossier(c.ctx, *exp.LostRun.DossierID)
			if err != nil {
				return err
			}
			if exp.OpenPoolID != nil {
				if err := c.markPoolUnavailable(*exp.OpenPoolID, domain.PoolUnavailableRepeatedLeaseLoss, d.ID); err != nil {
					return err
				}
			}
			attempt := exp.Attempt
			attempt.CountsAgainstBudget = false
			if attempt.FailureClass == nil {
				fc := domain.FailureEnvironment
				attempt.FailureClass = &fc
			}
			saved, err := c.appendAttempt(d, attempt, "lease_lost")
			if err != nil {
				return err
			}
			if exp.LeaseLossStop != "" {
				if err := c.stopForEnvironment(saved, exp.LeaseLossStop); err != nil {
					return err
				}
			}
		}
	}
	return c.sweepLostNodes()
}

// sweepUnleasable cancels the queued runs no node can ever lease (SPEC §4.3). Sweep is also
// the kernel's first act on start, so runs left stuck before a restart are repaired the same
// way; the dispatch_stall alert is derived from queued runs and clears once they leave the queue.
func (c command) sweepUnleasable() error {
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	stuck, err := c.s.cfg.Dispatch.ReapUnleasableQueuedRuns(c.ctx, c.tx, pools, c.at)
	if err != nil {
		return err
	}
	for _, u := range stuck {
		if err := c.revokeRun(u.Run, u.Reason); err != nil {
			return err
		}
	}
	return nil
}

func (c command) sweepLostNodes() error {
	nodes, err := c.registeredNodes()
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		return nil
	}
	hbs, err := c.tx.NodeHeartbeats(c.ctx)
	if err != nil {
		return err
	}
	hbByNode := make(map[domain.ID]domain.NodeHeartbeat, len(hbs))
	for _, hb := range hbs {
		hbByNode[hb.NodeID] = hb
	}
	for _, node := range nodes {
		hb, ok := hbByNode[node.ID]
		fresh := ok && c.at.Before(hb.LastSeenAt.Add(dispatch.LeaseTTL))
		next := node
		var kind domain.EventKind
		var reason string
		switch {
		case node.LostAt == nil && ok && !fresh && !c.at.Before(c.s.pendingNodeExpiry(hb)):
			next.LostAt = new(later(c.at, node.RegisteredAt))
			kind = domain.EventNodeLost
			if hb.Draining {
				// An orderly drain's final heartbeat already said so (SPEC §5.1 node_lost,
				// §8.3, §9.3): record why without raising anything, so a rolling restart
				// (drain -> exit -> new instance) never pages.
				reason = "drained"
			} else {
				reason = "heartbeat_expired"
			}
		case node.LostAt != nil && fresh:
			next.LostAt = nil
			kind, reason = domain.EventNodeRecovered, "heartbeat_resumed"
		default:
			continue
		}
		next.Rev++
		ev := c.event(kind, domain.EntityNode, node.ID, nil)
		ev.Detail.ReasonCode = reason
		if err := c.tx.UpdateNode(c.ctx, node.Rev, next, ev); err != nil {
			return err
		}
	}
	return nil
}

func (c command) sweepProbes() error {
	pools, err := c.tx.Pools(c.ctx, nil)
	if err != nil {
		return err
	}
	if len(pools) == 0 {
		return nil
	}
	nextPools := c.s.cfg.Broker.Snapshot(pools, c.at)
	byID := make(map[domain.ID]domain.PoolSnapshot, len(pools))
	for _, p := range pools {
		byID[p.ID] = p
	}
	for _, next := range nextPools {
		before, ok := byID[next.ID]
		if !ok || before.Unavailable == dispatch.PoolRetired {
			continue
		}
		snap := normalizePoolSnapshot(next, before, c.at)
		if !poolSnapshotChanged(before, snap) {
			continue
		}
		recovered := before.Circuit == domain.CircuitOpen && snap.Circuit == domain.CircuitClosed
		kind := domain.EventPoolProbeRecorded
		if recovered {
			kind = domain.EventPoolCircuitClosed
		}
		ev := c.event(kind, domain.EntityPool, snap.ID, nil)
		ev.Detail.RelatedIDs = []domain.ID{snap.NodeID}
		if err := c.tx.UpsertPool(c.ctx, snap, ev); err != nil {
			return err
		}
		if recovered {
			if err := c.resolvePoolAlerts(snap.ID, "pool_recovered"); err != nil {
				return err
			}
		}
	}
	return nil
}

func poolSnapshotChanged(a, b domain.PoolSnapshot) bool {
	return a.Circuit != b.Circuit ||
		a.IncidentID != b.IncidentID ||
		!sameOptional(a.RetryAt, b.RetryAt) ||
		!sameOptional(a.LastProbeAt, b.LastProbeAt) ||
		!sameOptional(a.ProbeOK, b.ProbeOK) ||
		!sameOptional(a.RemainingUnits.Value, b.RemainingUnits.Value) ||
		a.RemainingUnits.Unavailable != b.RemainingUnits.Unavailable ||
		!sameOptional(a.RemainingFraction.Value, b.RemainingFraction.Value) ||
		a.RemainingFraction.Unavailable != b.RemainingFraction.Unavailable
}

func (c command) sweepCoalesce() error {
	if err := coord.CancelStrandedRuns(c.ctx, c.tx, c.s.ids, c.at); err != nil {
		return err
	}
	nodes, err := c.registeredNodes()
	if err != nil {
		return err
	}
	pools, err := c.activeNodePools()
	if err != nil {
		return err
	}
	configured := dispatch.CoordinatorPoolConfigured(nodes, pools)
	canRoute := func(items ...domain.Dossier) bool {
		return !configured || dispatch.CoordinatorPoolConfigured(nodes, pools, items...)
	}
	if _, err := c.s.cfg.Coord.CloseWindow(c.ctx, c.tx, c.s.cfg.CAS, "", c.at, canRoute); err != nil {
		return err
	}
	return c.escalateBlockedWakes(nodes, pools)
}

// escalateBlockedWakes cancels queued coordinator wakes no pool can ever serve and
// escalates their dossiers to L3 instead of leaving them waiting on L2.
func (c command) escalateBlockedWakes(nodes []domain.Node, pools []domain.PoolSnapshot) error {
	runs, err := c.tx.ActiveRuns(c.ctx)
	if err != nil {
		return err
	}
	queued := slices.DeleteFunc(runs, func(run domain.Run) bool {
		return run.Role != domain.RunCoordinator || run.ShardKey == "" || run.LeaseEpoch != 0 || run.EndedAt != nil
	})
	if len(queued) == 0 {
		return nil
	}
	blocked := make(map[domain.ID]bool, len(queued))
	for _, run := range queued {
		items, err := dispatch.CoordinatorItems(c.ctx, c.tx, run)
		if err != nil {
			return err
		}
		if dispatch.CoordinatorPoolConfigured(nodes, pools, items...) {
			continue
		}
		if err := coord.CancelQueuedRun(c.ctx, c.tx, c.s.ids, run, c.at, coordinatorUnavailable); err != nil {
			return err
		}
		blocked[run.ID] = true
	}
	if len(blocked) == 0 {
		return nil
	}
	triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
	if err != nil {
		return err
	}
	for _, trigger := range triggers {
		if trigger.ConsumedByRunID == nil || !blocked[*trigger.ConsumedByRunID] {
			continue
		}
		d, err := c.tx.Dossier(c.ctx, trigger.DossierID)
		if err != nil {
			return err
		}
		if d.WaitingOn == domain.WaitL2 && d.Intent.Rev == trigger.IntentRev {
			if err := c.escalateUnavailableCoordinator(d, coordinatorUnavailable); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c command) sweepTimeouts() error {
	result, err := c.s.cfg.Inbox.Timeouts(c.ctx, c.tx, inboxEffects{command: c}, c.at)
	if err != nil {
		return err
	}
	for _, ask := range result.TimedOut {
		if domain.WorkRequestAsk(ask) {
			if err := c.refreshAskDossiers(ask, ""); err != nil {
				return err
			}
		}
	}
	return c.sweepWorkRequestReminders()
}

// sweepDigests emits each addressee's daily digest and, unless their configured quiet
// hours (notification_prefs.quiet) are active right now in their own local time, their current
// P1 batch digest. Both period keys are computed in the member's Timezone, not UTC (SPEC §7.4,
// §8.2, §7.6-§7.7): the daily digest lands at local morning, and P1 batches are 4h local. A P1
// batch held during quiet hours is simply skipped this sweep; because Digest aggregates whatever
// is open at send time and groups by root cause, it folds unchanged into the first batch sent
// after quiet ends, deduplicated, and still sends exactly once per period key.
func (c command) sweepDigests() error {
	if c.s.cfg.Notifier == nil {
		return nil
	}
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	supervisors, err := readSupervisors(c.ctx, c.tx, c.at)
	if err != nil {
		return err
	}
	if err := supervisors.route(c.ctx, c.tx, asks); err != nil {
		return err
	}
	tx := personalTx{c.tx, asks, supervisors}
	addressees, err := c.digestAddressees()
	if err != nil {
		return err
	}
	fleet := len(addressees) == 0
	if fleet {
		// Always record a daily digest, including on an empty ledger.
		addressees = []domain.ID{"fleet"}
	}
	tokenWaste := sync.OnceValues(c.tokenWaste)
	comparisons := sync.OnceValue(c.digestComparisonLine)
	for _, addressee := range addressees {
		member, err := c.notificationMember(addressee)
		if err != nil {
			return err
		}
		recipient := member.ID
		if fleet {
			recipient = ""
		}
		dailyKey, err := memberDailyPeriodKey(member, c.at)
		if err != nil {
			return err
		}
		if _, err := c.s.cfg.Inbox.Digest(c.ctx, tx, inbox.DigestRequest{
			Headline: func() string {
				waste, err := tokenWaste()
				if err != nil {
					return "Tokens: no data (the ledger could not be read)"
				}
				for _, share := range waste {
					if share.Owner == addressee {
						return share.String()
					}
				}
				return "Token waste, 24 h: no data (no finished rounds)"
			},
			Supplement: comparisons,
			Kind:       inbox.DigestDaily, Addressee: addressee, Recipient: recipient, PeriodKey: dailyKey, Now: c.at, Notify: c.s.cfg.Notifier,
		}); err != nil {
			return err
		}
		quiet, err := memberInQuietHours(member, c.at)
		if err != nil {
			return err
		}
		if quiet {
			continue
		}
		p1Key, err := memberP1BatchPeriodKey(member, c.at)
		if err != nil {
			return err
		}
		if _, err := c.s.cfg.Inbox.Digest(c.ctx, tx, inbox.DigestRequest{
			Kind: inbox.DigestP1Batch, Addressee: addressee, Recipient: recipient, PeriodKey: p1Key, Now: c.at, Notify: c.s.cfg.Notifier,
		}); err != nil {
			return err
		}
	}
	return c.endDeadmanAlerts()
}

func (c command) digestAddressees() ([]domain.ID, error) {
	var ids []domain.ID
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range dossiers {
		if d.Owner != "" {
			ids = append(ids, d.Owner)
		}
	}
	nodes, err := c.registeredNodes()
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if n.Owner != "" {
			ids = append(ids, n.Owner)
		}
	}
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, a := range asks {
		if a.State == domain.AskOpen && a.Addressee != "" {
			ids = append(ids, a.Addressee)
		}
	}
	open := domain.AlertOpen
	alerts, err := c.tx.Alerts(c.ctx, &open)
	if err != nil {
		return nil, err
	}
	for _, a := range alerts {
		if a.Addressee != "" {
			ids = append(ids, a.Addressee)
		}
	}
	return domain.OrderedIDs(ids), nil
}

func (c command) sweepEnqueue() error {
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	if len(dossiers) == 0 {
		return nil
	}
	runs, err := c.tx.ActiveRuns(c.ctx)
	if err != nil {
		return err
	}
	activeWorker := make(map[domain.ID]bool)
	for _, r := range runs {
		if r.EndedAt == nil && r.Role == domain.RunWorker && r.Kind == domain.KindItem {
			activeWorker[*r.DossierID] = true
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}

	for _, d := range dossiers {
		if d.State == domain.DossierDelivered {
			if _, err := c.settle(d, "", pools, false); err != nil {
				return err
			}
			continue
		}
		if !dispatch.WorkerStateReady(d) || activeWorker[d.ID] {
			continue
		}
		if hold, err := dispatch.WorkerHold(c.ctx, c.tx, d); err != nil {
			return err
		} else if hold.WaitingOn != domain.WaitNone {
			continue
		}
		ready, err := c.readyForDelivery(d)
		if err != nil {
			return err
		}
		if !ready {
			if _, err := c.refreshWait(d); err != nil {
				return err
			}
			continue
		}
		asks, err := c.tx.Asks(c.ctx, &d.ID)
		if err != nil {
			return err
		}
		if d.BlockingAsk(domain.RunWorker, asks) != nil {
			released, err := c.releasePolicyHold(d, asks)
			if err != nil {
				return err
			}
			if !released {
				if _, err = c.refreshWait(d); err != nil {
					return err
				}
				continue
			}
			if d, err = c.tx.Dossier(c.ctx, d.ID); err != nil {
				return err
			}
			if asks, err = c.tx.Asks(c.ctx, &d.ID); err != nil {
				return err
			}
			if d.BlockingAsk(domain.RunWorker, asks) != nil {
				continue
			}
		}
		if d.State == domain.DossierRunning {
			design, err := dispatch.DesignState(c.ctx, c.tx, d)
			if err != nil {
				return err
			}
			if design.AwaitingReview() {
				if _, err := c.tryEnqueue(d, domain.RunReviewer, nil, domain.RunFromScheduled, pools); err != nil {
					return err
				}
				continue
			}
			if design.GoalWrong() {
				continue
			}
		}
		if err := c.enqueueWorker(d, pools); err != nil {
			return err
		}
	}
	return nil
}

func (c command) parkInactive(dossiers []domain.Dossier) error {
	policy, err := audit.LoadInactivityPolicy(c.ctx, c.tx, dossiers)
	if err != nil {
		return err
	}
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		byID[d.ID] = d
	}
	asks, err := c.tx.Asks(c.ctx, nil)
	if err != nil {
		return err
	}
	open := make(map[domain.ID]bool)
	for _, ask := range asks {
		if ask.State == domain.AskOpen {
			for _, id := range ask.DossierIDs {
				open[id] = true
			}
		}
	}
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{})
	if err != nil {
		return err
	}
	for _, d := range dossiers {
		if change := submittedChange(effects, d.ID); change != nil && d.State == domain.DossierDelivered {
			// People outside decide when this wait ends, so the owner is asked instead of parking.
			if !c.at.Before(change.RequestedAt.AddDate(0, 0, policy.Days(d))) {
				if err := c.askExternalDeadline(d, *change, fmt.Sprintf("The external change %s on %s has been open for %d days. Keep waiting, or park or cancel the item to withdraw it?",
					change.ResultRef, change.Target, policy.Days(d))); err != nil {
					return err
				}
			}
			continue
		}
		deadline, eligible := policy.InactivityDeadline(d, byID, open[d.ID])
		if !eligible || c.at.Before(deadline) {
			continue
		}
		reason := domain.ParkReason{Kind: domain.ParkInactivity, Text: fmt.Sprintf("No dossier activity for %d days", policy.Days(d))}
		if _, err := c.park(d, reason, domain.EventDetail{ReasonCode: "inactivity"}); err != nil {
			return err
		}
	}
	return nil
}

func (c command) sweepProposalExpiry() error {
	expired, err := c.s.cfg.Evolution.ExpireProposals(c.ctx, c.tx, c.at)
	if err != nil {
		return err
	}
	for _, p := range expired {
		if err := c.resolveRuleComparisonAlerts(p.ID); err != nil {
			return err
		}
	}
	return nil
}
