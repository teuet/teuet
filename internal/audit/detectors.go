package audit

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type alertKey struct {
	kind domain.AlertKind
	root string
}

// RunDetectors evaluates the SPEC §5.1 deterministic detectors, opening or updating
// root-cause-keyed alerts and auto-resolving detector alerts whose conditions cleared.
func (e *engine) RunDetectors(ctx context.Context, tx store.Tx, waits map[domain.ID]domain.DossierWait, pools []domain.PoolSnapshot, now time.Time) (DetectorResult, error) {
	if err := ctx.Err(); err != nil {
		return DetectorResult{}, err
	}
	if err := e.requireIDs(); err != nil {
		return DetectorResult{}, err
	}
	at := domain.UTC(now)

	dossiers, err := tx.Dossiers(ctx)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read dossiers: %w", err)
	}
	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read runs: %w", err)
	}
	asks, err := tx.Asks(ctx, nil)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read asks: %w", err)
	}
	krs, err := tx.KeyResults(ctx)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read key results: %w", err)
	}
	nodes, err := tx.Nodes(ctx)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read nodes: %w", err)
	}
	if pools == nil {
		pools, err = tx.Pools(ctx, nil)
		if err != nil {
			return DetectorResult{}, fmt.Errorf("audit: read pools: %w", err)
		}
	}

	// Build deterministic lookup indexes.
	dossierByID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		dossierByID[d.ID] = d
	}
	krByID := make(map[domain.ID]domain.KeyResult, len(krs))
	for _, kr := range krs {
		krByID[kr.ID] = kr
	}
	nodeByID := make(map[domain.ID]domain.Node, len(nodes))
	for _, n := range nodes {
		nodeByID[n.ID] = n
	}
	openAsksByDossier := make(map[domain.ID][]domain.Ask)
	for _, a := range asks {
		if a.State != domain.AskOpen {
			continue
		}
		for _, id := range a.DossierIDs {
			openAsksByDossier[id] = append(openAsksByDossier[id], a)
		}
	}
	budget := dispatch.NewBudgetFacts(dossiers, runs, at, "")
	poolWait := make(map[domain.ID]bool)
	for _, pool := range pools {
		poolWait[pool.ID] = broker.ProviderWait(pool, at)
	}
	reached, err := dispatch.ReachedLimits(ctx, tx, runs)
	if err != nil {
		return DetectorResult{}, err
	}
	providerWait := make(map[domain.ID]bool)
	for _, r := range runs {
		if r.EndedAt != nil || r.LeaseEpoch != 0 {
			providerWait[r.ID] = poolWait[r.PoolID]
			continue
		}
		var d *domain.Dossier
		if r.DossierID != nil {
			d = new(dossierByID[*r.DossierID])
		}
		until, err := dispatch.CapacityWait(ctx, tx, d, r, nodes, pools, at)
		if err != nil {
			return DetectorResult{}, err
		}
		providerWait[r.ID] = !until.IsZero()
		if d != nil {
			limit, err := dispatch.LimitHold(ctx, tx, reached, *d, r, nodes, pools, at)
			if err != nil {
				return DetectorResult{}, err
			}
			providerWait[r.ID] = providerWait[r.ID] || limit != nil // held on purpose
		}
	}
	activeExecRun := make(map[domain.ID]bool)
	buildActivity := make(map[domain.ID]*domain.Run)
	coordinatorProviderWait := make(map[domain.ID]bool)
	shardProviderWait := make(map[domain.ID]bool)
	for i, r := range runs {
		if r.EndedAt != nil || r.Kind.In(domain.KindShadow, domain.KindAudit) {
			continue
		}
		coordinatorWait := r.Role == domain.RunCoordinator &&
			(r.LeaseEpoch == 0 || liveRunLease(r, at)) && providerWait[r.ID]
		if r.DossierID == nil {
			if coordinatorWait {
				shardProviderWait[r.ID] = true
			}
			continue
		}
		id := *r.DossierID
		activeExecRun[id] = true
		if r.IntentRev != dossierByID[id].Intent.Rev {
			continue
		}
		if coordinatorWait {
			coordinatorProviderWait[id] = true
		}
		activity := lastRunActivity(r, at)
		if (r.Role == domain.RunWorker || r.Role == domain.RunVerifier) &&
			liveRunLease(r, at) && activity.After(r.WorkStart()) && at.Sub(activity) < RunSilentAfter {
			buildActivity[r.ID] = &runs[i]
		}
	}
	if len(shardProviderWait) > 0 {
		wakes, err := tx.WakeTriggers(ctx, "", false)
		if err != nil {
			return DetectorResult{}, fmt.Errorf("audit: read coordinator wakes: %w", err)
		}
		for _, wake := range wakes {
			d, exists := dossierByID[wake.DossierID]
			if exists && wake.IntentRev == d.Intent.Rev && wake.ConsumedByRunID != nil &&
				shardProviderWait[*wake.ConsumedByRunID] {
				coordinatorProviderWait[d.ID] = true
			}
		}
	}

	progressingBuild := make(map[domain.ID]bool)
	if len(buildActivity) > 0 {
		// The scheduler initializes last_event_at at grant. Only activity after
		// that baseline can postpone a loop alert.
		grants, err := tx.Audit(ctx, store.AuditFilter{
			Kinds:  []domain.EventKind{domain.EventRunLeased},
			Window: domain.TimeRange{From: at.Add(-RunSilentAfter)},
		})
		if err != nil {
			return DetectorResult{}, fmt.Errorf("audit: read recent lease grants: %w", err)
		}
		for _, grant := range grants {
			if r, ok := buildActivity[grant.EntityID]; ok && !r.LastEventAt.After(grant.At) {
				delete(buildActivity, r.ID)
			}
		}
		for _, r := range buildActivity {
			progressingBuild[*r.DossierID] = true
		}
	}

	loopRows, err := tx.Audit(ctx, store.AuditFilter{
		Kinds: []domain.EventKind{domain.EventDossierStateChanged, domain.EventIntentRevised, domain.EventDossierReopened, domain.EventAttemptRecorded},
	})
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read loop history: %w", err)
	}
	rowsByDossier := make(map[domain.ID][]domain.AuditRow)
	conflictsByDossier := make(map[domain.ID][]domain.AuditRow)
	for _, row := range loopRows {
		if row.DossierID == nil {
			continue
		}
		if row.Kind == domain.EventAttemptRecorded {
			if row.Detail.ReasonCode == string(domain.WakeMergeConflict) {
				conflictsByDossier[*row.DossierID] = append(conflictsByDossier[*row.DossierID], row)
			}
		} else {
			rowsByDossier[*row.DossierID] = append(rowsByDossier[*row.DossierID], row)
		}
	}

	// An alert without an addressee goes to the owners of its items (addressAlerts).
	var desired []domain.Alert
	addSpec := func(s domain.Alert) { desired = append(desired, s) }

	orderedDossiers := slices.Clone(dossiers)
	slices.SortFunc(orderedDossiers, func(a, b domain.Dossier) int { return cmp.Compare(a.ID, b.ID) })

	// Track aggregated causes for ready_unrunnable.
	unrunnable := make(map[string]map[domain.ID][]domain.ID)

	for _, d := range orderedDossiers {
		active := !domain.TerminalState(d.State) && d.State != domain.DossierParked
		if active {
			// 1. idle_wait (SPEC §5.1)
			wait := waits[d.ID]
			msg, idle := checkIdleWait(d, wait, openAsksByDossier[d.ID], activeExecRun[d.ID], coordinatorProviderWait[d.ID], at)
			routingBlocked := wait.Detail != nil && dispatch.RoutingRuleBlock(wait.Detail.Token)
			if idle && !routingBlocked {
				addSpec(domain.Alert{
					Kind:         domain.AlertIdleWait,
					RootCauseKey: fmt.Sprintf("idle_wait:%s:%s", wait.WaitingOn, d.ID),
					Addressee:    d.Owner,
					Tier:         domain.InboxP1,
					Message:      msg,
					DossierIDs:   []domain.ID{d.ID},
				})
			}

			// 2. loop (SPEC §5.1). Reassess prior failures once build progress stops.
			if fc, ok := checkLoop(d, conflictsByDossier[d.ID]); ok && !progressingBuild[d.ID] {
				addSpec(domain.Alert{
					Kind:         domain.AlertLoop,
					RootCauseKey: fmt.Sprintf("loop:%s:%s", fc, d.ID),
					Addressee:    d.Owner,
					Tier:         domain.InboxP1,
					Message:      fmt.Sprintf("Dossier %s repeated failure_class %s on consecutive attempts", d.ID, fc),
					DossierIDs:   []domain.ID{d.ID},
				})
			}

			// 2b. loop by repeated returns (SPEC §5.1). It goes to the owner like the loop above.
			tally := domain.TallyDeliveries(rowsByDossier[d.ID])
			for _, rep := range []struct {
				key     string
				returns domain.Returns
				limit   int
				scope   string
			}{
				{fmt.Sprintf("loop:revision-%d:%s", d.Intent.Rev, d.ID), tally.RevisionReturns, LoopRevisionReturns, "under its goal revision"},
				{"loop:deliveries:" + string(d.ID), tally.Returned, LoopItemReturns, "in all"},
			} {
				if rep.returns.Total() >= rep.limit {
					addSpec(domain.Alert{
						Kind:         domain.AlertLoop,
						RootCauseKey: rep.key,
						Addressee:    d.Owner,
						Tier:         domain.InboxP1,
						Message: fmt.Sprintf("Dossier %s was sent back and delivered again %d times %s (rejections: %d, failed checks: %d)",
							d.ID, rep.returns.Total(), rep.scope, rep.returns.Rejections, rep.returns.Checks),
						DossierIDs: []domain.ID{d.ID},
					})
				}
			}

			// 7. ready_unrunnable (SPEC §5.1)
			if routingBlocked {
				addSpec(domain.Alert{
					Kind: domain.AlertReadyUnrunnable, RootCauseKey: "ready_unrunnable:routing:" + string(d.ID),
					Addressee: d.Owner, Tier: domain.InboxP1, Message: wait.Detail.Token, DossierIDs: []domain.ID{d.ID},
				})
			} else if cause := checkReadyUnrunnable(d, wait.WaitingOn, activeExecRun[d.ID], nodes, pools, budget, at); cause != "" {
				if unrunnable[cause] == nil {
					unrunnable[cause] = make(map[domain.ID][]domain.ID)
				}
				unrunnable[cause][d.Owner] = append(unrunnable[cause][d.Owner], d.ID)
			}
		}

		// 3. budget — the dossier's own token/wall caps; cost is observed, never alerted (§10.1).
		if !domain.TerminalState(d.State) {
			if ratio, dim := budget.Dossier(d).Utilization(d.Budget); dim != "" {
				if band, kind, tier, crossed := budgetBand(ratio); crossed {
					scope := "dossier:" + string(d.ID)
					addSpec(domain.Alert{
						Kind:         kind,
						RootCauseKey: BudgetAlertKey(band, scope),
						Addressee:    d.Owner,
						Tier:         tier,
						Message:      fmt.Sprintf("Dossier %s %s budget reached %s%% (%.0f%%)", d.ID, dim, band, ratio*100),
						DossierIDs:   []domain.ID{d.ID},
					})
				}
			}
		}
	}

	// Each owner gets their own items with their own count.
	for cause, byOwner := range unrunnable {
		for owner, ids := range byOwner {
			message := fmt.Sprintf("Ready dossiers unrunnable due to %s (%d affected)", cause, len(ids))
			switch cause {
			case "model_tier":
				message = fmt.Sprintf("No offered model meets the required tier (%d affected)", len(ids))
			case "quota_used_up":
				message = fmt.Sprintf("The quota is used up and no reset time is known (%d affected)", len(ids))
			}
			addSpec(domain.Alert{
				Kind: domain.AlertReadyUnrunnable, RootCauseKey: "ready_unrunnable:" + cause, Addressee: owner, Tier: domain.InboxP1,
				Message:    message,
				DossierIDs: ids,
			})
		}
	}

	// 6. credential_invalid (SPEC §5.1, §8.1): every failing probe raises this except a
	// quota-class failure (broker.IsQuotaClass, shared with circuitAlert so the two never
	// drift onto separate lists of class names), which is a vendor rate limit, not proof the
	// credential itself is dead -- the broker already raises failover for that case. Only
	// pools currently failing need a lookup, and only for the one pool.probe_recorded row
	// that recorded the failing probe, at its LastProbeAt: a later maintenance sweep's or a
	// successful probe's own row (empty reason_code) must never shadow it.
	orderedPools := slices.Clone(pools)
	slices.SortFunc(orderedPools, func(a, b domain.PoolSnapshot) int { return cmp.Compare(a.ID, b.ID) })
	var failingPools []domain.PoolSnapshot
	var earliestProbe time.Time
	for _, p := range orderedPools {
		if p.ProbeOK != nil && !*p.ProbeOK && p.LastProbeAt != nil {
			failingPools = append(failingPools, p)
			if earliestProbe.IsZero() || p.LastProbeAt.Before(earliestProbe) {
				earliestProbe = *p.LastProbeAt
			}
		}
	}
	if len(failingPools) > 0 {
		probeEvents, err := tx.Audit(ctx, store.AuditFilter{
			Kinds:  []domain.EventKind{domain.EventPoolProbeRecorded},
			Window: domain.TimeRange{From: earliestProbe},
		})
		if err != nil {
			return DetectorResult{}, err
		}
		type probeKey struct {
			pool domain.ID
			at   int64
		}
		reasonByProbe := make(map[probeKey]string, len(probeEvents))
		for _, event := range probeEvents {
			reasonByProbe[probeKey{event.EntityID, event.At.UnixNano()}] = event.Detail.ReasonCode
		}
		for _, p := range failingPools {
			reason := reasonByProbe[probeKey{p.ID, p.LastProbeAt.UnixNano()}]
			if !broker.IsQuotaClass(reason) {
				addSpec(CredentialAlert(p.ID, nodeByID[p.NodeID].Owner))
			}
		}
	}

	// 8. dispatch_stall (SPEC §5.1).
	stalledByRole := make(map[string][]domain.ID)
	stalledCount := make(map[string]int)
	workerHolds := map[string]bool{}
	var heldChecks dispatch.HeldChecks
	roundStalls := func(r domain.Run) bool {
		return (r.Role == domain.RunMerge || r.Role == domain.RunVerifier) && r.Kind == domain.KindItem && r.DossierID != nil &&
			r.LeaseEpoch == 0 && r.EndedAt == nil && at.Sub(r.QueuedAt) >= DispatchStallAfter
	}
	var mergeWaits map[domain.ID]bool
	if slices.ContainsFunc(runs, roundStalls) {
		queued := slices.DeleteFunc(slices.Clone(runs), func(r domain.Run) bool { return !roundStalls(r) })
		mergeWaits, err = dispatch.MergeRoundWaits(ctx, tx, queued, dossierByID, at)
		if err != nil {
			return DetectorResult{}, err
		}
	}
	for _, r := range runs {
		if r.LeaseEpoch == 0 && r.EndedAt == nil && r.Kind != domain.KindSample && at.Sub(r.QueuedAt) >= DispatchStallAfter {
			var detail *domain.WaitDetail
			if r.DossierID != nil {
				checkWait, readyAt, err := dispatch.ReviewCheckWait(ctx, tx, dossierByID[*r.DossierID], r)
				if err != nil {
					return DetectorResult{}, err
				}
				if checkWait || !readyAt.IsZero() && at.Sub(readyAt) < DispatchStallAfter {
					continue
				}
				detail = waits[*r.DossierID].Detail
				if detail != nil && dispatch.RoutingRuleBlocksRole(detail.Token, r.Role) {
					continue
				}
			}
			capacityHold := r.Role == domain.RunWorker && dispatch.WorkerCapacityHold(detail)
			if providerWait[r.ID] && !capacityHold {
				continue // idle is not stalled: the run waits on provider capacity
			}
			if r.Role == domain.RunVerifier && r.Kind == domain.KindItem && r.DossierID != nil {
				if heldChecks == nil {
					heldChecks, err = dispatch.ActiveHeldChecks(ctx, tx, runs, at)
					if err != nil {
						return DetectorResult{}, err
					}
				}
				d := dossierByID[*r.DossierID]
				waiting, err := heldChecks.StackWait(ctx, tx, r, d, krByID[d.KRID])
				if err != nil {
					return DetectorResult{}, err
				}
				if waiting {
					continue
				}
			}
			if mergeWaits[r.ID] {
				continue
			}
			// A run that was never leased has no runtime yet; its role says what is stuck.
			role := string(r.Role)
			stalledCount[role]++
			if capacityHold {
				workerHolds[detail.Token] = true
			}
			if r.DossierID != nil {
				stalledByRole[role] = append(stalledByRole[role], *r.DossierID)
			}
		}
	}
	stalledRoles := make([]string, 0, len(stalledCount))
	for role := range stalledCount {
		stalledRoles = append(stalledRoles, role)
	}
	slices.Sort(stalledRoles)
	for _, role := range stalledRoles {
		ids := domain.OrderedIDs(stalledByRole[role])
		message := fmt.Sprintf("Queued %s runs waiting >=%s without a lease (%d run(s))", role, DispatchStallAfter, stalledCount[role])
		if role == string(domain.RunWorker) && len(workerHolds) > 0 {
			message += ". " + strings.Join(slices.Sorted(maps.Keys(workerHolds)), ". ")
		}
		addSpec(domain.Alert{
			Kind:         domain.AlertDispatchStall,
			RootCauseKey: "dispatch_stall:" + role,
			Tier:         domain.InboxP1,
			Message:      message,
			DossierIDs:   ids,
		})
	}

	slowChecks, preMergeRuns, err := mergeCheckAlerts(ctx, tx, orderedDossiers, runs, waits, at)
	if err != nil {
		return DetectorResult{}, err
	}
	desired = append(desired, slowChecks...)

	// 9. run_silent (SPEC §5.1, §8.3): a live lease with no recent activity.
	// An accepted retry window on the assigned pool can explain the silence.
	silentRunsByPool := make(map[domain.ID][]domain.ID)
	silentDossiersByPool := make(map[domain.ID][]domain.ID)
	for _, r := range runs {
		if preMergeRuns[r.ID] || !Silent(r, pools, at) {
			continue
		}
		poolID := cmp.Or(r.PoolID, domain.ID("unknown"))
		silentRunsByPool[poolID] = append(silentRunsByPool[poolID], r.ID)
		if r.DossierID != nil {
			silentDossiersByPool[poolID] = append(silentDossiersByPool[poolID], *r.DossierID)
		}
	}
	silentPools := make([]domain.ID, 0, len(silentRunsByPool))
	for poolID := range silentRunsByPool {
		silentPools = append(silentPools, poolID)
	}
	slices.Sort(silentPools)
	for _, poolID := range silentPools {
		runIDs := domain.OrderedIDs(silentRunsByPool[poolID])
		addSpec(domain.Alert{
			Kind:         domain.AlertRunSilent,
			RootCauseKey: "run_silent:" + string(poolID),
			Tier:         domain.InboxP1,
			Message: fmt.Sprintf("Run(s) %s on pool %s heartbeating with no reported activity for >=%s",
				domain.JoinIDs(runIDs), poolID, RunSilentAfter),
			DossierIDs: domain.OrderedIDs(silentDossiersByPool[poolID]),
		})
	}

	// 10. l3_absent (SPEC §5.1, §7.6, §7.8 K7): an addressee who has ever had an L3 token
	// issued, whose L3 has not authenticated a call for >=L3AbsentAfter, while
	// they have an open P0/P1 Ask addressed to them: their L3 is not picking up work.
	// A live hosted_l3_heartbeats row (HostedL3Present) counts as present
	// too, the same rule the Team view's L3 presence uses. An L3 that was never seen is absent only
	// once the oldest of those Asks has been open that long. A member with no L3 ever configured
	// has nothing to be absent, so it never fires for a single-human ledger. It keys off open
	// Asks, not team_members, so it also fires without a team roster. It always pushes P0 to the
	// owning human; when that addressee is a registered member with a configured deputy (SPEC
	// §7.6), the deputy also gets a P1 copy so they can step in.
	members, err := tx.TeamMembers(ctx)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read team members: %w", err)
	}
	memberByID := make(map[domain.ID]domain.TeamMember, len(members))
	for _, m := range members {
		memberByID[m.ID] = m
	}
	tokens, err := tx.Tokens(ctx, nil)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read tokens: %w", err)
	}
	hasL3Token := make(map[domain.ID]bool)
	for _, tok := range tokens {
		if tok.Principal.Kind == domain.PrincipalL3 {
			hasL3Token[tok.Owner] = true
		}
	}
	l3Heartbeats, err := tx.L3Heartbeats(ctx)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read l3 heartbeats: %w", err)
	}
	hostedHeartbeats, err := tx.HostedL3Heartbeats(ctx)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read hosted l3 heartbeats: %w", err)
	}
	presence := MemberL3Presence(l3Heartbeats, hostedHeartbeats, at)
	waitingDossiers := make(map[domain.ID][]domain.ID)
	waitingSince := make(map[domain.ID]time.Time)
	for _, a := range asks {
		if a.State != domain.AskOpen || (a.Tier != domain.InboxP0 && a.Tier != domain.InboxP1) || a.Addressee == "" {
			continue
		}
		waitingDossiers[a.Addressee] = append(waitingDossiers[a.Addressee], a.DossierIDs...)
		if since, ok := waitingSince[a.Addressee]; !ok || a.OpenedAt.Before(since) {
			waitingSince[a.Addressee] = a.OpenedAt
		}
	}
	addressees := make([]domain.ID, 0, len(waitingDossiers))
	for id := range waitingDossiers {
		addressees = append(addressees, id)
	}
	slices.Sort(addressees)
	for _, addr := range addressees {
		if !hasL3Token[addr] {
			continue
		}
		if !presence[addr].Absent(at, waitingSince[addr]) {
			continue
		}
		ids := domain.OrderedIDs(waitingDossiers[addr])
		addSpec(domain.Alert{
			Kind: domain.AlertL3Absent, RootCauseKey: "l3_absent:" + string(addr),
			Addressee: addr, Tier: domain.InboxP0,
			Message: fmt.Sprintf("%s's L3 has not been seen for >=%s with P0/P1 work waiting: your L3 is not picking up work",
				addr, L3AbsentAfter),
			DossierIDs: ids,
		})
		if m, ok := memberByID[addr]; ok && m.DeputyID != nil {
			addSpec(domain.Alert{
				Kind: domain.AlertL3Absent, RootCauseKey: "l3_absent:" + string(addr) + ":deputy",
				Addressee: *m.DeputyID, Tier: domain.InboxP1,
				Message: fmt.Sprintf("%s's L3 has not been seen for >=%s with P0/P1 work waiting; you are their deputy (SPEC §7.6)",
					addr, L3AbsentAfter),
				DossierIDs: ids,
			})
		}
	}

	// 11. node_lost (SPEC §5.1, §7.8): a node or its host went quiet without draining.
	// Wait through NodeLostGrace for the node or hosted grant to recover.
	nodeHBs, err := tx.NodeHeartbeats(ctx)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read node heartbeats: %w", err)
	}
	nodeHBByID := make(map[domain.ID]domain.NodeHeartbeat, len(nodeHBs))
	for _, hb := range nodeHBs {
		nodeHBByID[hb.NodeID] = hb
	}
	retirements, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}})
	if err != nil {
		return DetectorResult{}, err
	}
	retired := make(map[domain.ID]bool, len(retirements))
	for _, row := range retirements {
		retired[row.EntityID] = true
	}
	orderedNodes := slices.Clone(nodes)
	slices.SortFunc(orderedNodes, func(a, b domain.Node) int { return cmp.Compare(a.ID, b.ID) })
	leases, err := tx.HostedL3Leases(ctx)
	if err != nil {
		return DetectorResult{}, err
	}
	lostHosts := make(map[domain.ID]domain.ID)
	for _, lease := range leases {
		if lease.Mode == domain.L3Hosted && lease.NodeID != "" && at.Sub(lease.ExpiresAt) >= NodeLostGrace {
			lostHosts[lease.NodeID] = lease.MemberID
		}
	}
	for _, n := range orderedNodes {
		if retired[n.ID] {
			continue
		}
		var message string
		if n.LostAt != nil && at.Sub(*n.LostAt) >= NodeLostGrace && !nodeHBByID[n.ID].Draining {
			message = fmt.Sprintf("Node %s lost (no heartbeat) for >=%s", n.ID, NodeLostGrace)
		} else if member := lostHosts[n.ID]; member != "" {
			message = fmt.Sprintf("Hosted supervisor for %s on node %s lost (lease expired) for >=%s", member, n.ID, NodeLostGrace)
		} else {
			continue
		}
		addSpec(domain.Alert{
			Kind:         domain.AlertNodeLost,
			RootCauseKey: "node_lost:" + string(n.ID),
			Addressee:    n.Owner,
			Tier:         domain.InboxP1,
			Message:      message,
		})
	}

	// 12. node_flapping (SPEC §5.1, §8.3): >=NodeFlappingThreshold node.lost events for one
	// node within NodeFlappingWindow, regardless of reason.
	lostEvents, err := tx.Audit(ctx, store.AuditFilter{
		Kinds:  []domain.EventKind{domain.EventNodeLost},
		Window: domain.TimeRange{From: at.Add(-NodeFlappingWindow)},
	})
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read node.lost history: %w", err)
	}
	lostCount := make(map[domain.ID]int, len(lostEvents))
	for _, ev := range lostEvents {
		lostCount[ev.EntityID]++
	}
	for _, n := range orderedNodes {
		if lostCount[n.ID] < NodeFlappingThreshold {
			continue
		}
		addSpec(domain.Alert{
			Kind:         domain.AlertNodeFlapping,
			RootCauseKey: "node_flapping:" + string(n.ID),
			Addressee:    n.Owner,
			Tier:         domain.InboxP1,
			Message:      fmt.Sprintf("Node %s went node.lost %d times in the last %s", n.ID, lostCount[n.ID], NodeFlappingWindow),
		})
	}

	// 13. base_broken (SPEC §5.1, §4.11): packages a verifier receipt of the last
	// BaseBrokenWindow reported as failing on the base commit, one alert per repository.
	reports, err := tx.Audit(ctx, store.AuditFilter{
		Kinds:  []domain.EventKind{domain.EventRunCompleted},
		Window: domain.TimeRange{From: at.Add(-BaseBrokenWindow)},
	})
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read run receipts: %w", err)
	}
	for _, alert := range baseBrokenAlerts(reports, dossierByID, at) {
		addSpec(alert)
	}

	return e.reconcileAlerts(ctx, tx, desired, IsDetectorAlert, at)
}

// baseBrokenAlerts builds one alert per repository from the receipts that reported packages
// broken on the base: it names every package reported within BaseBrokenWindow and goes to the
// owners of the items that reported them.
func baseBrokenAlerts(receipts []domain.AuditRow, dossierByID map[domain.ID]domain.Dossier, at time.Time) []domain.Alert {
	type report struct {
		packages map[string]bool
		dossiers []domain.ID
	}
	byRepo := make(map[domain.ID]*report)
	for _, row := range receipts {
		if row.DossierID == nil || at.Sub(row.At) >= BaseBrokenWindow {
			continue
		}
		d := dossierByID[*row.DossierID]
		broken := map[domain.ID][]string{}
		for _, change := range row.Detail.Changes {
			switch {
			case change.Field == domain.RepoPackagesBrokenOnBaseField:
				_ = json.Unmarshal(change.After, &broken)
			case change.Field == domain.PackagesBrokenOnBaseField && len(d.RepoTargets) == 1:
				var packages []string
				_ = json.Unmarshal(change.After, &packages)
				broken[d.RepoTargets[0].RepoID] = packages
			}
		}
		for repo, packages := range broken {
			if len(packages) == 0 {
				continue
			}
			r := byRepo[repo]
			if r == nil {
				r = &report{packages: map[string]bool{}}
				byRepo[repo] = r
			}
			for _, p := range packages {
				r.packages[p] = true
			}
			r.dossiers = append(r.dossiers, d.ID)
		}
	}
	var alerts []domain.Alert
	for _, repo := range slices.Sorted(maps.Keys(byRepo)) {
		r := byRepo[repo]
		alerts = append(alerts, domain.Alert{
			Kind: domain.AlertBaseBroken, RootCauseKey: "base_broken:" + string(repo),
			Tier: domain.InboxFYI, DossierIDs: domain.OrderedIDs(r.dossiers),
			Message: fmt.Sprintf("Packages failing on the base of repository %s, skipped by scoped verify in the last %s: %s",
				repo, BaseBrokenWindow, strings.Join(slices.Sorted(maps.Keys(r.packages)), ", ")),
		})
	}
	return alerts
}

func (e *engine) reconcileAlerts(ctx context.Context, tx store.Tx, desired []domain.Alert, manages func(domain.Alert) bool, at time.Time) (DetectorResult, error) {
	open := domain.AlertOpen
	existing, err := tx.Alerts(ctx, &open)
	if err != nil {
		return DetectorResult{}, err
	}
	slices.SortFunc(existing, func(a, b domain.Alert) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.RootCauseKey, b.RootCauseKey), cmp.Compare(a.ID, b.ID))
	})
	result := DetectorResult{Opened: []domain.Alert{}, Resolved: []domain.Alert{}}
	if desired, err = addressAlerts(ctx, tx, existing, desired); err != nil {
		return DetectorResult{}, err
	}
	kept := make(map[domain.ID]bool, len(desired))
	for _, next := range desired {
		current := findOpenAlert(existing, next)
		if next.Kind == domain.AlertCredentialInvalid {
			next.DossierIDs = current.DossierIDs
		}
		alert, opened, err := e.writeAlert(ctx, tx, kernelActor, current, next, at, "")
		if err != nil {
			return DetectorResult{}, err
		}
		kept[alert.ID] = true
		if opened {
			result.Opened = append(result.Opened, alert)
		}
	}
	for _, alert := range existing {
		if kept[alert.ID] || !manages(alert) {
			continue
		}
		resolved, _, err := e.writeAlert(ctx, tx, kernelActor, alert, domain.Alert{}, at, "condition_cleared")
		if err != nil {
			return DetectorResult{}, err
		}
		result.Resolved = append(result.Resolved, resolved)
	}
	return result, nil
}

func compareAlertKey(a, b alertKey) int {
	return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.root, b.root))
}

func hasNewID(before, after []domain.ID) bool {
	for _, id := range after {
		if !slices.Contains(before, id) {
			return true
		}
	}
	return false
}

func liveRunLease(r domain.Run, now time.Time) bool {
	return r.EndedAt == nil && r.LeaseEpoch > 0 && r.LeaseExpiresAt != nil && now.Before(*r.LeaseExpiresAt)
}

// Silent reports whether r holds a live lease and showed no activity for RunSilentAfter, unless
// its pool sits in an accepted retry window (SPEC §5.1 run_silent).
func Silent(r domain.Run, pools []domain.PoolSnapshot, at time.Time) bool {
	return liveRunLease(r, at) && at.Sub(lastRunActivity(r, at)) >= RunSilentAfter &&
		!slices.ContainsFunc(pools, func(p domain.PoolSnapshot) bool { return p.ID == r.PoolID && broker.ProviderWait(p, at) })
}

func lastRunActivity(r domain.Run, now time.Time) time.Time {
	base := r.WorkStart()
	if r.LastEventAt != nil && r.LastEventAt.After(base) && !r.LastEventAt.After(now) {
		return *r.LastEventAt
	}
	return base
}

func checkIdleWait(d domain.Dossier, wait domain.DossierWait, openAsks []domain.Ask, hasActiveRun, coordinatorProviderWait bool, now time.Time) (string, bool) {
	switch wait.WaitingOn {
	case domain.WaitNone:
		// General stall guard (SPEC §5.1, dossier goal): a delivered dossier waiting on
		// nothing, with no active or queued run and no open ask, must never idle silently --
		// most often a merge whose fence rejection was never requeued. Any other wait reason
		// (deps, node, quota, budget) still has its own path back to work or is covered by a
		// different detector, so this only ever fires for Delivered.
		if d.State == domain.DossierDelivered && !hasActiveRun && len(openAsks) == 0 &&
			now.Sub(d.LastEventAt) >= IdleDeliveredAfter {
			return fmt.Sprintf("Dossier %s delivered with no queued or active run and no open ask for >=%s", d.ID, IdleDeliveredAfter), true
		}
	case domain.WaitL2:
		if !coordinatorProviderWait && now.Sub(d.LastEventAt) >= IdleWaitL2 {
			return fmt.Sprintf("Dossier %s waiting on L2 with no event for >=%s", d.ID, IdleWaitL2), true
		}
	case domain.WaitL3:
		if now.Sub(d.LastEventAt) >= IdleWaitL3 {
			return fmt.Sprintf("Dossier %s waiting on L3 with no event for >=%s", d.ID, IdleWaitL3), true
		}
	case domain.WaitHuman:
		if a := wait.Ask; a != nil && !now.Before(a.Deadline) {
			return fmt.Sprintf("Dossier %s waiting on human past Ask %s deadline", d.ID, a.ID), true
		}
	}
	return "", false
}

func checkLoop(d domain.Dossier, conflicts []domain.AuditRow) (domain.FailureClass, bool) {
	if len(d.Attempts) < 2 {
		return "", false
	}
	attempts := slices.Clone(d.Attempts)
	slices.SortStableFunc(attempts, func(a, b domain.Attempt) int { return cmp.Compare(a.AttemptNo, b.AttemptNo) })
	prev := attempts[len(attempts)-2]
	last := attempts[len(attempts)-1]
	if prev.FailureClass == nil || last.FailureClass == nil || *prev.FailureClass != *last.FailureClass {
		return "", false
	}
	for _, row := range conflicts {
		for _, change := range row.Detail.Changes {
			if change.Field != "attempts" {
				continue
			}
			var recorded []domain.Attempt
			if json.Unmarshal(change.After, &recorded) == nil && len(recorded) > 0 {
				// The conflict appends one attempt. Its audit row can also contain the earlier attempts.
				n := recorded[len(recorded)-1].AttemptNo
				if n == prev.AttemptNo || n == last.AttemptNo {
					return "", false
				}
			}
		}
	}
	return *last.FailureClass, true
}

// budgetBand maps a token/wall cap ratio to its visibility band. The 100% band is still a
// warning: the dispatch gate is what holds the dossier back (SPEC §5.1, §10.1).
func budgetBand(ratio float64) (band string, kind domain.AlertKind, tier domain.InboxTier, crossed bool) {
	switch {
	case ratio >= 1.00:
		return "100", domain.AlertBudgetWarning, domain.InboxP1, true
	case ratio >= 0.85:
		return "85", domain.AlertBudgetWarning, domain.InboxP1, true
	case ratio >= 0.70:
		return "70", domain.AlertBudgetWarning, domain.InboxP1, true
	default:
		return "", "", "", false
	}
}

// checkReadyUnrunnable returns the concrete cause string when a ready dossier has waited
// >= ReadyUnrunnableAfter with no eligible node/pool arm, or "" if runnable / not ready (SPEC §5.1).
func checkReadyUnrunnable(
	d domain.Dossier,
	on domain.WaitingOn,
	hasActiveRun bool,
	nodes []domain.Node,
	pools []domain.PoolSnapshot,
	budget dispatch.BudgetFacts,
	now time.Time,
) string {
	switch on {
	case domain.WaitHuman, domain.WaitDeps, domain.WaitExternal, domain.WaitL2, domain.WaitL3:
		return ""
	}
	if !dispatch.WorkerStateReady(d) || hasActiveRun || now.Sub(d.LastEventAt) < ReadyUnrunnableAfter {
		return ""
	}
	switch dispatch.WorkerEligibility(d, nodes, pools, budget, now) {
	case dispatch.RejectDataPolicy:
		return "data_policy"
	case dispatch.RejectNoPool, dispatch.RejectDeclaration:
		return "declaration_mismatch"
	case dispatch.RejectCapabilities:
		return "missing_capability"
	case dispatch.RejectQuota:
		return "quota_used_up"
	case dispatch.RejectModelTier:
		return "model_tier"
	case dispatch.RejectBudget:
		return "budget_tier"
	default:
		return ""
	}
}
