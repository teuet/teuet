package kernel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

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
		var related []domain.ID
		if req.FollowUpDossierID != nil {
			if *req.FollowUpDossierID == d.ID {
				return invalid("follow-up dossier must be distinct")
			}
			if _, err := c.tx.Dossier(ctx, *req.FollowUpDossierID); err != nil {
				return err
			}
			related = []domain.ID{*req.FollowUpDossierID}
		}
		rows, err := c.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDefectReported}})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Actor == actor && slices.Equal(row.Detail.ArtifactHashes, hashes) && slices.Equal(row.Detail.RelatedIDs, related) {
				return nil
			}
		}
		ev := c.event(domain.EventDefectReported, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.ArtifactHashes, ev.Detail.RelatedIDs = hashes, related
		if err := c.tx.AppendEvent(ctx, ev); err != nil {
			return err
		}
		return c.touch(d)
	})
}

// Sweep runs periodic maintenance and drains any resulting CAS expiry requests.
func (s *service) Sweep(ctx context.Context) error {
	var expiry []domain.Hash
	retention := int64(-1)
	err := s.update(ctx, l0, func(c command) error {
		if s.fleetMode() {
			for _, step := range []func() error{c.sweepExpiry, c.sweepProbes, c.sweepUnleasable, c.sweepCoalesce, c.sweepPostMergeInvariant, c.sweepBatchSuite} {
				if err := step(); err != nil {
					return err
				}
			}
		}

		if err := c.sweepTimeouts(); err != nil {
			return err
		}
		if s.intake != nil {
			if err := s.intake.Expire(ctx, c.tx, c.at); err != nil {
				return err
			}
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
		for _, step := range []func() error{
			c.sweepSpotChecks, c.sweepDetectors, c.sweepFindingAndProposalExpiry, c.sweepBlindSamples,
			c.sweepAuditorTriggers, c.sweepProposerTriggers, c.sweepCanaryEvaluation, c.sweepRouterRegression, c.sweepShadowRuns,
		} {
			if err := step(); err != nil {
				return err
			}
		}

		if err := c.sweepRelayedDigests(); err != nil {
			return err
		}

		if s.fleetMode() {
			if err := c.sweepDigests(); err != nil {
				return err
			}
			if err := c.sweepNodeHolds(); err != nil {
				return err
			}
			if err := c.sweepEnqueue(); err != nil {
				return err
			}
		}
		if err := c.revokeDrainedNodeTokens(""); err != nil {
			return err
		}
		hour := c.at.Unix() / 3600
		if s.retentionHour.Load() == hour {
			return nil
		}
		retention = hour
		if err := c.tx.PruneOutbox(ctx, c.at.Add(-outboxRetention)); err != nil || s.cfg.CAS == nil {
			return err
		}
		expiry, err = c.requestArtifactExpiry()
		return err
	})
	if err != nil {
		return err
	}
	if len(expiry) > 0 {
		if err := s.expireArtifacts(ctx, expiry); err != nil {
			return err
		}
	}
	// Close the hourly gate only after retention committed and drained, so a
	// failed sweep or delete is retried on the next sweep.
	if retention >= 0 {
		s.retentionHour.Store(retention)
	}
	return nil
}

func (c command) sweepExpiry() error {
	effects, err := c.tx.SideEffects(c.ctx, nil)
	if err != nil {
		return err
	}
	for _, se := range effects {
		if se.Irreversible && se.State == domain.SideEffectRequested {
			if _, err := c.reconcileIrreversibleGrant(se); err != nil {
				return err
			}
		}
	}
	if c.s.cfg.Dispatch != nil {
		pools, err := c.currentPools()
		if err != nil {
			return err
		}
		expiries, err := c.s.cfg.Dispatch.HeartbeatExpiry(c.ctx, c.tx, pools, c.at)
		if err != nil {
			return err
		}
		for _, exp := range expiries {
			if exp.LostRun.Role == domain.RunCoordinator && exp.LostRun.ShardKey != "" {
				if err := c.finishCoordinator(exp.LostRun, "lease_lost"); err != nil {
					return err
				}
			}
			if exp.LostRun.DossierID != nil && exp.LostRun.ShadowProposalID == nil && exp.LostRun.Role != domain.RunAuditor {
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
	}
	return c.sweepLostNodes()
}

// sweepUnleasable re-routes queued runs whose pinned arm no longer survives and cancels the
// ones no node can ever lease (SPEC §4.3). Sweep is also the leader's first act on start, so
// runs left stuck before a restart are repaired the same way; the dispatch_stall alert is
// derived from queued runs and clears once they leave the queue.
func (c command) sweepUnleasable() error {
	if c.s.cfg.Dispatch == nil {
		return nil
	}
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
	retired, err := c.retiredNodes()
	if err != nil {
		return err
	}
	nodes, err := c.tx.Nodes(c.ctx)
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
		if retired[node.ID] != nil {
			continue
		}
		hb, ok := hbByNode[node.ID]
		fresh := ok && c.at.Before(hb.LastSeenAt.Add(dispatch.LeaseTTL))
		next := node
		var kind domain.EventKind
		var reason string
		switch {
		case node.LostAt == nil && ok && !fresh:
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
	if c.s.cfg.Broker == nil {
		return nil
	}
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
		if !ok || before.Unavailable == poolRetired {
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
	if c.s.cfg.Coord == nil {
		return nil
	}
	if err := coord.CancelStrandedRuns(c.ctx, c.tx, c.s.ids, c.at); err != nil {
		return err
	}
	if _, err := c.s.cfg.Coord.CloseWindow(c.ctx, c.tx, "", c.at); err != nil {
		return err
	}
	if c.s.cfg.Dispatch != nil {
		return c.escalateBlockedWakes()
	}
	return nil
}

// escalateBlockedWakes cancels queued coordinator wakes no pool can ever serve and
// escalates their dossiers to L3 instead of leaving them waiting on L2.
func (c command) escalateBlockedWakes() error {
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	queued := slices.DeleteFunc(runs, func(run domain.Run) bool {
		return run.Role != domain.RunCoordinator || run.ShardKey == "" || run.LeaseEpoch != 0 || run.EndedAt != nil
	})
	if len(queued) == 0 {
		return nil
	}
	configured, err := c.coordinatorPoolConfigured()
	if err != nil || configured {
		return err
	}
	blocked := make(map[domain.ID]bool, len(queued))
	for _, run := range queued {
		if err := coord.CancelQueuedRun(c.ctx, c.tx, c.s.ids, run, c.at, coordinatorUnavailable); err != nil {
			return err
		}
		blocked[run.ID] = true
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

// sweepPostMergeInvariant repairs a dossier a post-merge probe failure sent back to rework
// before L0 kept merged deliveries out of rework (SPEC §4.5): a running dossier whose
// latest delivery already merged, was reviewed and published, and carries no open Ask has no
// legitimate reason to sit in rework, so L0 returns it to delivered and lets acceptance continue
// from there. A delivery the acceptance facts still reject is left alone; this only undoes the
// invariant violation, never a legitimate rework.
func (c command) sweepPostMergeInvariant() error {
	if c.s.cfg.Dispatch == nil {
		return nil
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	for _, d := range dossiers {
		if d.State != domain.DossierRunning || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
			continue
		}
		asks, err := c.tx.Asks(c.ctx, &d.ID)
		if err != nil {
			return err
		}
		if waitingForAsk(asks) {
			continue
		}
		effects, err := c.tx.SideEffects(c.ctx, &d.ID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
			return se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted && se.IntentRev == d.Intent.Rev
		}) {
			continue
		}
		review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
		if err != nil {
			return err
		}
		published, err := dispatch.DeliveryPublished(c.ctx, c.tx, d, review)
		if err != nil {
			return err
		}
		if !review.Cleared || !published {
			continue
		}
		result, err := c.acceptanceWithReview(d, review)
		if err != nil {
			return err
		}
		if result.failed {
			continue
		}
		if err := c.revokeRuns(d.ID, "post_merge_invariant_repair"); err != nil {
			return err
		}
		next, err := c.setState(d, domain.DossierDelivered, "post_merge_invariant_repair")
		if err != nil {
			return err
		}
		if _, err := c.evaluateAcceptance(next); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) inboxRouter() inbox.Router {
	if s.cfg.Inbox != nil {
		return s.cfg.Inbox
	}
	return inbox.New(s.ids)
}

func (c command) sweepTimeouts() error {
	result, err := c.s.inboxRouter().Timeouts(c.ctx, c.tx, inboxEffects{command: c}, c.at)
	if err != nil {
		return err
	}
	// Local timeout processing also records activity on affected dossiers.
	if c.s.cfg.Inbox == nil {
		for _, ask := range result.TimedOut {
			if err := c.refreshAskDossiers(ask, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// sweepDigests emits each addressee's daily dead-man digest and, unless their configured quiet
// hours (notification_prefs.quiet) are active right now in their own local time, their current
// P1 batch digest. Both period keys are computed in the member's Timezone, not UTC (SPEC §7.4,
// §8.2, §7.6-§7.7): the daily digest lands at local morning, and P1 batches are 4h local. A P1
// batch held during quiet hours is simply skipped this sweep; because Digest aggregates whatever
// is open at send time and groups by root cause, it folds unchanged into the first batch sent
// after quiet ends, deduplicated, and still sends exactly once per period key.
func (c command) sweepDigests() error {
	if c.s.cfg.Inbox == nil {
		return nil
	}
	addressees, err := c.digestAddressees()
	if err != nil {
		return err
	}
	for _, addressee := range addressees {
		member, err := c.tx.TeamMember(c.ctx, addressee)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		dailyKey, err := memberDailyPeriodKey(member, c.at)
		if err != nil {
			return err
		}
		if _, err := c.s.cfg.Inbox.Digest(c.ctx, c.tx, inbox.DigestRequest{
			Kind: inbox.DigestDaily, Addressee: addressee, PeriodKey: dailyKey, Now: c.at, Notify: c.s.cfg.Notifier,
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
		if _, err := c.s.cfg.Inbox.Digest(c.ctx, c.tx, inbox.DigestRequest{
			Kind: inbox.DigestP1Batch, Addressee: addressee, PeriodKey: p1Key, Now: c.at, Notify: c.s.cfg.Notifier,
		}); err != nil {
			return err
		}
	}
	return nil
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
	nodes, err := c.tx.Nodes(c.ctx)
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
	ids = domain.OrderedIDs(ids)
	if len(ids) == 0 {
		// SPEC §8.2: always record a daily dead-man digest even when empty.
		return []domain.ID{"fleet"}, nil
	}
	return ids, nil
}

func (c command) sweepEnqueue() error {
	if c.s.cfg.Dispatch == nil {
		return nil
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return err
	}
	if len(dossiers) == 0 {
		return nil
	}
	krs, err := c.tx.KeyResults(c.ctx)
	if err != nil {
		return err
	}
	objectives, err := c.tx.Objectives(c.ctx)
	if err != nil {
		return err
	}
	objPriority := make(map[domain.ID]int, len(objectives))
	for _, o := range objectives {
		objPriority[o.ID] = o.Priority
	}
	krPriority := make(map[domain.ID]int, len(krs))
	for _, kr := range krs {
		if p, ok := objPriority[kr.ObjectiveID]; ok {
			krPriority[kr.ID] = p
		}
	}
	runs, err := c.tx.Runs(c.ctx, nil)
	if err != nil {
		return err
	}
	activeWorker := make(map[domain.ID]bool)
	for _, r := range runs {
		if r.EndedAt == nil && r.DossierID != nil && r.Role == domain.RunWorker && r.ShadowProposalID == nil {
			activeWorker[*r.DossierID] = true
		}
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}

	candidates := slices.Clone(dossiers)
	slices.SortStableFunc(candidates, func(a, b domain.Dossier) int {
		pa, okA := krPriority[a.KRID]
		if !okA {
			pa = math.MaxInt
		}
		pb, okB := krPriority[b.KRID]
		if !okB {
			pb = math.MaxInt
		}
		return cmp.Or(
			cmp.Compare(pa, pb),
			compareOptionalInt(a.Priority, b.Priority),
			cmp.Compare(a.ID, b.ID),
		)
	})

	for _, d := range candidates {
		if d.State == domain.DossierDelivered {
			if _, err := c.reconcileDelivery(d, pools); err != nil {
				return err
			}
			continue
		}
		if !dispatch.WorkerStateReady(d) || activeWorker[d.ID] {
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
		if waitingForAsk(asks) {
			if _, err := c.refreshWait(d); err != nil {
				return err
			}
			continue
		}
		if _, err := c.tryEnqueue(d, domain.RunWorker, nil, domain.RunFromScheduled, pools); err != nil {
			return err
		}
	}
	return nil
}

func compareOptionalInt(a, b *int) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return cmp.Compare(*a, *b)
	}
}

func (c command) parkInactive(dossiers []domain.Dossier) error {
	var policy audit.InactivityPolicy
	if c.s.cfg.Genome != nil || c.s.cfg.Audit != nil {
		var err error
		policy, err = audit.LoadInactivityPolicy(c.ctx, c.tx, dossiers)
		if err != nil {
			return err
		}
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
	for _, d := range dossiers {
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

func (c command) sweepFindingAndProposalExpiry() error {
	if c.s.cfg.Audit != nil {
		if _, err := c.s.cfg.Audit.ExpireFindings(c.ctx, c.tx, c.at); err != nil {
			return err
		}
	}
	if c.s.cfg.Evolution != nil {
		if _, err := c.s.cfg.Evolution.ExpireProposals(c.ctx, c.tx, c.at); err != nil {
			return err
		}
	}
	return nil
}
