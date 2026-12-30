package audit

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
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
func (e *engine) RunDetectors(ctx context.Context, tx store.Tx, waits, runWaits map[domain.ID]domain.DossierWait, pools []domain.PoolSnapshot, now time.Time) (DetectorResult, error) {
	if err := ctx.Err(); err != nil {
		return DetectorResult{}, err
	}
	if err := e.requireIDs(); err != nil {
		return DetectorResult{}, err
	}
	s := detectorSweep{at: domain.UTC(now), waits: waits, runWaits: runWaits, pools: pools}
	if err := s.readFacts(ctx, tx); err != nil {
		return DetectorResult{}, err
	}
	for _, detect := range []func(context.Context, store.Tx) error{
		s.detectIdleWait,
		s.detectLoop,
		s.detectReadyUnrunnable,
		s.detectBudget,
		s.detectCredentials,
		s.detectDispatchStall,
		s.detectMergeChecksAndSilence,
		s.detectL3Absent,
		s.detectNodeLost,
		s.detectNodeFlapping,
		s.detectBaseBroken,
	} {
		if err := detect(ctx, tx); err != nil {
			return DetectorResult{}, err
		}
	}
	desired := slices.Concat(append(s.itemAlerts, s.alerts)...)
	return e.reconcileAlerts(ctx, tx, desired, IsDetectorAlert, s.at)
}

type detectorSweep struct {
	at                          time.Time
	waits, runWaits             map[domain.ID]domain.DossierWait
	dossiers                    []domain.Dossier
	runs                        []domain.Run
	asks                        []domain.Ask
	nodes, orderedNodes         []domain.Node
	pools                       []domain.PoolSnapshot
	dossierByID                 map[domain.ID]domain.Dossier
	providerWait, activeExecRun map[domain.ID]bool
	budget                      dispatch.BudgetFacts

	// Preserve dossier-first order for recipient lookup in addressAlerts.
	itemAlerts [][]domain.Alert
	alerts     []domain.Alert
}

func (s *detectorSweep) readFacts(ctx context.Context, tx store.Tx) error {
	dossiers, err := tx.Dossiers(ctx)
	if err != nil {
		return fmt.Errorf("audit: read dossiers: %w", err)
	}
	s.runs, err = tx.Runs(ctx, nil)
	if err != nil {
		return fmt.Errorf("audit: read runs: %w", err)
	}
	s.asks, err = tx.Asks(ctx, nil)
	if err != nil {
		return fmt.Errorf("audit: read asks: %w", err)
	}
	s.nodes, err = tx.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("audit: read nodes: %w", err)
	}
	if s.pools == nil {
		s.pools, err = tx.Pools(ctx, nil)
		if err != nil {
			return fmt.Errorf("audit: read pools: %w", err)
		}
	}
	s.dossierByID = make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		s.dossierByID[d.ID] = d
	}
	s.budget = dispatch.NewBudgetFacts(dossiers, s.runs, s.at, "")
	poolWait := make(map[domain.ID]bool)
	for _, pool := range s.pools {
		poolWait[pool.ID] = broker.ProviderWait(pool, s.at)
	}
	reached, err := dispatch.ReachedLimits(ctx, tx, s.runs)
	if err != nil {
		return err
	}
	s.providerWait = make(map[domain.ID]bool)
	s.activeExecRun = make(map[domain.ID]bool)
	for _, r := range s.runs {
		if r.DossierID != nil && r.EndedAt == nil && !r.Kind.In(domain.KindShadow, domain.KindAudit) {
			s.activeExecRun[*r.DossierID] = true
		}
		if r.EndedAt != nil || r.LeaseEpoch != 0 {
			s.providerWait[r.ID] = poolWait[r.PoolID]
			continue
		}
		var d *domain.Dossier
		if r.DossierID != nil {
			d = new(s.dossierByID[*r.DossierID])
		}
		until, err := dispatch.CapacityWait(ctx, tx, d, r, s.nodes, s.pools, s.at)
		if err != nil {
			return err
		}
		s.providerWait[r.ID] = !until.IsZero()
		if d != nil {
			limit, err := dispatch.LimitHold(ctx, tx, reached, *d, r, s.nodes, s.pools, s.at)
			if err != nil {
				return err
			}
			s.providerWait[r.ID] = s.providerWait[r.ID] || limit != nil // held on purpose
		}
	}

	s.dossiers = slices.Clone(dossiers)
	slices.SortFunc(s.dossiers, func(a, b domain.Dossier) int { return cmp.Compare(a.ID, b.ID) })
	s.orderedNodes = slices.Clone(s.nodes)
	slices.SortFunc(s.orderedNodes, func(a, b domain.Node) int { return cmp.Compare(a.ID, b.ID) })
	s.itemAlerts = make([][]domain.Alert, len(dossiers), len(dossiers)+1)
	return nil
}

func (s *detectorSweep) add(alert domain.Alert) {
	s.alerts = append(s.alerts, alert)
}

func (s *detectorSweep) addItem(i int, kind domain.AlertKind, key, message string) {
	d := s.dossiers[i]
	s.itemAlerts[i] = append(s.itemAlerts[i], domain.Alert{
		Kind: kind, RootCauseKey: key, Addressee: d.Owner, Tier: domain.InboxP1,
		Message: message, DossierIDs: []domain.ID{d.ID},
	})
}

func activeItem(d domain.Dossier) bool {
	return !domain.TerminalState(d.State) && d.State != domain.DossierParked
}

func routingBlocked(wait domain.DossierWait) bool {
	return wait.Detail != nil && dispatch.RoutingRuleBlock(wait.Detail.Token)
}

func (s *detectorSweep) detectIdleWait(context.Context, store.Tx) error {
	for i, d := range s.dossiers {
		wait := s.waits[d.ID]
		if wait.Overdue(s.at) {
			reason := string(wait.WaitingOn)
			if wait.Detail != nil {
				reason = wait.Detail.Token
			}
			s.addItem(i, domain.AlertIdleWait, fmt.Sprintf("idle_wait:%s:%s", wait.WaitingOn, d.ID),
				fmt.Sprintf("Dossier %s has waited past %s for %s", d.ID, wait.Until.Format(time.RFC3339), reason))
		}
	}
	return nil
}

func (s *detectorSweep) detectLoop(ctx context.Context, tx store.Tx) error {
	at := s.at
	buildActivity := make(map[domain.ID]*domain.Run)
	for i, r := range s.runs {
		if r.DossierID == nil || r.Kind.In(domain.KindShadow, domain.KindAudit) ||
			r.IntentRev != s.dossierByID[*r.DossierID].Intent.Rev ||
			(r.Role != domain.RunWorker && r.Role != domain.RunVerifier) || !liveRunLease(r, at) {
			continue
		}
		activity := lastRunActivity(r, at)
		if activity.After(r.WorkStart()) && at.Sub(activity) < RunSilentAfter {
			buildActivity[r.ID] = &s.runs[i]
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
			return fmt.Errorf("audit: read recent lease grants: %w", err)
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

	var active []domain.ID
	for _, d := range s.dossiers {
		if activeItem(d) {
			active = append(active, d.ID)
		}
	}
	if len(active) == 0 {
		return nil
	}
	loopRows, err := tx.Audit(ctx, store.AuditFilter{
		DossierIDs: active,
		Kinds:      []domain.EventKind{domain.EventDossierStateChanged, domain.EventIntentRevised, domain.EventDossierReopened, domain.EventAttemptRecorded},
	})
	if err != nil {
		return fmt.Errorf("audit: read loop history: %w", err)
	}
	rowsByDossier := make(map[domain.ID][]domain.AuditRow)
	for _, row := range loopRows {
		if row.DossierID != nil {
			rowsByDossier[*row.DossierID] = append(rowsByDossier[*row.DossierID], row)
		}
	}

	for i, d := range s.dossiers {
		if !activeItem(d) {
			continue
		}
		// Reassess prior failures once build progress stops.
		if fc, ok := checkLoop(d, rowsByDossier[d.ID]); ok && !progressingBuild[d.ID] {
			s.addItem(i, domain.AlertLoop, fmt.Sprintf("loop:%s:%s", fc, d.ID),
				fmt.Sprintf("Dossier %s repeated failure_class %s on consecutive attempts", d.ID, fc))
		}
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
				s.addItem(i, domain.AlertLoop, rep.key,
					fmt.Sprintf("Dossier %s was sent back and delivered again %d times %s (rejections: %d, failed checks: %d)",
						d.ID, rep.returns.Total(), rep.scope, rep.returns.Rejections, rep.returns.Checks))
			}
		}
	}
	return nil
}

func (s *detectorSweep) detectReadyUnrunnable(context.Context, store.Tx) error {
	unrunnable := make(map[string]map[domain.ID][]domain.ID)
	for i, d := range s.dossiers {
		if !activeItem(d) {
			continue
		}
		wait := s.waits[d.ID]
		if wait.WaitingOn == domain.WaitQuota && wait.SharedWait(d) != "" || wait.StoppedNode(d, s.nodes) != "" {
			continue
		}
		if routingBlocked(wait) {
			s.addItem(i, domain.AlertReadyUnrunnable, "ready_unrunnable:routing:"+string(d.ID), wait.Detail.Token)
		} else if cause := s.unrunnableCause(d, wait.WaitingOn); cause != "" {
			if unrunnable[cause] == nil {
				unrunnable[cause] = make(map[domain.ID][]domain.ID)
			}
			unrunnable[cause][d.Owner] = append(unrunnable[cause][d.Owner], d.ID)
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
			s.add(domain.Alert{
				Kind: domain.AlertReadyUnrunnable, RootCauseKey: "ready_unrunnable:" + cause, Addressee: owner, Tier: domain.InboxP1,
				Message:    message,
				DossierIDs: ids,
			})
		}
	}
	return nil
}

func (s *detectorSweep) detectBudget(context.Context, store.Tx) error {
	for i, d := range s.dossiers {
		if domain.TerminalState(d.State) {
			continue
		}
		ratio, dim := s.budget.Dossier(d).Utilization(d.Budget)
		if band := budgetBand(ratio); dim != "" && band != "" {
			s.addItem(i, domain.AlertBudgetWarning, BudgetAlertKey(band, "dossier:"+string(d.ID)),
				fmt.Sprintf("Dossier %s %s budget reached %s%% (%.0f%%)", d.ID, dim, band, ratio*100))
		}
	}
	return nil
}

func (s *detectorSweep) detectCredentials(ctx context.Context, tx store.Tx) error {
	// Look up the exact failed probe, since later sweeps can record a different reason.
	orderedPools := slices.Clone(s.pools)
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
			return err
		}
		type probeKey struct {
			pool domain.ID
			at   int64
		}
		reasonByProbe := make(map[probeKey]string, len(probeEvents))
		for _, event := range probeEvents {
			reasonByProbe[probeKey{event.EntityID, event.At.UnixNano()}] = event.Detail.ReasonCode
		}
		nodeByID := make(map[domain.ID]domain.Node, len(s.nodes))
		for _, n := range s.nodes {
			nodeByID[n.ID] = n
		}
		for _, p := range failingPools {
			reason := reasonByProbe[probeKey{p.ID, p.LastProbeAt.UnixNano()}]
			if !broker.IsQuotaClass(reason) {
				s.add(CredentialAlert(p.ID, nodeByID[p.NodeID].Owner))
			}
		}
	}
	return nil
}

// A check can wait its turn on a working node. The scheduler leaves a
// runnable run out of its wait map and names the cause when it cannot run.
func (s *detectorSweep) checkTier(r domain.Run) domain.InboxTier {
	if liveRunLease(r, s.at) {
		return domain.InboxFYI
	}
	if r.LeaseEpoch == 0 && s.runWaits != nil {
		wait, blocked := s.runWaits[r.ID]
		if !blocked || wait.BehindLiveRun || wait.Detail.MergeBusy() || wait.WaitingOn == domain.WaitQuota ||
			wait.LeaseCause == domain.WaitQueueTurn || wait.LeaseCause == domain.WaitEarlierRun ||
			wait.LeaseCause == domain.WaitCheckPlace {
			return domain.InboxFYI
		}
	}
	return domain.InboxP1
}

func (s *detectorSweep) detectDispatchStall(ctx context.Context, tx store.Tx) error {
	at := s.at
	type stall struct {
		alert domain.Alert
		role  domain.RunRole
		count int
	}
	stalled := map[string]stall{}
	for _, r := range s.runs {
		if r.LeaseEpoch != 0 || r.EndedAt != nil || r.Kind == domain.KindSample || at.Sub(r.QueuedAt) < DispatchStallAfter ||
			s.runWaits[r.ID].BehindLiveRun || s.providerWait[r.ID] {
			continue
		}
		tier := domain.InboxP1
		if r.DossierID != nil {
			wait, d := s.waits[*r.DossierID], s.dossierByID[*r.DossierID]
			if wait.WaitingOn != domain.WaitNode && wait.SharedWait(d) != "" && wait.Detail.Shared == "" {
				continue
			}
			if wait.Detail != nil && dispatch.RoutingRuleBlocksRole(wait.Detail.Token, r.Role) {
				continue
			}
			if r.Role == domain.RunVerifier || r.Role == domain.RunMerge {
				tier = s.checkTier(r)
			}
		}
		root := "dispatch_stall:" + string(r.Role)
		if tier == domain.InboxFYI {
			root += ":waiting"
		}
		group := stalled[root]
		group.role, group.count = r.Role, group.count+1
		group.alert.Kind, group.alert.Tier, group.alert.RootCauseKey = domain.AlertDispatchStall, tier, root
		if r.DossierID != nil {
			group.alert.DossierIDs = append(group.alert.DossierIDs, *r.DossierID)
		}
		stalled[root] = group
	}
	for _, root := range slices.Sorted(maps.Keys(stalled)) {
		group := stalled[root]
		group.alert.Message = fmt.Sprintf("Queued %s runs waiting >=%s without a lease (%d run(s))", group.role, DispatchStallAfter, group.count)
		s.add(group.alert)
	}
	return nil
}

// The classification of checks is shared with run silence, even when no slow alert is due.
func (s *detectorSweep) detectMergeChecksAndSilence(ctx context.Context, tx store.Tx) error {
	slowChecks, checkRuns, err := s.mergeCheckAlerts(ctx, tx)
	if err != nil {
		return err
	}
	s.alerts = append(s.alerts, slowChecks...)
	s.detectRunSilent(checkRuns)
	return nil
}

func (s *detectorSweep) detectRunSilent(checkRuns map[domain.ID]bool) {
	silentRunsByPool := make(map[domain.ID][]domain.ID)
	silentDossiersByPool := make(map[domain.ID][]domain.ID)
	for _, r := range s.runs {
		if checkRuns[r.ID] || !Silent(r, s.pools, s.at) {
			continue
		}
		poolID := cmp.Or(r.PoolID, domain.ID("unknown"))
		silentRunsByPool[poolID] = append(silentRunsByPool[poolID], r.ID)
		if r.DossierID != nil {
			silentDossiersByPool[poolID] = append(silentDossiersByPool[poolID], *r.DossierID)
		}
	}
	for _, poolID := range slices.Sorted(maps.Keys(silentRunsByPool)) {
		runIDs := domain.OrderedIDs(silentRunsByPool[poolID])
		s.add(domain.Alert{
			Kind:         domain.AlertRunSilent,
			RootCauseKey: "run_silent:" + string(poolID),
			Tier:         domain.InboxP1,
			Message: fmt.Sprintf("Run(s) %s on pool %s heartbeating with no reported activity for >=%s",
				domain.JoinIDs(runIDs), poolID, RunSilentAfter),
			DossierIDs: domain.OrderedIDs(silentDossiersByPool[poolID]),
		})
	}
}

func (s *detectorSweep) detectL3Absent(ctx context.Context, tx store.Tx) error {
	at := s.at
	members, err := tx.TeamMembers(ctx)
	if err != nil {
		return fmt.Errorf("audit: read team members: %w", err)
	}
	memberByID := make(map[domain.ID]domain.TeamMember, len(members))
	for _, m := range members {
		memberByID[m.ID] = m
	}
	tokens, err := tx.Tokens(ctx, nil)
	if err != nil {
		return fmt.Errorf("audit: read tokens: %w", err)
	}
	hasL3Token := make(map[domain.ID]bool)
	for _, tok := range tokens {
		if tok.Principal.Kind == domain.PrincipalL3 {
			hasL3Token[tok.Owner] = true
		}
	}
	l3Heartbeats, err := tx.L3Heartbeats(ctx)
	if err != nil {
		return fmt.Errorf("audit: read l3 heartbeats: %w", err)
	}
	hostedHeartbeats, err := tx.HostedL3Heartbeats(ctx)
	if err != nil {
		return fmt.Errorf("audit: read hosted l3 heartbeats: %w", err)
	}
	presence := MemberL3Presence(l3Heartbeats, hostedHeartbeats, at)
	findings, err := tx.PendingFindings(ctx)
	if err != nil {
		return fmt.Errorf("audit: read pending findings: %w", err)
	}
	type waitingWork struct {
		since    time.Time
		items    []domain.ID
		findings []domain.ID
	}
	waiting := make(map[domain.ID]*waitingWork)
	addWork := func(addr domain.ID, opened time.Time, items ...domain.ID) *waitingWork {
		work := waiting[addr]
		if work == nil {
			work = &waitingWork{since: opened}
			waiting[addr] = work
		}
		if opened.Before(work.since) {
			work.since = opened
		}
		work.items = append(work.items, items...)
		return work
	}
	for _, a := range s.asks {
		if a.State != domain.AskOpen || (a.Tier != domain.InboxP0 && a.Tier != domain.InboxP1) || a.Addressee == "" {
			continue
		}
		addWork(a.Addressee, a.OpenedAt, a.DossierIDs...)
	}
	for _, f := range findings {
		if f.State == domain.FindingOpen && f.Severity == domain.SeverityP0 && f.ForSupervisor() {
			work := addWork(f.Addressee, f.CreatedAt, f.DossierID)
			work.findings = append(work.findings, f.ID)
		}
	}
	for _, addr := range slices.Sorted(maps.Keys(waiting)) {
		work := waiting[addr]
		if !hasL3Token[addr] || !presence[addr].Absent(at, work.since) {
			continue
		}
		message := fmt.Sprintf("%s's L3 has not been seen for >=%s with P0/P1 work waiting", addr, L3AbsentAfter)
		if len(work.findings) > 0 {
			message += " (P0 findings: " + domain.JoinIDs(work.findings) + ")"
		}
		s.add(domain.Alert{
			Kind: domain.AlertL3Absent, RootCauseKey: "l3_absent:" + string(addr),
			Addressee: addr, Tier: domain.InboxP0,
			Message:    message + ": your L3 is not picking up work",
			DossierIDs: work.items,
		})
		if m, ok := memberByID[addr]; ok && m.DeputyID != nil {
			s.add(domain.Alert{
				Kind: domain.AlertL3Absent, RootCauseKey: "l3_absent:" + string(addr) + ":deputy",
				Addressee: *m.DeputyID, Tier: domain.InboxP1,
				Message:    message + "; you are their deputy (SPEC §7.6)",
				DossierIDs: work.items,
			})
		}
	}
	return nil
}

func (s *detectorSweep) detectNodeLost(ctx context.Context, tx store.Tx) error {
	at := s.at
	nodeHBs, err := tx.NodeHeartbeats(ctx)
	if err != nil {
		return fmt.Errorf("audit: read node heartbeats: %w", err)
	}
	heartbeats := make(map[domain.ID]domain.NodeHeartbeat, len(nodeHBs))
	for _, hb := range nodeHBs {
		heartbeats[hb.NodeID] = hb
	}
	retirements, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}})
	if err != nil {
		return err
	}
	retired := make(map[domain.ID]bool, len(retirements))
	for _, row := range retirements {
		retired[row.EntityID] = true
	}
	leases, err := tx.HostedL3Leases(ctx)
	if err != nil {
		return err
	}
	lostHosts := make(map[domain.ID]domain.ID)
	for _, lease := range leases {
		if lease.Mode == domain.L3Hosted && lease.NodeID != "" && at.Sub(lease.ExpiresAt) >= NodeLostGrace {
			lostHosts[lease.NodeID] = lease.MemberID
		}
	}
	var interrupted map[domain.ID]bool
	for _, n := range s.orderedNodes {
		if retired[n.ID] {
			continue
		}
		hb := heartbeats[n.ID]
		workerLost := n.LostAt != nil && at.Sub(*n.LostAt) >= NodeLostGrace && !hb.Draining
		supervisorAlive := dispatch.HostHeartbeatFresh(hb, at)
		if workerLost && supervisorAlive && interrupted == nil {
			interrupted = s.interruptedNodeWork(heartbeats)
		}
		var message string
		switch {
		case workerLost && !supervisorAlive:
			message = fmt.Sprintf("Node %s lost (no heartbeat) for >=%s", n.ID, NodeLostGrace)
		case workerLost && interrupted[n.ID]:
			message = fmt.Sprintf("Node %s worker stopped while holding work and the supervisor still runs", n.ID)
		case lostHosts[n.ID] != "":
			message = fmt.Sprintf("Hosted supervisor for %s on node %s lost (lease expired) for >=%s", lostHosts[n.ID], n.ID, NodeLostGrace)
		default:
			continue
		}
		s.add(domain.Alert{
			Kind:         domain.AlertNodeLost,
			RootCauseKey: "node_lost:" + string(n.ID),
			Addressee:    n.Owner,
			Tier:         domain.InboxP1,
			Message:      message,
		})
	}
	return nil
}

// interruptedNodeWork keeps expired leases visible until their work has another
// holder. A queued replacement has no LeasedAt and does not count as progress.
func (s *detectorSweep) interruptedNodeWork(heartbeats map[domain.ID]domain.NodeHeartbeat) map[domain.ID]bool {
	type workKey struct {
		dossier domain.ID
		role    domain.RunRole
		kind    domain.RunKind
	}
	latest := make(map[workKey]time.Time)
	for _, r := range s.runs {
		if r.DossierID != nil && r.LeasedAt != nil {
			key := workKey{*r.DossierID, r.Role, r.Kind}
			if matchesIntent(r.IntentRev, s.dossierByID[key.dossier].Intent.Rev) && r.LeasedAt.After(latest[key]) {
				latest[key] = *r.LeasedAt
			}
		}
	}
	interrupted := make(map[domain.ID]bool)
	for _, r := range s.runs {
		if r.LeasedAt == nil || r.LeaseExpiresAt == nil || !r.LeaseExpiresAt.After(heartbeats[r.NodeID].LastSeenAt) {
			continue
		}
		if r.EndedAt != nil && (r.Outcome == nil || (*r.Outcome != domain.RunLeaseLost &&
			(*r.Outcome != domain.RunOutcomeUnknown || r.EndedAt.Before(*r.LeaseExpiresAt)))) {
			continue
		}
		if r.DossierID != nil {
			d := s.dossierByID[*r.DossierID]
			if domain.TerminalState(d.State) || !matchesIntent(r.IntentRev, d.Intent.Rev) ||
				latest[workKey{*r.DossierID, r.Role, r.Kind}].After(*r.LeasedAt) {
				continue
			}
		}
		interrupted[r.NodeID] = true
	}
	return interrupted
}

func (s *detectorSweep) detectNodeFlapping(ctx context.Context, tx store.Tx) error {
	lostEvents, err := tx.Audit(ctx, store.AuditFilter{
		Kinds:  []domain.EventKind{domain.EventNodeLost},
		Window: domain.TimeRange{From: s.at.Add(-NodeFlappingWindow)},
	})
	if err != nil {
		return fmt.Errorf("audit: read node.lost history: %w", err)
	}
	lostCount := make(map[domain.ID]int, len(lostEvents))
	for _, ev := range lostEvents {
		lostCount[ev.EntityID]++
	}
	for _, n := range s.orderedNodes {
		if lostCount[n.ID] < NodeFlappingThreshold {
			continue
		}
		s.add(domain.Alert{
			Kind:         domain.AlertNodeFlapping,
			RootCauseKey: "node_flapping:" + string(n.ID),
			Addressee:    n.Owner,
			Tier:         domain.InboxP1,
			Message:      fmt.Sprintf("Node %s went node.lost %d times in the last %s", n.ID, lostCount[n.ID], NodeFlappingWindow),
		})
	}
	return nil
}

func (s *detectorSweep) detectBaseBroken(ctx context.Context, tx store.Tx) error {
	reports, err := tx.Audit(ctx, store.AuditFilter{
		Kinds:  []domain.EventKind{domain.EventRunCompleted},
		Window: domain.TimeRange{From: s.at.Add(-BaseBrokenWindow)},
	})
	if err != nil {
		return fmt.Errorf("audit: read run receipts: %w", err)
	}
	s.alerts = append(s.alerts, baseBrokenAlerts(reports, s.dossierByID, s.at)...)
	testAlerts, err := baseBrokenTestAlerts(ctx, tx, s.dossierByID, s.at)
	if err != nil {
		return err
	}
	s.alerts = append(s.alerts, testAlerts...)
	return nil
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
	return slices.ContainsFunc(after, func(id domain.ID) bool { return !slices.Contains(before, id) })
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

func checkLoop(d domain.Dossier, rows []domain.AuditRow) (domain.FailureClass, bool) {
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
	for _, row := range rows {
		if row.Kind != domain.EventAttemptRecorded || row.Detail.ReasonCode != string(domain.WakeMergeConflict) {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field != "attempts" {
				continue
			}
			var recorded []domain.Attempt
			if json.Unmarshal(change.After, &recorded) == nil && len(recorded) > 0 {
				// Older ledgers hold one attempt per conflict. Its audit row can also contain the earlier attempts.
				n := recorded[len(recorded)-1].AttemptNo
				if n == prev.AttemptNo || n == last.AttemptNo {
					return "", false
				}
			}
		}
	}
	return *last.FailureClass, true
}

func budgetBand(ratio float64) string {
	switch {
	case ratio >= 1.00:
		return "100"
	case ratio >= 0.85:
		return "85"
	case ratio >= 0.70:
		return "70"
	default:
		return ""
	}
}

func (s *detectorSweep) unrunnableCause(d domain.Dossier, on domain.WaitingOn) string {
	switch on {
	case domain.WaitHuman, domain.WaitDeps, domain.WaitExternal, domain.WaitL2, domain.WaitL3:
		return ""
	}
	if !dispatch.WorkerStateReady(d) || s.activeExecRun[d.ID] || s.at.Sub(d.LastEventAt) < ReadyUnrunnableAfter {
		return ""
	}
	switch dispatch.WorkerEligibility(d, s.nodes, s.pools, s.budget, s.at) {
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
