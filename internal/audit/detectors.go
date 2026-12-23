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

// RunDetectors evaluates all ten SPEC §5.1 deterministic detectors, opening or updating
// root-cause-keyed alerts and auto-resolving detector alerts whose conditions cleared.
func (e *engine) RunDetectors(ctx context.Context, tx store.Tx, pools []domain.PoolSnapshot, now time.Time, awaitingApproval func(domain.Dossier, []domain.Ask) (bool, error)) (DetectorResult, error) {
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
	inactivity, err := LoadInactivityPolicy(ctx, tx, dossiers)
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read inactivity policy: %w", err)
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
		if r.EndedAt != nil || r.ShadowProposalID != nil || r.Role == domain.RunAuditor {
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

	deliveryRows, err := tx.Audit(ctx, store.AuditFilter{
		Kinds: []domain.EventKind{domain.EventDossierStateChanged, domain.EventIntentRevised, domain.EventDossierReopened, domain.EventReworkDecided},
	})
	if err != nil {
		return DetectorResult{}, fmt.Errorf("audit: read deliveries: %w", err)
	}
	rowsByDossier := make(map[domain.ID][]domain.AuditRow)
	for _, row := range deliveryRows {
		if row.DossierID != nil {
			rowsByDossier[*row.DossierID] = append(rowsByDossier[*row.DossierID], row)
		}
	}

	desired := make(map[alertKey]domain.Alert)
	addSpec := func(s domain.Alert) {
		desired[detectorKey(s)] = s
	}

	orderedDossiers := slices.Clone(dossiers)
	slices.SortFunc(orderedDossiers, func(a, b domain.Dossier) int { return cmp.Compare(a.ID, b.ID) })

	// Track aggregated causes for ready_unrunnable.
	unrunnable := make(map[string]map[domain.ID][]domain.ID)

	for _, d := range orderedDossiers {
		active := !domain.TerminalState(d.State) && d.State != domain.DossierParked
		// A delivered item that waits outside without an unknown dependency waits for an external
		// change (SPEC §4.10). People decide when that ends; its deadline is a question of L0.
		external := d.State == domain.DossierDelivered && d.WaitingOn == domain.WaitExternal &&
			!slices.ContainsFunc(d.DependsOn, func(id domain.ID) bool { return dossierByID[id].ID == "" })
		if active {
			// 1. idle_wait (SPEC §5.1)
			openAsks := openAsksByDossier[d.ID]
			msg, idle := checkIdleWait(d, openAsks, activeExecRun[d.ID], coordinatorProviderWait[d.ID], at)
			if idle && d.State == domain.DossierDelivered && d.WaitingOn == domain.WaitHuman && len(openAsks) == 0 && awaitingApproval != nil {
				pending, err := awaitingApproval(d, asks)
				if err != nil {
					return DetectorResult{}, err
				}
				idle = !pending
			}
			if idle {
				addSpec(domain.Alert{
					Kind:         domain.AlertIdleWait,
					RootCauseKey: fmt.Sprintf("idle_wait:%s:%s", d.WaitingOn, d.ID),
					Addressee:    d.Owner,
					Tier:         domain.InboxP1,
					Message:      msg,
					DossierIDs:   []domain.ID{d.ID},
				})
			}

			// 2. loop (SPEC §5.1). Reassess prior failures once build progress stops.
			if fc, ok := checkLoop(d); ok && !progressingBuild[d.ID] {
				addSpec(domain.Alert{
					Kind:         domain.AlertLoop,
					RootCauseKey: fmt.Sprintf("loop:%s:%s", fc, d.ID),
					Addressee:    d.Owner,
					Tier:         domain.InboxP1,
					Message:      fmt.Sprintf("Dossier %s repeated failure_class %s on consecutive attempts", d.ID, fc),
					DossierIDs:   []domain.ID{d.ID},
				})
			}

			// 2b. loop by repeated deliveries (SPEC §5.1): the fourth delivery under one goal
			// revision, or the sixth of the item. It goes to the owner like the loop above.
			tally := domain.TallyDeliveries(rowsByDossier[d.ID])
			for _, rep := range []struct {
				key  string
				hit  bool
				what string
			}{
				{fmt.Sprintf("loop:revision-%d:%s", d.Intent.Rev, d.ID), tally.InRevision >= LoopRevisionDeliveries, "its goal revision"},
				{"loop:deliveries:" + string(d.ID), tally.Deliveries >= LoopItemDeliveries, "the item"},
			} {
				if rep.hit {
					addSpec(domain.Alert{
						Kind:         domain.AlertLoop,
						RootCauseKey: rep.key,
						Addressee:    d.Owner,
						Tier:         domain.InboxP1,
						Message:      fmt.Sprintf("Dossier %s was delivered %d times (%d under %s)", d.ID, tally.Deliveries, tally.InRevision, rep.what),
						DossierIDs:   []domain.ID{d.ID},
					})
				}
			}

			// 4. delivered_unconfirmed (SPEC §5.1)
			if d.State == domain.DossierDelivered && !external {
				deliveredAt := d.LastEventAt
				if d.Delivery != nil && !d.Delivery.DeliveredAt.IsZero() {
					deliveredAt = d.Delivery.DeliveredAt
				}
				if at.Sub(deliveredAt) > DeliveredUnconfirmedAfter {
					addSpec(domain.Alert{
						Kind:         domain.AlertDeliveredUnconfirmed,
						RootCauseKey: "delivered_unconfirmed:" + string(d.ID),
						Addressee:    d.Owner,
						Tier:         domain.InboxP1,
						Message:      fmt.Sprintf("Dossier %s delivered for more than %s without confirmation", d.ID, DeliveredUnconfirmedAfter),
						DossierIDs:   []domain.ID{d.ID},
					})
				}
			}

			// 5. zombie (SPEC §3.3, §5.1)
			if deadline, ok := inactivity.InactivityDeadline(d, dossierByID, len(openAsksByDossier[d.ID]) > 0 || external); ok &&
				!at.Before(laterTime(d.LastEventAt, deadline.Add(-ZombieLeadTime))) {
				addSpec(domain.Alert{
					Kind:         domain.AlertZombie,
					RootCauseKey: "zombie:" + string(d.ID),
					Addressee:    d.Owner,
					Tier:         domain.InboxFYI,
					Message:      fmt.Sprintf("Dossier %s approaching inactivity auto-park (%dd threshold)", d.ID, inactivity.Days(d)),
					DossierIDs:   []domain.ID{d.ID},
				})
			}

			// 7. ready_unrunnable (SPEC §5.1)
			if cause := checkReadyUnrunnable(d, dossierByID, krByID, openAsksByDossier[d.ID], activeExecRun[d.ID], nodes, pools, budget, at); cause != "" {
				if unrunnable[cause] == nil {
					unrunnable[cause] = make(map[domain.ID][]domain.ID)
				}
				owner := normalizeAddressee(d.Owner)
				unrunnable[cause][owner] = append(unrunnable[cause][owner], d.ID)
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

	// Keep each recipient's affected dossiers in their own inbox item.
	for cause, byOwner := range unrunnable {
		owners := make([]domain.ID, 0, len(byOwner))
		for owner := range byOwner {
			owners = append(owners, owner)
		}
		slices.Sort(owners)
		for i, owner := range owners {
			root := "ready_unrunnable:" + cause
			if i > 0 {
				root += ":" + string(owner)
			}
			ids := byOwner[owner]
			message := fmt.Sprintf("Ready dossiers unrunnable due to %s (%d affected)", cause, len(ids))
			switch cause {
			case "model_tier":
				message = fmt.Sprintf("No offered model meets the required tier (%d affected)", len(ids))
			case "quota_used_up":
				message = fmt.Sprintf("The quota is used up and no reset time is known (%d affected)", len(ids))
			}
			addSpec(domain.Alert{
				Kind: domain.AlertReadyUnrunnable, RootCauseKey: root, Addressee: owner, Tier: domain.InboxP1,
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
	stalledOwners := make(map[string][]domain.ID)
	for _, r := range runs {
		if r.LeaseEpoch == 0 && r.EndedAt == nil && !r.SampleReview() && at.Sub(r.QueuedAt) >= DispatchStallAfter {
			if providerWait[r.ID] {
				continue // idle is not stalled: the run waits on provider capacity
			}
			// A run that was never leased has no runtime yet; its role says what is stuck.
			role := string(r.Role)
			stalledCount[role]++
			if r.DossierID != nil {
				stalledByRole[role] = append(stalledByRole[role], *r.DossierID)
				if d, ok := dossierByID[*r.DossierID]; ok && d.Owner != "" {
					stalledOwners[role] = append(stalledOwners[role], d.Owner)
				}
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
		owners := domain.OrderedIDs(stalledOwners[role])
		var addr domain.ID
		if len(owners) > 0 {
			addr = owners[0]
		}
		addSpec(domain.Alert{
			Kind:         domain.AlertDispatchStall,
			RootCauseKey: "dispatch_stall:" + role,
			Addressee:    addr,
			Tier:         domain.InboxP1,
			Message:      fmt.Sprintf("Queued %s runs waiting >=%s without a lease (%d run(s))", role, DispatchStallAfter, stalledCount[role]),
			DossierIDs:   ids,
		})
	}

	// 9. run_silent (SPEC §5.1, §8.3): a live lease with no recent runtime event.
	// An accepted retry window on the assigned pool can explain the silence.
	silentRunsByPool := make(map[domain.ID][]domain.ID)
	silentDossiersByPool := make(map[domain.ID][]domain.ID)
	silentOwnersByPool := make(map[domain.ID][]domain.ID)
	for _, r := range runs {
		if !Silent(r, pools, at) {
			continue
		}
		poolID := cmp.Or(r.PoolID, domain.ID("unknown"))
		silentRunsByPool[poolID] = append(silentRunsByPool[poolID], r.ID)
		if r.DossierID != nil {
			silentDossiersByPool[poolID] = append(silentDossiersByPool[poolID], *r.DossierID)
			if d, ok := dossierByID[*r.DossierID]; ok && d.Owner != "" {
				silentOwnersByPool[poolID] = append(silentOwnersByPool[poolID], d.Owner)
			}
		}
	}
	silentPools := make([]domain.ID, 0, len(silentRunsByPool))
	for poolID := range silentRunsByPool {
		silentPools = append(silentPools, poolID)
	}
	slices.Sort(silentPools)
	for _, poolID := range silentPools {
		runIDs := domain.OrderedIDs(silentRunsByPool[poolID])
		owners := domain.OrderedIDs(silentOwnersByPool[poolID])
		var addr domain.ID
		if len(owners) > 0 {
			addr = owners[0]
		}
		addSpec(domain.Alert{
			Kind:         domain.AlertRunSilent,
			RootCauseKey: "run_silent:" + string(poolID),
			Addressee:    addr,
			Tier:         domain.InboxP1,
			Message: fmt.Sprintf("Run(s) %s on pool %s heartbeating with no runtime event for >=%s",
				domain.JoinIDs(runIDs), poolID, RunSilentAfter),
			DossierIDs: domain.OrderedIDs(silentDossiersByPool[poolID]),
		})
	}

	// 10. l3_absent (SPEC §5.1, §7.6, §8.3 K7): an addressee who has ever had an L3 principal
	// issued, whose L3s (any headless L3 included, aggregated by owner since either one picking
	// up work resolves the condition) have not authenticated a call for >=L3AbsentAfter, while
	// they have an open P0/P1 Ask addressed to them: their L3 is not picking up work. A hosted
	// L3 authenticates with the same human token as the member's own interactive L3, so it never
	// writes l3_heartbeats; a live hosted_l3_heartbeats row (HostedL3Present) counts as present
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

	// 11. node_lost (SPEC §5.1, §8.3, §9.3): a node that has sat node.lost for
	// >=NodeLostGrace. A drained node's own final heartbeat (reason "drained", read off its
	// last recorded heartbeat row, which stops changing once the node goes quiet) never
	// raises this, so a rolling restart (drain -> exit -> new instance) never pages.
	// Resolves on node.recovered (node.LostAt clears, so this drops out of desired).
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
	for _, n := range orderedNodes {
		if retired[n.ID] || n.LostAt == nil || at.Sub(*n.LostAt) < NodeLostGrace {
			continue
		}
		if hb, ok := nodeHBByID[n.ID]; ok && hb.Draining {
			continue
		}
		addSpec(domain.Alert{
			Kind:         domain.AlertNodeLost,
			RootCauseKey: "node_lost:" + string(n.ID),
			Addressee:    n.Owner,
			Tier:         domain.InboxP1,
			Message:      fmt.Sprintf("Node %s lost (no heartbeat) for >=%s", n.ID, NodeLostGrace),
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
// owner of the item whose receipt came last.
func baseBrokenAlerts(receipts []domain.AuditRow, dossierByID map[domain.ID]domain.Dossier, at time.Time) []domain.Alert {
	type report struct {
		packages map[string]bool
		owner    domain.ID
		latest   domain.AuditRow
		dossiers []domain.ID
	}
	byRepo := make(map[domain.ID]*report)
	for _, row := range receipts {
		var packages []string
		for _, change := range row.Detail.Changes {
			if change.Field == domain.PackagesBrokenOnBaseField {
				_ = json.Unmarshal(change.After, &packages)
			}
		}
		if len(packages) == 0 || row.DossierID == nil || at.Sub(row.At) >= BaseBrokenWindow {
			continue
		}
		d := dossierByID[*row.DossierID]
		if len(d.RepoTargets) != 1 || d.Owner == "" {
			continue
		}
		repo := d.RepoTargets[0].RepoID
		r := byRepo[repo]
		if r == nil {
			r = &report{packages: map[string]bool{}}
			byRepo[repo] = r
		}
		for _, p := range packages {
			r.packages[p] = true
		}
		r.dossiers = append(r.dossiers, d.ID)
		if r.latest.EventID == "" || row.At.After(r.latest.At) || (row.At.Equal(r.latest.At) && row.EventID > r.latest.EventID) {
			r.latest, r.owner = row, d.Owner
		}
	}
	var alerts []domain.Alert
	for _, repo := range slices.Sorted(maps.Keys(byRepo)) {
		r := byRepo[repo]
		alerts = append(alerts, domain.Alert{
			Kind: domain.AlertBaseBroken, RootCauseKey: "base_broken:" + string(repo),
			Addressee: r.owner, Tier: domain.InboxFYI, DossierIDs: domain.OrderedIDs(r.dossiers),
			Message: fmt.Sprintf("Packages failing on the base of repository %s, skipped by scoped verify in the last %s: %s",
				repo, BaseBrokenWindow, strings.Join(slices.Sorted(maps.Keys(r.packages)), ", ")),
		})
	}
	return alerts
}

func (e *engine) reconcileAlerts(ctx context.Context, tx store.Tx, desired map[alertKey]domain.Alert, manages func(domain.Alert) bool, at time.Time) (DetectorResult, error) {
	open := domain.AlertOpen
	existing, err := tx.Alerts(ctx, &open)
	if err != nil {
		return DetectorResult{}, err
	}
	slices.SortFunc(existing, func(a, b domain.Alert) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.RootCauseKey, b.RootCauseKey), cmp.Compare(a.ID, b.ID))
	})
	result := DetectorResult{Opened: []domain.Alert{}, Resolved: []domain.Alert{}}
	keys := make([]alertKey, 0, len(desired))
	for key := range desired {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, compareAlertKey)
	kept := make(map[domain.ID]bool, len(keys))
	for _, key := range keys {
		next := desired[key]
		if next.Kind == domain.AlertReadyUnrunnable {
			next.RootCauseKey = readyAlertRoot(existing, next)
		}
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

// Retain the original cause key for its recipient across changes in membership.
func readyAlertRoot(existing []domain.Alert, next domain.Alert) string {
	const prefix = "ready_unrunnable:"
	cause, _, _ := strings.Cut(strings.TrimPrefix(next.RootCauseKey, prefix), ":")
	base := prefix + cause
	qualified := base + ":" + string(next.Addressee)
	for _, alert := range existing {
		if alert.Kind != next.Kind {
			continue
		}
		switch alert.RootCauseKey {
		case qualified:
			return qualified
		case base:
			if alert.Addressee == next.Addressee {
				return base
			}
			return qualified
		}
	}
	return next.RootCauseKey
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

func checkIdleWait(d domain.Dossier, openAsks []domain.Ask, hasActiveRun, coordinatorProviderWait bool, now time.Time) (string, bool) {
	switch d.WaitingOn {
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
		if len(openAsks) == 0 {
			return fmt.Sprintf("Dossier %s waiting on human without an open Ask", d.ID), true
		}
		for _, a := range openAsks {
			if !now.Before(a.Deadline) {
				return fmt.Sprintf("Dossier %s waiting on human past Ask %s deadline", d.ID, a.ID), true
			}
		}
	}
	return "", false
}

func checkLoop(d domain.Dossier) (domain.FailureClass, bool) {
	if len(d.Attempts) < 2 {
		return "", false
	}
	attempts := slices.Clone(d.Attempts)
	slices.SortStableFunc(attempts, func(a, b domain.Attempt) int { return cmp.Compare(a.AttemptNo, b.AttemptNo) })
	prev := attempts[len(attempts)-2]
	last := attempts[len(attempts)-1]
	if prev.FailureClass == nil || last.FailureClass == nil {
		return "", false
	}
	if *prev.FailureClass == *last.FailureClass {
		return *last.FailureClass, true
	}
	return "", false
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
	dossierByID map[domain.ID]domain.Dossier,
	krByID map[domain.ID]domain.KeyResult,
	openAsks []domain.Ask,
	hasActiveRun bool,
	nodes []domain.Node,
	pools []domain.PoolSnapshot,
	budget dispatch.BudgetFacts,
	now time.Time,
) string {
	if !dispatch.WorkerStateReady(d) || d.WaitingOn == domain.WaitHuman {
		return ""
	}
	if hasActiveRun || len(openAsks) > 0 {
		return ""
	}
	for _, depID := range d.DependsOn {
		dep, ok := dossierByID[depID]
		if !ok || dep.State != domain.DossierConfirmed {
			return ""
		}
	}
	if d.KRID != "" {
		if kr, ok := krByID[d.KRID]; ok && kr.Paused {
			return ""
		}
	}
	if now.Sub(d.LastEventAt) < ReadyUnrunnableAfter {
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
