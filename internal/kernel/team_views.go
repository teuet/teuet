package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func redact(text string) string {
	safe, _ := domain.RedactText(text)
	return safe
}

func activeGenomes(ctx context.Context, r store.Reader) (router, policy *domain.GenomeVersion, err error) {
	for _, entry := range []struct {
		track domain.GenomeTrack
		dest  **domain.GenomeVersion
	}{{domain.TrackRouterState, &router}, {domain.TrackPolicyPack, &policy}} {
		version, err := r.ActiveGenome(ctx, entry.track)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		*entry.dest = &version
	}
	return router, policy, nil
}

func activePolicyPayload(policy *domain.GenomeVersion) (domain.PolicyPackPayload, error) {
	var payload domain.PolicyPackPayload
	if policy != nil && hasText(policy.PayloadJSON) {
		if err := json.Unmarshal([]byte(policy.PayloadJSON), &payload); err != nil {
			return payload, fmt.Errorf("decode active policy_pack payload: %w", err)
		}
	}
	return payload, nil
}

// teamHeadlineCostWindowDays is the trailing window CostPerConfirmedItem is measured over, the
// same "28d" default Insights' own Efficiency window opens on.
const teamHeadlineCostWindowDays = 28

func headlineWindow(at time.Time) domain.TimeRange {
	return domain.TimeRange{From: at.Add(-teamHeadlineCostWindowDays * 24 * time.Hour), To: at}
}

// teamHeadlineCost uses the existing snapshot and shares Insights' aligned cost window.
func (s *service) teamHeadlineCost(ctx context.Context, r store.Reader, at time.Time, cursor int64, dossiers []domain.Dossier) (domain.Reading[float64], int, bool, error) {
	s.headlineMu.Lock()
	memo := s.headline
	s.headlineMu.Unlock()
	if memo != nil && at.Sub(memo.computedAt) < effRecomputeInterval {
		return memo.reading, memo.days, memo.allHistory, nil
	}
	window := headlineWindow(at)
	aligned := alignWindow(window)
	history := metrics.EarliestDossier(dossiers)
	var cost domain.MetricReading
	if eff, ok := s.lookupEfficiency(effCacheKeyOf(aligned), cursor, at); ok {
		history = eff.HistorySince
		for _, m := range eff.Primary {
			if m.Name == string(metrics.CostPerConfirmed) {
				cost = m
				break
			}
		}
	} else {
		var ids []domain.ID
		for _, d := range dossiers {
			if d.State == domain.DossierConfirmed && d.ConfirmedAt != nil && metrics.InWindow(*d.ConfirmedAt, aligned) {
				ids = append(ids, d.ID)
			}
		}
		runs, err := r.RunsOf(ctx, ids, aligned.From)
		if err != nil {
			return domain.Reading[float64]{}, 0, false, err
		}
		cost, err = metrics.ConfirmedCost(ctx, r, dossiers, runs, aligned, at)
		if err != nil {
			return domain.Reading[float64]{}, 0, false, err
		}
	}
	reading := cost.Reading
	if cost.Ratio != nil && reading.Value != nil {
		coverage := fmt.Sprintf("%d/%d items priced", cost.Ratio.Numerator, cost.Ratio.Denominator)
		if reading.Note != "" {
			coverage += ", " + reading.Note
		}
		reading.Note = coverage
	}
	days, allHistory := effectiveWindowDays(history, window.From, at, teamHeadlineCostWindowDays)
	s.headlineMu.Lock()
	s.headline = &headlineMemo{computedAt: at, reading: reading, days: days, allHistory: allHistory}
	s.headlineMu.Unlock()
	return reading, days, allHistory, nil
}

// headlineMemo is the last team headline cost computation (see teamHeadlineCost).
type headlineMemo struct {
	computedAt time.Time
	reading    domain.Reading[float64]
	days       int
	allHistory bool
}

// effectiveWindowDays reports the window a reading actually answers from when the ledger's own
// history is younger than the requested one (SPEC §5.2 item 7): the caller states this in the
// text it renders, never only in a tooltip, so a reader never mistakes a short history for a
// stuck or misreported window.
func effectiveWindowDays(historySince *time.Time, from, to time.Time, requestedDays int) (days int, allHistory bool) {
	if historySince == nil || !historySince.After(from) {
		return requestedDays, false
	}
	days = int(math.Ceil(to.Sub(*historySince).Hours() / 24))
	if days < 1 {
		days = 1
	}
	return days, true
}

// teamDecisionAuditKinds are the audit kinds teamDecisions merges into the Activity feed (SPEC
// §7.1, §9.9): confirmations, steers, verdicts, finding decisions, and OKR/dossier restructuring.
var teamDecisionAuditKinds = []domain.EventKind{
	domain.EventSteerApplied,
	domain.EventVerdictRecorded, domain.EventVerdictDenied, domain.EventMemberUpdated, domain.EventMemberJoined,
	domain.EventFindingActed, domain.EventFindingDismissed, domain.EventOKREntered, domain.EventOKREdited,
	domain.EventOKRPrioritySet, domain.EventOKRClosed, domain.EventOKRReopened, domain.EventOKRMoved,
	domain.EventDossierMoved, domain.EventDossierTransferred,
	domain.EventL3JournalSet,
}

// parseTeamCursor decodes one TeamFilter.Cursors entry: an empty cursor starts at the most recent
// row (offset 0); any other value is the offset a prior TeamPage.NextCursor gave the caller back
// (SPEC §14.1).
func parseTeamCursor(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, invalid("invalid cursor")
	}
	return n, nil
}

// teamPage packs one page of already-fetched items with the true total and, when more rows
// follow, the offset-encoded cursor for the next page (SPEC §14.1).
func teamPage[T any](items []T, total, offset int) domain.TeamPage[T] {
	page := domain.TeamPage[T]{Items: items, Total: total}
	if offset+len(items) < total {
		page.NextCursor = strconv.Itoa(offset + len(items))
	}
	return page
}

// slicePage takes one page out of an already sorted, already filtered slice (the in-memory
// fallback used once a member or window filter rules out TeamView's indexed queries, SPEC §14.1).
func slicePage[T any](all []T, offset int) []T {
	if offset >= len(all) {
		return []T{}
	}
	return slices.Clone(all[offset:min(offset+teamPageSize, len(all))])
}

// teamScanCache reuses the full steer/verdict/audit scan Decisions and Evidence need across
// repeat TeamView reads at the same ledger position (SPEC §14.1): keyed by the outbox's current
// cursor (LatestOutboxCursor), so any write anywhere invalidates it, never serving a stale read.
// It never bounds what Decisions and Evidence themselves compute from — only how often the
// underlying scan runs.
type teamScanCache struct {
	ready    bool
	cursor   int64
	steers   []domain.Steer
	verdicts []domain.Verdict
	rowsBy   map[domain.ID][]domain.AuditRow // keyed by dossier filter ("" = none)
}

// teamScanInputs answers the full steer and verdict history Decisions and the fallback (member- or
// window-filtered) history lists read, from cache when the ledger has not moved since the last
// read and freshly otherwise (SPEC §14.1).
func (s *service) teamScanInputs(ctx context.Context, r store.Reader, cursor int64) ([]domain.Steer, []domain.Verdict, error) {
	s.teamScanMu.Lock()
	c := s.teamScan
	s.teamScanMu.Unlock()
	if c != nil && c.ready && c.cursor == cursor {
		return c.steers, c.verdicts, nil
	}
	steers, err := r.AllSteers(ctx)
	if err != nil {
		return nil, nil, err
	}
	verdicts, err := r.TeamVerdicts(ctx)
	if err != nil {
		return nil, nil, err
	}
	s.setTeamScan(cursor, steers, verdicts, "", nil)
	return steers, verdicts, nil
}

// teamAuditRows answers the audit history teamDecisions and teamEvidence read, scoped to one
// dossier when filter.DossierID is set, from cache when possible (SPEC §14.1).
func (s *service) teamAuditRows(ctx context.Context, r store.Reader, cursor int64, dossierID *domain.ID) ([]domain.AuditRow, error) {
	key := domain.ID("")
	if dossierID != nil {
		key = *dossierID
	}
	s.teamScanMu.Lock()
	c := s.teamScan
	if c != nil && c.ready && c.cursor == cursor {
		if rows, ok := c.rowsBy[key]; ok {
			s.teamScanMu.Unlock()
			return rows, nil
		}
	}
	s.teamScanMu.Unlock()
	rows, err := r.TeamAudit(ctx, store.AuditFilter{DossierID: dossierID, Kinds: teamDecisionAuditKinds})
	if err != nil {
		return nil, err
	}
	s.setTeamScan(cursor, nil, nil, key, rows)
	return rows, nil
}

func (s *service) setTeamScan(cursor int64, steers []domain.Steer, verdicts []domain.Verdict, rowsKey domain.ID, rows []domain.AuditRow) {
	s.teamScanMu.Lock()
	defer s.teamScanMu.Unlock()
	c := s.teamScan
	if c == nil || c.cursor != cursor {
		c = &teamScanCache{cursor: cursor, rowsBy: map[domain.ID][]domain.AuditRow{}}
		s.teamScan = c
	}
	if steers != nil || verdicts != nil {
		c.steers, c.verdicts, c.ready = steers, verdicts, true
	}
	if rows != nil {
		c.rowsBy[rowsKey] = rows
	}
}

func (s *service) TeamView(ctx context.Context, filter TeamFilter) (domain.TeamView, error) {
	if !filter.Window.To.IsZero() && filter.Window.To.Before(filter.Window.From) {
		return domain.TeamView{}, invalid("team window starts after it ends")
	}
	at := utc(s.clock.Now())
	steersCursor, err := parseTeamCursor(filter.Cursors[TeamPageSteers])
	if err != nil {
		return domain.TeamView{}, err
	}
	relayedCursor, err := parseTeamCursor(filter.Cursors[TeamPageRelayed])
	if err != nil {
		return domain.TeamView{}, err
	}
	decisionsCursor, err := parseTeamCursor(filter.Cursors[TeamPageDecisions])
	if err != nil {
		return domain.TeamView{}, err
	}
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.TeamView, error) {
		view := domain.TeamView{
			ContractVersion: domain.ReadContractVersion, AsOf: at, Evidence: domain.EmptyEvidence(),
		}
		cursor, err := r.LatestOutboxCursor(ctx)
		if err != nil {
			return view, err
		}
		allSteers, allVerdicts, err := s.teamScanInputs(ctx, r, cursor)
		if err != nil {
			return view, err
		}
		rows, err := s.teamAuditRows(ctx, r, cursor, filter.DossierID)
		if err != nil {
			return view, err
		}
		runs, err := r.ActiveRuns(ctx)
		if err != nil {
			return view, err
		}
		var refs []domain.ID
		for _, run := range runs {
			if run.DossierID != nil {
				refs = append(refs, *run.DossierID)
			}
		}
		for _, event := range allSteers {
			refs = append(refs, event.DossierID)
		}
		for _, v := range allVerdicts {
			refs = append(refs, v.DossierID)
		}
		for _, row := range rows {
			if row.DossierID != nil {
				refs = append(refs, *row.DossierID)
			}
		}
		// The cost headline can reach outside the display filter.
		window := filter.Window
		costWindow := alignWindow(headlineWindow(at))
		if window.From.After(costWindow.From) {
			window.From = costWindow.From
		}
		if !window.To.IsZero() && window.To.Before(costWindow.To) {
			window.To = costWindow.To
		}
		dossiers, err := r.TeamDossiers(ctx, refs, window)
		if err != nil {
			return view, err
		}
		byID := indexDossiers(dossiers)
		l3Heartbeats, err := r.L3Heartbeats(ctx)
		if err != nil {
			return view, err
		}
		hostedL3Leases, err := r.HostedL3Leases(ctx)
		if err != nil {
			return view, err
		}
		hostedL3Heartbeats, err := r.HostedL3Heartbeats(ctx)
		if err != nil {
			return view, err
		}
		view.Nodes, err = s.teamNodes(ctx, r, at, filter, dossiers, runs)
		if err != nil {
			return view, err
		}

		view.Members, err = teamMembers(ctx, r, dossiers, l3Heartbeats, hostedL3Leases, hostedL3Heartbeats, view.Nodes, filter.MemberID, at)
		if err != nil {
			return view, err
		}
		owners := make(map[domain.Principal]domain.ID)
		if filter.MemberID != nil {
			tokens, err := r.Tokens(ctx, nil)
			if err != nil {
				return view, err
			}
			for _, token := range tokens {
				owners[token.Principal] = token.Owner
			}
		}
		matchesMember := func(actor domain.Principal, human *domain.ID, dossierID domain.ID) bool {
			return filter.MemberID == nil || *filter.MemberID == actor.ID || *filter.MemberID == owners[actor] ||
				*filter.MemberID == byID[dossierID].Owner || (human != nil && *filter.MemberID == *human)
		}

		view.CostPerConfirmedItem, view.CostWindowDays, view.CostWindowAllHistory, err = s.teamHeadlineCost(ctx, r, at, cursor, dossiers)
		if err != nil {
			return view, err
		}
		// unfiltered is the Fleet/Activity default read (SPEC §14.1): no member or window scope,
		// so every history list answers from an indexed, capped query instead of its full table.
		unfiltered := filter.MemberID == nil && filter.Window.From.IsZero() && filter.Window.To.IsZero()

		ids := make(map[domain.ID]bool)
		for _, member := range view.Members {
			ids[member.Member.ID] = true
		}

		if unfiltered {
			steerItems, steerTotal, err := steerPageRows(ctx, r, byID, filter.DossierID, steersCursor, teamPageSize)
			if err != nil {
				return view, err
			}
			view.Steers = teamPage(steerItems, steerTotal, steersCursor)
			relayedItems, relayedTotal, err := relayedPageRows(ctx, r, byID, at, filter.DossierID, relayedCursor, teamPageSize)
			if err != nil {
				return view, err
			}
			view.RelayedVerdicts = teamPage(relayedItems, relayedTotal, relayedCursor)
		} else {
			matchedSteers := filterSteerRows(allSteers, byID, filter, matchesMember)
			view.Steers = teamPage(slicePage(matchedSteers, steersCursor), len(matchedSteers), steersCursor)
			relayedRows, err := filterRelayedRows(ctx, r, allVerdicts, byID, at, filter, matchesMember)
			if err != nil {
				return view, err
			}
			view.RelayedVerdicts = teamPage(slicePage(relayedRows, relayedCursor), len(relayedRows), relayedCursor)
		}
		for _, row := range view.Steers.Items {
			ids[row.ID] = true
		}
		for _, row := range view.RelayedVerdicts.Items {
			ids[row.ID] = true
		}

		decisionSteers := filterSteerRows(allSteers, byID, filter, matchesMember)
		decisions, err := teamDecisions(ctx, r, rows, decisionSteers, allVerdicts, byID, matchesMember, filter.Window)
		if err != nil {
			return view, err
		}
		view.Decisions = teamPage(slicePage(decisions, decisionsCursor), len(decisions), decisionsCursor)
		if filter.DossierID == nil {
			view.RelayedGoals, err = teamRelayedGoals(ctx, r, rows, filter, matchesMember)
			if err != nil {
				return view, err
			}
			for _, g := range view.RelayedGoals {
				ids[g.EntityID] = true
			}
		}

		events := make(map[domain.ID][]domain.ID)
		for _, row := range rows {
			events[row.EntityID] = append(events[row.EntityID], row.EventID)
		}
		for i := range view.Steers.Items {
			view.Steers.Items[i].EventIDs = events[view.Steers.Items[i].ID]
		}
		// Evidence carries a count and digest on the wire, never the id list (live-budget
		// requirement 1): already bounded to the displayed pages, so the ids themselves were never
		// large here, but every view keeps the same shape.
		view.Evidence = domain.SummarizeEvidence(teamEvidence(rows, ids))
		return view, nil
	})
}

// steerPageRows answers one indexed page of steers for TeamView's default, unfiltered read
// (SPEC §14.1), without loading the rest of the steers table.
func steerPageRows(ctx context.Context, r store.Reader, byID map[domain.ID]domain.Dossier, dossierID *domain.ID, offset, size int) ([]domain.TeamSteerRow, int, error) {
	rows, err := r.RecentSteers(ctx, dossierID, size, offset)
	if err != nil {
		return nil, 0, err
	}
	total, err := r.CountSteers(ctx, dossierID)
	if err != nil {
		return nil, 0, err
	}
	out := make([]domain.TeamSteerRow, len(rows))
	for i, event := range rows {
		out[i] = teamSteer(event, byID[event.DossierID])
	}
	return out, total, nil
}

// relayedPageRows answers one indexed page of relayed/delegated verdicts for TeamView's default,
// unfiltered read (SPEC §14.1): the Team view's RelayedVerdicts page, without loading the rest of
// the verdicts table.
func relayedPageRows(ctx context.Context, r store.Reader, byID map[domain.ID]domain.Dossier, at time.Time, dossierID *domain.ID, offset, size int) ([]domain.TeamVerdictRow, int, error) {
	rows, err := r.RecentRelayedVerdicts(ctx, dossierID, size, offset)
	if err != nil {
		return nil, 0, err
	}
	total, err := r.CountRelayedVerdicts(ctx, dossierID)
	if err != nil {
		return nil, 0, err
	}
	grants, err := delegatedGrants(ctx, r, rows)
	if err != nil {
		return nil, 0, err
	}
	out := make([]domain.TeamVerdictRow, 0, len(rows))
	for _, v := range rows {
		out = append(out, teamVerdict(v, byID[v.DossierID], at, grants))
	}
	return out, total, nil
}

// filterSteerRows is the in-memory fallback TeamView uses once a member or window filter rules
// out the indexed steersPageRows query (SPEC §14.1): every steer matching filter and matches,
// newest first. Decisions always reads this (with matches and window trivially true when filter
// is empty) since it needs every matched steer, never only a displayed page.
func filterSteerRows(all []domain.Steer, byID map[domain.ID]domain.Dossier, filter TeamFilter, matches func(domain.Principal, *domain.ID, domain.ID) bool) []domain.TeamSteerRow {
	sorted := slices.Clone(all)
	slices.SortFunc(sorted, func(a, b domain.Steer) int { return recentFirst(a.CreatedAt, a.ID, b.CreatedAt, b.ID) })
	out := []domain.TeamSteerRow{}
	for _, event := range sorted {
		if filter.DossierID != nil && event.DossierID != *filter.DossierID {
			continue
		}
		if !matches(event.Author, event.OnBehalfOf, event.DossierID) || !metrics.InWindow(event.CreatedAt, filter.Window) {
			continue
		}
		out = append(out, teamSteer(event, byID[event.DossierID]))
	}
	return out
}

// filterRelayedRows is the in-memory fallback for RelayedVerdicts once a member or window filter
// rules out relayedPageRows (SPEC §14.1).
func filterRelayedRows(ctx context.Context, r store.Reader, all []domain.Verdict, byID map[domain.ID]domain.Dossier, at time.Time,
	filter TeamFilter, matches func(domain.Principal, *domain.ID, domain.ID) bool) ([]domain.TeamVerdictRow, error) {
	sorted := slices.Clone(all)
	slices.SortFunc(sorted, func(a, b domain.Verdict) int { return recentFirst(a.CreatedAt, a.ID, b.CreatedAt, b.ID) })
	grants, err := delegatedGrants(ctx, r, sorted)
	if err != nil {
		return nil, err
	}
	out := []domain.TeamVerdictRow{}
	for _, v := range sorted {
		if !relayedVerdict(v.Provenance) || (filter.DossierID != nil && *filter.DossierID != v.DossierID) ||
			(!metrics.InWindow(v.CreatedAt, filter.Window) && (v.DeniedAt == nil || !metrics.InWindow(*v.DeniedAt, filter.Window))) {
			continue
		}
		row := teamVerdict(v, byID[v.DossierID], at, grants)
		if matches(v.Principal, row.OnBehalfOf, v.DossierID) {
			out = append(out, row)
		}
	}
	return out, nil
}

func teamMembers(ctx context.Context, r store.Reader, dossiers []domain.Dossier,
	l3Heartbeats []domain.L3Heartbeat, hostedL3Leases []domain.HostedL3Lease, hostedL3Heartbeats []domain.HostedL3Heartbeat,
	nodes []domain.NodeStatus, filter *domain.ID, at time.Time) ([]domain.TeamMemberStatus, error) {
	members, err := r.TeamMembers(ctx)
	if err != nil {
		return nil, err
	}
	online := make(map[domain.ID]int)
	nodeOnline := make(map[domain.ID]bool, len(nodes))
	for _, node := range nodes {
		if node.Online() {
			online[node.Owner]++
			nodeOnline[node.ID] = true
		}
	}
	hostedLease := make(map[domain.ID]domain.HostedL3Lease, len(hostedL3Leases))
	for _, lease := range hostedL3Leases {
		if lease.Mode == domain.L3Hosted && lease.NodeID != "" && at.Before(lease.ExpiresAt) && nodeOnline[lease.NodeID] {
			hostedLease[lease.MemberID] = lease
		}
	}
	liveHostedHeartbeats := make([]domain.HostedL3Heartbeat, 0, len(hostedL3Heartbeats))
	for _, hb := range hostedL3Heartbeats {
		if lease, ok := hostedLease[hb.MemberID]; ok && lease.NodeID == hb.NodeID && lease.Epoch == hb.Epoch {
			liveHostedHeartbeats = append(liveHostedHeartbeats, hb)
		}
	}
	presence := audit.MemberL3Presence(l3Heartbeats, liveHostedHeartbeats, at)
	hostedHeartbeat := make(map[domain.ID]domain.HostedL3Heartbeat, len(hostedL3Heartbeats))
	for _, hb := range hostedL3Heartbeats {
		hostedHeartbeat[hb.MemberID] = hb
	}
	lastActivity := make(map[domain.ID]time.Time)
	for _, d := range dossiers {
		if d.LastEventAt.After(lastActivity[d.Owner]) {
			lastActivity[d.Owner] = d.LastEventAt
		}
	}
	out := make([]domain.TeamMemberStatus, 0, len(members))
	for _, member := range members {
		if filter != nil && member.ID != *filter {
			continue
		}
		member.NotificationPrefs, member.AuthorizationPrefs = nil, nil
		status := domain.TeamMemberStatus{Member: member, OnlineNodes: online[member.ID]}
		if last := lastActivity[member.ID]; !last.IsZero() {
			status.LastActivityAt = &last
		}
		if seen := presence[member.ID].LastSeen; !seen.IsZero() {
			status.L3LastSeen = domain.MeasuredAt(seen, seen, at, audit.L3AbsentAfter)
		} else {
			status.L3LastSeen = domain.Unavailable[time.Time]("never_seen", at)
		}
		if lease, ok := hostedLease[member.ID]; ok {
			hosted := domain.HostedL3Status{NodeID: lease.NodeID, Runtime: lease.Runtime}
			if hb, ok := hostedHeartbeat[member.ID]; ok && hb.Epoch == lease.Epoch {
				hosted.SessionID, hosted.StartedAt, hosted.Restarts = hb.SessionID, hb.StartedAt, hb.RestartCount
				hosted.ContextLeftPct, hosted.ContextUnavailable = hb.ContextLeftPct, hb.ContextUnavailableReason
			}
			status.HostedL3 = &hosted
		}
		out = append(out, status)
	}
	return out, nil
}

func recentFirst(a time.Time, aID domain.ID, b time.Time, bID domain.ID) int {
	if order := b.Compare(a); order != 0 {
		return order
	}
	return cmp.Compare(aID, bID)
}

func steerText(p domain.SteerPayload) string {
	switch {
	case p.Note != nil:
		return *p.Note
	case p.Intent != nil:
		return cmp.Or(p.Intent.Goal, p.Intent.Title)
	case p.Approach != nil:
		return *p.Approach
	case p.Park != nil:
		return p.Park.Text
	}
	return ""
}

func teamSteer(event domain.Steer, d domain.Dossier) domain.TeamSteerRow {
	summary := cmp.Or(steerText(event.Payload), string(event.Scope))
	if event.Payload.Priority != nil {
		summary = "Priority " + strconv.Itoa(*event.Payload.Priority)
	}
	// DossierGoal stays empty (live-budget requirement 2): DossierTitle already names the dossier,
	// and at a page of teamPageSize rows the full goal text was the largest thing on the Team
	// payload. The full goal stays on the dossier's own detail view.
	return domain.TeamSteerRow{
		ID: event.ID, DossierID: event.DossierID, DossierTitle: redact(d.DisplayTitle()), Author: event.Author,
		OnBehalfOf: event.OnBehalfOf, SourceMsgID: redact(event.SourceMsgID), Kind: event.Kind, Scope: event.Scope,
		BaseRev: event.BaseRev, AppliedRev: event.AppliedRev, Summary: redact(summary),
		Disposition: event.Disposition, Unsolicited: event.Unsolicited, CreatedAt: event.CreatedAt,
	}
}

// delegatedGrants reads every authorization grant once (SPEC §14.1): teamVerdict resolves each
// L3-delegated verdict's human principal from this map instead of one r.Grant lookup per verdict,
// so a page (or a full history scan) of relayed verdicts costs one store read for grants, not one
// per delegated row. Returns nil without reading when verdicts holds no delegated row.
func delegatedGrants(ctx context.Context, r store.Reader, verdicts []domain.Verdict) (map[domain.ID]domain.AuthorizationGrant, error) {
	if !slices.ContainsFunc(verdicts, func(v domain.Verdict) bool { return v.Provenance == domain.VerdictL3Delegated }) {
		return nil, nil
	}
	all, err := r.Grants(ctx, nil)
	if err != nil {
		return nil, err
	}
	byID := make(map[domain.ID]domain.AuthorizationGrant, len(all))
	for _, g := range all {
		byID[g.ID] = g
	}
	return byID, nil
}

// verdictHumanFromGrants is verdictHuman's read-only counterpart for a page of verdicts already
// resolved via delegatedGrants, never a per-row store call.
func verdictHumanFromGrants(v domain.Verdict, grants map[domain.ID]domain.AuthorizationGrant) domain.ID {
	switch v.Provenance {
	case domain.VerdictHumanRelayed:
		if v.OnBehalfOf != nil {
			return *v.OnBehalfOf
		}
	case domain.VerdictL3Delegated:
		return grants[domain.ID(v.GrantRef)].HumanID
	}
	return ""
}

func teamVerdict(v domain.Verdict, d domain.Dossier, at time.Time, grants map[domain.ID]domain.AuthorizationGrant) domain.TeamVerdictRow {
	human := verdictHumanFromGrants(v, grants)
	row := domain.TeamVerdictRow{
		ID: v.ID, DossierID: v.DossierID, DossierGoal: redact(d.Intent.Goal), DossierTitle: redact(d.DisplayTitle()), Handle: d.Handle.Handle, ArtifactSHA256: v.ArtifactSHA256,
		Decision: v.Decision, Provenance: v.Provenance, Principal: v.Principal,
		SourceMsgID: redact(v.SourceMsgID), Quote: redact(v.Quote), GrantRef: redact(v.GrantRef),
		SpotChecked: v.SpotChecked, DeniedAt: v.DeniedAt, CreatedAt: v.CreatedAt,
	}
	if human != "" {
		deadline := v.CreatedAt.Add(domain.RelayedDenyWindow)
		row.OnBehalfOf, row.DenyDeadline, row.DenyEligible = &human, &deadline, denyEligible(v, at)
	}
	return row
}

func teamEvidence(rows []domain.AuditRow, ids map[domain.ID]bool) domain.Evidence {
	evidence := domain.EmptyEvidence()
	hashes := make(map[domain.Hash]bool)
	for _, row := range rows {
		if !ids[row.EntityID] {
			continue
		}
		evidence.EventIDs = append(evidence.EventIDs, row.EventID)
		for _, hash := range row.Detail.ArtifactHashes {
			if !hashes[hash] {
				evidence.ArtifactHashes = append(evidence.ArtifactHashes, hash)
				hashes[hash] = true
			}
		}
	}
	return evidence
}

// decisionMergeWindow is how close two decisions of one kind by one person must be to share a line.
const decisionMergeWindow = 10 * time.Minute

// approvalLandingWindow is how soon after a human approval a landing counts as its direct result.
const approvalLandingWindow = 2 * time.Minute

// fleetActor credits landings no human approved.
const fleetActor domain.ID = "fleet"

// teamDecisions lists what landed and what humans decided, newest first: confirmations, steers, verdicts, finding decisions, and OKR/dossier
// restructuring. A run of the same kind by the same person within decisionMergeWindow becomes one line, and an
// item already on that line is not repeated. Items with text (a reason, a revised goal) merge only when the text is identical.
func teamDecisions(ctx context.Context, r store.Reader, rows []domain.AuditRow, steers []domain.TeamSteerRow, verdicts []domain.Verdict,
	byID map[domain.ID]domain.Dossier, matches func(domain.Principal, *domain.ID, domain.ID) bool, window domain.TimeRange) ([]domain.TeamDecision, error) {
	objectives, err := r.Objectives(ctx)
	if err != nil {
		return nil, err
	}
	krs, err := r.KeyResults(ctx)
	if err != nil {
		return nil, err
	}
	handles := make(map[domain.ID]string, len(objectives)+len(krs))
	for _, o := range objectives {
		handles[o.ID] = o.Handle.Handle
	}
	for _, kr := range krs {
		handles[kr.ID] = kr.Handle.Handle
	}
	decisions := make(map[domain.ID]domain.Decision, len(verdicts))
	for _, v := range verdicts {
		decisions[v.ID] = v.Decision
	}
	var all []domain.TeamDecision
	add := func(id, actor domain.ID, kind string, at time.Time, item domain.TeamDecisionItem, events ...domain.ID) {
		all = append(all, domain.TeamDecision{ID: id, Actor: actor, Kind: kind, At: at, Items: []domain.TeamDecisionItem{item}, EventIDs: append([]domain.ID{}, events...)})
	}
	for _, s := range steers {
		if s.Author.Kind != domain.PrincipalHuman {
			continue
		}
		item := domain.TeamDecisionItem{DossierID: s.DossierID, Handle: byID[s.DossierID].Handle.Handle, Title: byID[s.DossierID].DisplayTitle()}
		if s.Scope != domain.SteerCancel && s.Scope != domain.SteerReactivate {
			item.Text = s.Summary
		}
		add(s.ID, s.Author.ID, string(s.Scope), s.CreatedAt, item, s.EventIDs...)
	}
	approvals := map[domain.ID][]domain.AuditRow{} // human approvals by dossier, to pair with the landing they caused
	for _, row := range rows {
		if row.Kind == domain.EventVerdictRecorded && row.DossierID != nil && row.Actor.Kind == domain.PrincipalHuman && decisions[row.EntityID] == domain.DecisionApprove {
			approvals[*row.DossierID] = append(approvals[*row.DossierID], row)
		}
	}
	paired := map[domain.ID]bool{} // approval events folded into a landing line
	for _, d := range byID {       // a confirmation is a delivery that landed: with a human approval just before it, one line; otherwise the fleet's
		if d.ConfirmedAt == nil || !metrics.InWindow(*d.ConfirmedAt, window) || !matches(domain.Principal{ID: d.Owner, Kind: domain.PrincipalHuman}, nil, d.ID) {
			continue
		}
		item := domain.TeamDecisionItem{DossierID: d.ID, Handle: d.Handle.Handle, Title: d.DisplayTitle()}
		var cause *domain.AuditRow
		for i, a := range approvals[d.ID] {
			if lag := d.ConfirmedAt.Sub(a.At); lag >= 0 && lag <= approvalLandingWindow && (cause == nil || a.At.After(cause.At)) {
				cause = &approvals[d.ID][i]
			}
		}
		if cause == nil {
			add(d.ID, fleetActor, "landed", *d.ConfirmedAt, item)
			continue
		}
		paired[cause.EventID] = true
		add(cause.EventID, cause.Actor.ID, "approve_landed", *d.ConfirmedAt, item, cause.EventID)
	}
	for _, row := range rows {
		if paired[row.EventID] {
			continue
		}
		if row.Kind == domain.EventL3JournalSet && row.EntityID == domain.KnownMemberID {
			if !metrics.InWindow(row.At, window) || !matches(row.Actor, nil, "") {
				continue
			}
			var summary string
			for _, ch := range row.Detail.Changes {
				if ch.Field == "known_summary" {
					_ = json.Unmarshal(ch.After, &summary)
				}
			}
			text := summary
			if row.Detail.ReasonCode != "" {
				if text != "" {
					text += " — " + row.Detail.ReasonCode
				} else {
					text = row.Detail.ReasonCode
				}
			}
			add(row.EventID, domain.ID(row.Actor.String()), "known", row.At, domain.TeamDecisionItem{Text: redact(text)}, row.EventID)
			continue
		}
		supervisorClosed := row.Kind == domain.EventOKRClosed && row.Actor.Kind == domain.PrincipalL3 && row.Detail.Relay == nil
		if row.Actor.Kind != domain.PrincipalHuman && !supervisorClosed || !metrics.InWindow(row.At, window) {
			continue
		}
		var dossierID domain.ID
		if row.DossierID != nil {
			dossierID = *row.DossierID
		}
		if !matches(row.Actor, nil, dossierID) {
			continue
		}
		item := domain.TeamDecisionItem{DossierID: dossierID, Handle: byID[dossierID].Handle.Handle, Title: byID[dossierID].DisplayTitle()}
		kind := ""
		switch row.Kind {
		case domain.EventVerdictRecorded:
			kind = string(decisions[row.EntityID])
			if kind == string(domain.DecisionApprove) {
				item.State = byID[dossierID].State
			}
		case domain.EventFindingActed:
			kind = "finding_acted"
		case domain.EventFindingDismissed:
			kind = "finding_dismissed"
		case domain.EventDossierMoved:
			kind = "move"
		case domain.EventOKRClosed, domain.EventOKRReopened, domain.EventOKRMoved:
			item.Handle = handles[row.EntityID]
			if row.Kind != domain.EventOKRMoved && row.EntityKind == domain.EntityKeyResult && row.Detail.ReasonCode != relayedGoalRevertedReason {
				item.Text = redact(row.Detail.ReasonCode)
			}
			kind = map[domain.EventKind]string{domain.EventOKRClosed: "close", domain.EventOKRReopened: "reopen", domain.EventOKRMoved: "move"}[row.Kind]
			if row.Kind == domain.EventOKRMoved && row.EntityKind == domain.EntityObjective {
				kind = "renumber"
			}
		}
		if kind != "" {
			actor := row.Actor.ID
			if supervisorClosed {
				actor = domain.ID(row.Actor.String())
			}
			add(row.EventID, actor, kind, row.At, item, row.EventID)
		}
	}
	slices.SortFunc(all, func(a, b domain.TeamDecision) int { return recentFirst(a.At, a.ID, b.At, b.ID) })
	out := []domain.TeamDecision{}
	type run struct {
		line   int       // index in out of the open line for this actor and kind
		oldest time.Time // the earliest decision folded into it so far
	}
	open := map[[2]string]*run{}
	for _, d := range all {
		key := [2]string{string(d.Actor), d.Kind}
		item := d.Items[0]
		if r := open[key]; r != nil && r.oldest.Sub(d.At) <= decisionMergeWindow {
			g := &out[r.line]
			if slices.Contains(g.Items, item) {
				g.EventIDs, r.oldest = append(g.EventIDs, d.EventIDs...), d.At
				continue
			}
			if item.Text == g.Items[0].Text { // the same reason (or none) shares one line
				g.Items, g.EventIDs, r.oldest = append(g.Items, item), append(g.EventIDs, d.EventIDs...), d.At
				continue
			}
		}
		open[key] = &run{line: len(out), oldest: d.At}
		out = append(out, d)
	}
	for i := range out {
		out[i].Total = len(out[i].Items)
	}
	return out, nil
}

func teamRelayedGoals(ctx context.Context, r store.Reader, rows []domain.AuditRow, filter TeamFilter, matchesMember func(domain.Principal, *domain.ID, domain.ID) bool) ([]domain.TeamRelayedGoalRow, error) {
	revertedAt := map[domain.ID]time.Time{}
	type indexedRow struct {
		idx int
		row domain.AuditRow
	}
	var relayed []indexedRow
	for i, row := range rows {
		if row.Detail.ReasonCode == relayedGoalRevertedReason && len(row.Detail.RelatedIDs) > 0 {
			if _, seen := revertedAt[row.Detail.RelatedIDs[0]]; !seen {
				revertedAt[row.Detail.RelatedIDs[0]] = row.At
			}
		}
		if row.Detail.Relay != nil && (row.EntityKind == domain.EntityObjective || row.EntityKind == domain.EntityKeyResult) {
			relayed = append(relayed, indexedRow{idx: i, row: row})
		}
	}
	if len(relayed) == 0 {
		return nil, nil
	}
	objs, err := r.Objectives(ctx)
	if err != nil {
		return nil, err
	}
	krs, err := r.KeyResults(ctx)
	if err != nil {
		return nil, err
	}
	handles := make(map[domain.ID]string, len(objs)+len(krs))
	titles := make(map[domain.ID]string, len(objs)+len(krs))
	for _, o := range objs {
		handles[o.ID], titles[o.ID] = o.Handle.Handle, o.Title
	}
	for _, kr := range krs {
		handles[kr.ID], titles[kr.ID] = kr.Handle.Handle, kr.Title
	}
	var out []domain.TeamRelayedGoalRow
	for _, item := range relayed {
		row := item.row
		onBehalf := row.Detail.Relay.OnBehalfOf
		if !metrics.InWindow(row.At, filter.Window) || !matchesMember(row.Actor, &onBehalf, "") {
			continue
		}
		quote, _ := domain.RedactText(row.Detail.Relay.Quote)
		title, _ := domain.RedactText(titles[row.EntityID])
		entry := domain.TeamRelayedGoalRow{
			EventID: row.EventID, Kind: row.Kind, EntityKind: row.EntityKind, EntityID: row.EntityID,
			Handle: handles[row.EntityID], Title: title, Actor: row.Actor, OnBehalfOf: onBehalf,
			SourceMsgID: row.Detail.Relay.SourceMsgID, Quote: quote, At: row.At,
		}
		if at, ok := revertedAt[row.EventID]; ok {
			entry.RevertedAt = &at
		} else {
			entry.Superseded = goalChangedSince(row, rows[item.idx+1:])
		}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b domain.TeamRelayedGoalRow) int { return recentFirst(a.At, a.EventID, b.At, b.EventID) })
	return out, nil
}
