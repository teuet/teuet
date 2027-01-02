package inbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// kernelActor matches the L0 principal used by the kernel and work packages.
// Audit rows for timeouts and digests are attributed to that actor.
var kernelActor = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}

const timeoutNotApproved = "timeout_not_approved"

// inboxAuditKinds are the events that support an inbox projection (SPEC §5.1, §5.3, §7.4, §14.2).
var inboxAuditKinds = []domain.EventKind{
	domain.EventAskOpened,
	domain.EventAlertOpened,
	domain.EventAlertResolved,
	domain.EventDetectorAlert,
	domain.EventFindingOpened,
	domain.EventFindingAcknowledged,
}

type router struct {
	ids domain.IDGenerator
}

func (r *router) Aggregate(ctx context.Context, rd store.Reader, now time.Time) ([]domain.InboxGroup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	asks, err := rd.PendingAsks(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Asks: %w", err)
	}
	open := domain.AlertOpen
	alerts, err := rd.Alerts(ctx, &open)
	if err != nil {
		return nil, fmt.Errorf("read alerts: %w", err)
	}
	findings, err := rd.PendingFindings(ctx)
	if err != nil {
		return nil, fmt.Errorf("read audit findings: %w", err)
	}
	var ids []domain.ID
	for _, a := range asks {
		ids = append(ids, a.ID)
	}
	for _, a := range alerts {
		ids = append(ids, a.ID)
	}
	for _, f := range findings {
		ids = append(ids, f.ID)
	}
	var rows []domain.AuditRow
	if len(ids) > 0 {
		if rows, err = rd.Audit(ctx, store.AuditFilter{EntityIDs: ids, Kinds: inboxAuditKinds}); err != nil {
			return nil, fmt.Errorf("read inbox evidence: %w", err)
		}
	}
	alertAddressees, err := sharedAlertAddressees(ctx, rd, alerts)
	if err != nil {
		return nil, err
	}
	return buildGroups(asks, alerts, findings, rows, alertAddressees, now.UTC()), nil
}

// ItemStatusGroups projects inbox entries that can decorate an item line. Group
// evidence belongs to the inbox view and is not part of that line.
func ItemStatusGroups(ctx context.Context, rd store.Reader, id domain.ID, itemAsks []domain.Ask, now time.Time) ([]domain.InboxGroup, error) {
	alerts, err := rd.DossierAlerts(ctx, id)
	if err != nil {
		return nil, err
	}
	findings, err := rd.AuditFindings(ctx, &id)
	if err != nil {
		return nil, err
	}
	findings = slices.DeleteFunc(findings, func(f domain.AuditFinding) bool { return !f.ForSupervisor() })
	asks := slices.Clone(itemAsks)
	roots := make(map[string]bool)
	routed := make(map[domain.ID]domain.Ask)
	for _, a := range asks {
		routed[a.ID] = a
		if a.State == domain.AskOpen || a.KeepsWaiting(itemAsks, id) {
			roots[a.RootCauseKey] = true
		}
	}
	for _, a := range alerts {
		roots[a.RootCauseKey] = true
	}
	for _, f := range findings {
		roots[findingRootCauseKey(f)] = true
	}
	delete(roots, "")
	if len(roots) > 0 {
		keys := slices.Sorted(maps.Keys(roots))
		var signIns []string
		for _, root := range keys {
			if pool, ok := strings.CutPrefix(root, string(domain.AlertCredentialInvalid)+":"); ok {
				signIns = append(signIns, domain.SignInNoticeTopic+":"+pool+":")
			}
		}
		otherAsks, otherAlerts, otherFindings, err := rd.InboxPeers(ctx, keys, signIns)
		if err != nil {
			return nil, err
		}
		for _, a := range otherAsks {
			if _, ok := routed[a.ID]; !ok {
				asks = append(asks, a)
			}
		}
		alerts = mergeInboxRows(alerts, otherAlerts, func(a domain.Alert) domain.ID { return a.ID })
		findings = mergeInboxRows(findings, otherFindings, func(f domain.AuditFinding) domain.ID { return f.ID })
	}
	recipients, err := sharedAlertAddressees(ctx, rd, alerts)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(buildGroups(asks, alerts, findings, nil, recipients, now.UTC()), func(g domain.InboxGroup) bool {
		return !slices.Contains(g.DossierIDs, id)
	}), nil
}

func mergeInboxRows[T any](item, peers []T, id func(T) domain.ID) []T {
	seen := make(map[domain.ID]bool, len(item))
	for _, row := range item {
		seen[id(row)] = true
	}
	for _, row := range peers {
		if !seen[id(row)] {
			item = append(item, row)
		}
	}
	return item
}

// sharedAlertAddressees resolves the affected item owners for shared base_broken alerts stored
// without a single-person addressee so one ledger alert reaches every affected owner's inbox.
func sharedAlertAddressees(ctx context.Context, rd store.Reader, alerts []domain.Alert) (map[domain.ID][]domain.ID, error) {
	var out map[domain.ID][]domain.ID
	for _, alert := range alerts {
		if alert.State != domain.AlertOpen || alert.Kind != domain.AlertBaseBroken || len(alert.DossierIDs) == 0 {
			continue
		}
		if alert.Addressee != "" && alert.Addressee != domain.L0ActorID && alert.Addressee != "operator" {
			continue
		}
		var owners []domain.ID
		for _, id := range alert.DossierIDs {
			d, err := rd.Dossier(ctx, id)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				return nil, fmt.Errorf("read alert dossier %s: %w", id, err)
			}
			if d.Owner != "" {
				owners = append(owners, d.Owner)
			}
		}
		if owners = domain.OrderedIDs(owners); len(owners) > 0 {
			if out == nil {
				out = make(map[domain.ID][]domain.ID)
			}
			out[alert.ID] = owners
		}
	}
	return out, nil
}

func (r *router) Timeouts(ctx context.Context, tx store.Tx, lifecycle Lifecycle, now time.Time) (TimeoutResult, error) {
	if err := ctx.Err(); err != nil {
		return TimeoutResult{}, err
	}
	at := domain.UTC(now)
	asks, err := tx.Asks(ctx, nil)
	if err != nil {
		return TimeoutResult{}, fmt.Errorf("read Asks: %w", err)
	}
	due := make([]domain.Ask, 0)
	for _, ask := range asks {
		if ask.State == domain.AskOpen && !at.Before(ask.Deadline) {
			due = append(due, ask)
		}
	}
	slices.SortFunc(due, func(a, b domain.Ask) int { return cmp.Compare(a.ID, b.ID) })
	if len(due) == 0 {
		return TimeoutResult{TimedOut: []domain.Ask{}}, nil
	}
	needsLifecycle := false
	for _, ask := range due {
		effect, _, err := timeoutAction(ask)
		if err != nil {
			return TimeoutResult{}, err
		}
		if effect != timeoutRecord {
			needsLifecycle = true
		}
	}
	if needsLifecycle && lifecycle == nil {
		return TimeoutResult{}, errors.New("ask timeout lifecycle is not configured")
	}
	if r.ids == nil {
		return TimeoutResult{}, errors.New("inbox ID generator is not configured")
	}

	timedOut := make([]domain.Ask, 0, len(due))
	for _, ask := range due {
		event := r.event(domain.EventAskTimedOut, domain.EntityAsk, ask.ID, at)
		closed, err := TimeoutAsk(ctx, tx, lifecycle, ask, event)
		if err != nil {
			return TimeoutResult{}, err
		}
		timedOut = append(timedOut, closed)
	}
	return TimeoutResult{TimedOut: timedOut}, nil
}

func (r *router) Digest(ctx context.Context, tx store.Tx, req DigestRequest) (DigestResult, error) {
	if err := ctx.Err(); err != nil {
		return DigestResult{}, err
	}
	if err := validateDigest(req); err != nil {
		return DigestResult{}, err
	}
	if req.Notify == nil {
		return DigestResult{}, nil
	}
	if r.ids == nil {
		return DigestResult{}, errors.New("inbox ID generator is not configured")
	}
	if existing, err := findDigest(ctx, tx, req); err != store.ErrNotFound {
		return existing, err
	}

	groups, err := r.Aggregate(ctx, tx, req.Now)
	if err != nil {
		return DigestResult{}, err
	}
	mine := make([]domain.InboxGroup, 0)
	for _, group := range groups {
		if group.Addressee == req.Addressee {
			mine = append(mine, group)
		}
	}
	itemCount, tier, text := digestSummary(req, mine)
	if req.Headline != nil {
		text = req.Headline() + "\n" + text
	}
	if req.Supplement != nil {
		if line := req.Supplement(); line != "" {
			text += "\n" + line
		}
	}

	at := domain.UTC(req.Now)
	const reason = "delivery_pending"
	digest := domain.Digest{
		ID: r.ids.NewID(), Kind: req.Kind, Addressee: req.Addressee,
		PeriodKey: req.PeriodKey, ItemCount: itemCount, Unavailable: reason, SentAt: at,
	}
	sent := r.event(domain.EventDigestSent, domain.EntityDigest, digest.ID, at)
	sent.Detail.ReasonCode = reason
	if err := tx.InsertDigest(ctx, digest, sent); err != nil {
		if errors.Is(err, store.ErrConflict) {
			if existing, err := findDigest(ctx, tx, req); err != store.ErrNotFound {
				return existing, err
			}
			return DigestResult{}, fmt.Errorf("digest %s %s for %s: %w", req.Kind, req.PeriodKey, req.Addressee, store.ErrConflict)
		}
		return DigestResult{}, fmt.Errorf("record digest: %w", err)
	}
	ev := r.event(domain.EventInboxPushRequested, domain.EntityDigest, digest.ID, at)
	if err := QueuePush(ctx, tx, ev, tier, text, req.Recipient); err != nil {
		return DigestResult{}, err
	}
	return DigestResult{Created: true, Digest: digest}, nil
}

func findDigest(ctx context.Context, tx store.Tx, req DigestRequest) (DigestResult, error) {
	existing, err := tx.Digests(ctx, req.Kind)
	if err != nil {
		return DigestResult{}, fmt.Errorf("read digests: %w", err)
	}
	for _, digest := range existing {
		if digest.Addressee == req.Addressee && digest.PeriodKey == req.PeriodKey {
			return DigestResult{Digest: digest}, nil
		}
	}
	return DigestResult{}, store.ErrNotFound
}

// TimeoutAsk closes an open question and applies its default in the same transaction.
// The caller supplies the audit identity and time for a sweep or an addressee's withdrawal.
func TimeoutAsk(ctx context.Context, tx store.Tx, lifecycle Lifecycle, ask domain.Ask, event domain.AuditRow) (domain.Ask, error) {
	action, reason, err := timeoutAction(ask)
	if err != nil {
		return domain.Ask{}, err
	}
	at := event.At
	closedAt := at
	if closedAt.Before(ask.OpenedAt) {
		closedAt = domain.UTC(ask.OpenedAt)
		event.At = closedAt
	}
	ask.State = domain.AskTimedOut
	ask.AnswerOption = nil
	ask.AnswerVerdict = nil
	ask.ClosedAt = &closedAt
	event.DossierID = domain.FirstIDPtr(ask.DossierIDs)
	event.Detail.RelatedIDs = append([]domain.ID{}, ask.DossierIDs...)
	event.Detail.ReasonCode = reason
	if err := tx.UpdateAsk(ctx, domain.AskOpen, ask, event); err != nil {
		return domain.Ask{}, fmt.Errorf("time out Ask %s: %w", ask.ID, err)
	}
	if err := applyTimeout(ctx, tx, lifecycle, ask, action, at); err != nil {
		return domain.Ask{}, err
	}
	return ask, nil
}

func (r *router) event(kind domain.EventKind, entity domain.EntityKind, id domain.ID, at time.Time) domain.AuditRow {
	return domain.AuditRow{
		EventID: r.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id,
		Actor: kernelActor, At: at,
	}
}

type timeoutEffect int

const (
	timeoutRecord timeoutEffect = iota
	timeoutPark
	timeoutEscalate
)

func timeoutAction(ask domain.Ask) (timeoutEffect, string, error) {
	switch ask.TimeoutDefault {
	case "", domain.TimeoutKeepWaiting:
		return timeoutRecord, string(domain.TimeoutKeepWaiting), nil
	case domain.TimeoutPark:
		return timeoutPark, string(domain.TimeoutPark), nil
	case domain.TimeoutRouteToDeputy:
		return timeoutEscalate, string(domain.TimeoutRouteToDeputy), nil
	case domain.TimeoutTakeFallback:
		if neverApprove(ask.Kind) {
			// Q1: authorization and irreversible actions are never executed by timeout.
			return timeoutEscalate, timeoutNotApproved, nil
		}
		return timeoutEscalate, string(domain.TimeoutTakeFallback), nil
	default:
		return 0, "", fmt.Errorf("unsupported Ask timeout %q", ask.TimeoutDefault)
	}
}

func neverApprove(kind domain.AskKind) bool {
	return kind == domain.AskAuthorization || kind == domain.AskIrreversibleRisk
}

func applyTimeout(ctx context.Context, tx store.Tx, lifecycle Lifecycle, ask domain.Ask, effect timeoutEffect, at time.Time) error {
	switch effect {
	case timeoutRecord:
		return nil
	case timeoutEscalate:
		if err := lifecycle.EscalateAskTimeout(ctx, tx, ask, at); err != nil {
			return fmt.Errorf("escalate Ask %s: %w", ask.ID, err)
		}
		return nil
	case timeoutPark:
		for _, id := range domain.OrderedIDs(ask.DossierIDs) {
			dossier, err := tx.Dossier(ctx, id)
			if err != nil {
				return fmt.Errorf("read dossier %s: %w", id, err)
			}
			if !parkable(dossier.State) {
				continue
			}
			if err := lifecycle.ParkForAskTimeout(ctx, tx, id, ask.ID, at); err != nil {
				return fmt.Errorf("park dossier %s for Ask %s: %w", id, ask.ID, err)
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported Ask timeout effect for %s", ask.ID)
	}
}

func parkable(state domain.DossierState) bool {
	switch state {
	case domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered:
		return true
	default:
		return false
	}
}

func validateDigest(req DigestRequest) error {
	switch req.Kind {
	case DigestDaily, DigestP1Batch:
	default:
		return fmt.Errorf("unsupported digest kind %q", req.Kind)
	}
	if req.Addressee == "" {
		return errors.New("digest requires an addressee")
	}
	if req.PeriodKey == "" {
		return errors.New("digest requires a period key")
	}
	if req.Now.IsZero() {
		return errors.New("digest requires a timestamp")
	}
	return nil
}

func digestSummary(req DigestRequest, groups []domain.InboxGroup) (int, domain.InboxTier, string) {
	var p0, p1, fyi int
	for _, group := range groups {
		switch group.Tier {
		case domain.InboxP0:
			p0++
		case domain.InboxP1:
			p1++
		default:
			fyi++
		}
	}
	count := len(groups)
	if req.Kind == DigestP1Batch {
		count = p1
	}
	tier := domain.InboxP1
	if p0 > 0 {
		tier = domain.InboxP0
	}
	text := fmt.Sprintf("%s %s addressee=%s items=%d p0=%d p1=%d fyi=%d",
		req.Kind, req.PeriodKey, req.Addressee, count, p0, p1, fyi)
	return count, tier, text
}

type groupKey struct {
	addressee domain.ID
	cause     string
	item      domain.ID
}

func buildGroups(asks []domain.Ask, alerts []domain.Alert, findings []domain.AuditFinding, rows []domain.AuditRow, alertAddressees map[domain.ID][]domain.ID, now time.Time) []domain.InboxGroup {
	askEvents := map[domain.ID][]domain.ID{}
	alertEvents := map[domain.ID][]domain.ID{}
	findingEvents := map[domain.ID][]domain.ID{}
	for _, row := range rows {
		switch row.EntityKind {
		case domain.EntityAsk:
			askEvents[row.EntityID] = append(askEvents[row.EntityID], row.EventID)
		case domain.EntityAlert:
			alertEvents[row.EntityID] = append(alertEvents[row.EntityID], row.EventID)
		case domain.EntityFinding:
			findingEvents[row.EntityID] = append(findingEvents[row.EntityID], row.EventID)
		}
	}

	groups := []domain.InboxGroup{}
	index := map[groupKey]int{}
	add := func(key groupKey, tier domain.InboxTier) *domain.InboxGroup {
		if i, ok := index[key]; ok {
			group := &groups[i]
			if tier.Rank() < group.Tier.Rank() {
				group.Tier = tier
			}
			return group
		}
		index[key] = len(groups)
		groups = append(groups, domain.InboxGroup{
			Addressee: key.addressee, RootCauseKey: key.cause, Tier: tier,
			Asks: []domain.Ask{}, Alerts: []domain.Alert{},
			DossierIDs: []domain.ID{}, Evidence: domain.EmptyEvidence(),
		})
		return &groups[len(groups)-1]
	}

	orderedAsks := slices.Clone(asks)
	slices.SortFunc(orderedAsks, func(a, b domain.Ask) int { return cmp.Compare(a.ID, b.ID) })
	for _, ask := range orderedAsks {
		if ask.State != domain.AskOpen {
			if !ask.KeepsWaiting(asks, "") {
				continue
			}
			if len(ask.DossierIDs) > 1 {
				ask.DossierIDs = slices.DeleteFunc(slices.Clone(ask.DossierIDs), func(id domain.ID) bool {
					return !ask.KeepsWaiting(asks, id)
				})
			}
			ask.SupervisorSince = nil
			ask.OwnerReason = "The deadline passed. The question still needs your answer."
		}
		key := groupKey{addressee: ask.Addressee, cause: ask.RootCauseKey}
		if key.cause == "" {
			key.item = ask.ID
		}
		group := add(key, EffectiveAskTier(ask, now))
		if ask.DossierIDs == nil {
			ask.DossierIDs = []domain.ID{}
		}
		if ask.Options == nil {
			ask.Options = []string{}
		}
		group.Asks = append(group.Asks, ask)
		group.DossierIDs = append(group.DossierIDs, ask.DossierIDs...)
		group.Evidence.EventIDs = append(group.Evidence.EventIDs, askEvents[ask.ID]...)
	}

	// Prefer the sign-in instructions while the link is open. Keep the credential
	// alert in the ledger so the failure is still shown after the link expires.
	signIns := make(map[groupKey]bool)
	for _, alert := range alerts {
		if alert.Kind != domain.AlertNotice || alert.State != domain.AlertOpen {
			continue
		}
		rest, ok := strings.CutPrefix(alert.RootCauseKey, domain.SignInNoticeTopic+":")
		if end := strings.LastIndexByte(rest, ':'); ok && end > 0 {
			signIns[groupKey{addressee: alert.Addressee, cause: string(domain.AlertCredentialInvalid) + ":" + rest[:end]}] = true
		}
	}
	orderedAlerts := slices.Clone(alerts)
	slices.SortFunc(orderedAlerts, func(a, b domain.Alert) int { return cmp.Compare(a.ID, b.ID) })
	for _, alert := range orderedAlerts {
		if alert.State != domain.AlertOpen {
			continue
		}
		if alert.DossierIDs == nil {
			alert.DossierIDs = []domain.ID{}
		}
		recipients := alertAddressees[alert.ID]
		if len(recipients) == 0 {
			recipients = []domain.ID{alert.Addressee}
		}
		for _, addressee := range recipients {
			key := groupKey{addressee: addressee, cause: alert.RootCauseKey}
			if alert.Kind == domain.AlertCredentialInvalid && signIns[key] {
				continue
			}
			if key.cause == "" {
				key.item = alert.ID
			}
			group := add(key, effectiveAlertTier(alert))
			group.Alerts = append(group.Alerts, alert)
			group.DossierIDs = append(group.DossierIDs, alert.DossierIDs...)
			group.Evidence.EventIDs = append(group.Evidence.EventIDs, alertEvents[alert.ID]...)
		}
	}

	orderedFindings := slices.Clone(findings)
	slices.SortFunc(orderedFindings, func(a, b domain.AuditFinding) int { return cmp.Compare(a.ID, b.ID) })
	for _, finding := range orderedFindings {
		tier, include := effectiveFindingTier(finding)
		if !include {
			continue
		}
		key := groupKey{addressee: finding.Addressee, cause: findingRootCauseKey(finding)}
		if key.cause == "" {
			key.item = finding.ID
		}
		group := add(key, tier)
		if finding.EvidenceRefs == nil {
			finding.EvidenceRefs = []string{}
		}
		group.Findings = append(group.Findings, finding)
		if finding.DossierID != "" {
			group.DossierIDs = append(group.DossierIDs, finding.DossierID)
		}
		group.Evidence.EventIDs = append(group.Evidence.EventIDs, findingEvents[finding.ID]...)
	}

	for i := range groups {
		groups[i].DossierIDs = domain.OrderedIDs(groups[i].DossierIDs)
		groups[i].Evidence.EventIDs = domain.OrderedIDs(groups[i].Evidence.EventIDs)
	}
	slices.SortStableFunc(groups, func(a, b domain.InboxGroup) int {
		return cmp.Or(
			cmp.Compare(a.Tier.Rank(), b.Tier.Rank()),
			cmp.Compare(a.Addressee, b.Addressee),
			cmp.Compare(a.RootCauseKey, b.RootCauseKey),
			cmp.Compare(groupTie(a), groupTie(b)),
		)
	})
	return groups
}

// EffectiveAskTier returns the inbox tier for an Ask at now.
func EffectiveAskTier(ask domain.Ask, now time.Time) domain.InboxTier {
	tier := ask.Tier
	if tier != domain.InboxP0 && tier != domain.InboxP1 && tier != domain.InboxFYI {
		tier = domain.InboxP1
	}
	// Irreversible-risk Asks due before the next P1 digest are an immediate push (SPEC §7.4).
	if ask.Kind == domain.AskIrreversibleRisk && !ask.Deadline.After(now.Add(P1DigestInterval)) {
		tier = domain.InboxP0
	}
	return tier
}

func effectiveAlertTier(alert domain.Alert) domain.InboxTier {
	switch alert.Kind {
	case domain.AlertDeadman, domain.AlertBudgetStop, domain.AlertCredentialInvalid:
		return domain.InboxP0
	}
	switch alert.Tier {
	case domain.InboxP0, domain.InboxP1, domain.InboxFYI:
		return alert.Tier
	}
	return domain.InboxP1
}

// effectiveFindingTier routes the findings that wait for the supervisor into the inbox (SPEC §5.3, §7.4).
func effectiveFindingTier(finding domain.AuditFinding) (domain.InboxTier, bool) {
	if finding.Severity == domain.SeverityP0 {
		return domain.InboxP0, finding.ForSupervisor()
	}
	return domain.InboxP1, finding.ForSupervisor()
}

func findingRootCauseKey(finding domain.AuditFinding) string {
	if finding.PassedOn() {
		return "closed_findings:" + finding.ShardKey
	}
	if finding.DossierID == "" || finding.Category == "" {
		return ""
	}
	return fmt.Sprintf("audit:%s:%s", finding.Category, finding.DossierID)
}

func groupTie(group domain.InboxGroup) domain.ID {
	if len(group.Asks) > 0 {
		return group.Asks[0].ID
	}
	if len(group.Alerts) > 0 {
		return group.Alerts[0].ID
	}
	if len(group.Findings) > 0 {
		return group.Findings[0].ID
	}
	return ""
}
