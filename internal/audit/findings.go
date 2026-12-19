package audit

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// SubmitFindings validates drafts from a leased auditor run, enforces active dedupe, 4h per-(dossier, category)
// cooldown, 3/hr per-shard non-P0 cap, and 10/day per-L3 non-P0 cap (holding excess in dossier view; P0 uncapped)
// (SPEC §5.3–§5.4).
func (e *engine) SubmitFindings(ctx context.Context, tx store.Tx, run domain.Run, drafts []FindingDraft, now time.Time) ([]domain.AuditFinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.requireIDs(); err != nil {
		return nil, err
	}
	if run.ID == "" || run.Role != domain.RunAuditor {
		return nil, fmt.Errorf("audit: findings require an auditor run: %w", ErrInvalidInput)
	}
	if len(drafts) == 0 {
		return []domain.AuditFinding{}, nil
	}

	at := domain.UTC(now)
	policyPackVer := strings.TrimSpace(run.PolicyPackVer)
	if policyPackVer == "" {
		if policy, err := activeAuditorPolicy(ctx, tx); err != nil {
			return nil, fmt.Errorf("audit: resolve policy pack version: %w", err)
		} else if policy.PolicyPackVer != "" {
			policyPackVer = policy.PolicyPackVer
		} else {
			policyPackVer = "policy-v1"
		}
	}

	type preparedDraft struct {
		index        int
		dossier      domain.Dossier
		category     domain.AuditCategory
		severity     domain.Severity
		refs         []string
		evidenceHash domain.Hash
		dedupeKey    string
		action       string
		scope        string
		addressee    domain.ID
		shardKey     string
	}

	runActor := domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
	prepared := make([]preparedDraft, 0, len(drafts))
	dossierCache := make(map[domain.ID]domain.Dossier)
	for i, draft := range drafts {
		if draft.DossierID == "" {
			return nil, fmt.Errorf("audit: draft %d missing dossier_id: %w", i, ErrInvalidInput)
		}
		// Report-format/traceability drafts about the delivery's own "Approach:" close-out never
		// enter the finding lifecycle: they carry no owner decision (an L3 script auto-acks every
		// one), so filing them as findings only pads the false-positive side of precision (SPEC
		// §5.3, §5.5). Log an audit note in their place and move on to the next draft.
		if IsApproachReportFormatDraft(draft) {
			dID := draft.DossierID
			ev := e.event(domain.EventFindingNoted, domain.EntityFinding, e.ids.NewID(), &dID, runActor, at)
			ev.Detail.AuditCategory = draft.Category
			ev.Detail.ReasonCode = ReportFormatReasonCode
			ev.Detail.RelatedIDs = []domain.ID{run.ID}
			if err := tx.AppendEvent(ctx, ev); err != nil {
				return nil, fmt.Errorf("audit: note draft %d: %w", i, err)
			}
			continue
		}
		if !draft.Category.Valid() {
			return nil, fmt.Errorf("audit: draft %d invalid category %q: %w", i, draft.Category, ErrInvalidInput)
		}
		if !validFindingSeverity(draft.Severity) {
			return nil, fmt.Errorf("audit: draft %d invalid severity %q: %w", i, draft.Severity, ErrInvalidInput)
		}
		refs := cleanStrings(draft.EvidenceRefs)
		if len(refs) == 0 {
			return nil, fmt.Errorf("audit: draft %d requires non-empty evidence_refs: %w", i, ErrInvalidInput)
		}
		action := strings.TrimSpace(draft.RecommendedAction)
		if action == "" {
			return nil, fmt.Errorf("audit: draft %d requires non-empty recommended_action: %w", i, ErrInvalidInput)
		}
		d, ok := dossierCache[draft.DossierID]
		if !ok {
			var err error
			d, err = tx.Dossier(ctx, draft.DossierID)
			if err != nil {
				return nil, fmt.Errorf("audit: read dossier %s: %w", draft.DossierID, err)
			}
			dossierCache[draft.DossierID] = d
		}
		evHash := domain.EvidenceSetHash(refs)
		shardKey := "KR:" + string(d.KRID)
		if d.KRID == "" {
			shardKey = "dossier:" + string(d.ID)
		}
		prepared = append(prepared, preparedDraft{
			index:        i,
			dossier:      d,
			category:     draft.Category,
			severity:     draft.Severity,
			refs:         refs,
			evidenceHash: evHash,
			dedupeKey:    domain.FindingDedupeKey(d.ID, draft.Category, evHash),
			action:       action,
			scope:        strings.TrimSpace(draft.Scope),
			addressee:    normalizeAddressee(d.Owner),
			shardKey:     shardKey,
		})
	}

	// Rank within batch: P0 first (never capped), then P1 > P2, earliest input order first (SPEC §5.4).
	slices.SortStableFunc(prepared, func(a, b preparedDraft) int {
		return cmp.Or(cmp.Compare(findingSeverityRank(a.severity), findingSeverityRank(b.severity)), cmp.Compare(a.index, b.index))
	})

	existing, err := tx.AuditFindings(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("audit: read existing findings: %w", err)
	}

	type cooldownKey struct {
		dossierID domain.ID
		category  domain.AuditCategory
	}
	activeDedupe := make(map[string]bool)
	latestByPair := make(map[cooldownKey]time.Time)
	shardHourlyNonP0 := make(map[string]int)
	addresseeDailyNonP0 := make(map[domain.ID]int)

	hourCutoff := at.Add(-time.Hour)
	dayStart := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
	dayEnd := dayStart.Add(24 * time.Hour)

	for _, f := range existing {
		if f.State == domain.FindingOpen || f.State == domain.FindingAcknowledged {
			activeDedupe[f.DedupeKey] = true
		}
		ck := cooldownKey{dossierID: f.DossierID, category: f.Category}
		if prev, ok := latestByPair[ck]; !ok || f.CreatedAt.After(prev) {
			latestByPair[ck] = f.CreatedAt
		}
		if f.Severity != domain.SeverityP0 {
			if f.CreatedAt.After(hourCutoff) && !f.CreatedAt.After(at) {
				shardHourlyNonP0[f.ShardKey]++
			}
			if !f.CreatedAt.Before(dayStart) && f.CreatedAt.Before(dayEnd) && !f.HeldFromDigest {
				addresseeDailyNonP0[f.Addressee]++
			}
		}
	}

	created := make([]domain.AuditFinding, 0, len(prepared))
	for _, p := range prepared {
		// 1. Active dedupe suppression (SPEC §5.4).
		if activeDedupe[p.dedupeKey] {
			continue
		}
		// 2. 4h per-(dossier, category) cooldown (SPEC §5.4).
		ck := cooldownKey{dossierID: p.dossier.ID, category: p.category}
		if prev, ok := latestByPair[ck]; ok && at.Sub(prev) < FindingCooldown && !at.Before(prev) {
			continue
		}
		// 3. Per-shard 3/hr cap on non-P0 findings (P0 is never capped; SPEC §5.4).
		if p.severity != domain.SeverityP0 && shardHourlyNonP0[p.shardKey] >= PerShardHourlyCap {
			continue
		}
		// 4. Per-L3 daily cap of 10 non-P0 findings; excess persisted held in dossier view (SPEC §5.4).
		held := false
		if p.severity != domain.SeverityP0 && addresseeDailyNonP0[p.addressee] >= PerL3DailyNonP0Cap {
			held = true
		}

		finding := domain.AuditFinding{
			ID:                e.ids.NewID(),
			DossierID:         p.dossier.ID,
			Category:          p.category,
			Severity:          p.severity,
			EvidenceRefs:      p.refs,
			EvidenceHash:      p.evidenceHash,
			DedupeKey:         p.dedupeKey,
			RecommendedAction: p.action,
			Scope:             p.scope,
			Addressee:         p.addressee,
			ShardKey:          p.shardKey,
			AuditorRunID:      run.ID,
			PolicyPackVer:     policyPackVer,
			State:             domain.FindingOpen,
			HeldFromDigest:    held,
			CreatedAt:         at,
			ExpiresAt:         at.Add(FindingTTL),
		}
		dID := finding.DossierID
		ev := e.event(domain.EventFindingOpened, domain.EntityFinding, finding.ID, &dID, runActor, at)
		ev.Detail.RelatedIDs = []domain.ID{run.ID}
		ev.Detail.AuditCategory = finding.Category
		ev.Detail.ReasonCode = string(finding.Severity)
		if err := tx.InsertAuditFinding(ctx, finding, ev); err != nil {
			return nil, fmt.Errorf("audit: insert finding %s: %w", finding.ID, err)
		}

		activeDedupe[finding.DedupeKey] = true
		latestByPair[ck] = at
		if finding.Severity != domain.SeverityP0 {
			shardHourlyNonP0[finding.ShardKey]++
			if !finding.HeldFromDigest {
				addresseeDailyNonP0[finding.Addressee]++
			}
		}
		created = append(created, finding)
	}
	return created, nil
}

// DecideFinding applies open -> acknowledged -> acted|dismissed and records dismissal provenance (SPEC §5.3).
func (e *engine) DecideFinding(ctx context.Context, tx store.Tx, actor domain.Principal, dec FindingDecision, now time.Time) (domain.AuditFinding, error) {
	if err := ctx.Err(); err != nil {
		return domain.AuditFinding{}, err
	}
	if err := e.requireIDs(); err != nil {
		return domain.AuditFinding{}, err
	}
	if actor.ID == "" || (actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3) {
		return domain.AuditFinding{}, fmt.Errorf("audit: finding decisions require human or L3 actor: %w", ErrForbidden)
	}
	if dec.FindingID == "" {
		return domain.AuditFinding{}, fmt.Errorf("audit: finding_id is required: %w", ErrInvalidInput)
	}
	if dec.Action != domain.FindingAcknowledged && dec.Action != domain.FindingActed && dec.Action != domain.FindingDismissed {
		return domain.AuditFinding{}, fmt.Errorf("audit: unsupported finding action %q: %w", dec.Action, ErrInvalidInput)
	}

	current, err := tx.AuditFinding(ctx, dec.FindingID)
	if err != nil {
		return domain.AuditFinding{}, fmt.Errorf("audit: read finding %s: %w", dec.FindingID, err)
	}
	if !findingTransitionAllowed(current.State, dec.Action) {
		return domain.AuditFinding{}, fmt.Errorf("audit: cannot transition finding %s from %s to %s: %w",
			current.ID, current.State, dec.Action, ErrInvalidTransition)
	}

	at := laterTime(now, current.CreatedAt)
	updated := current
	updated.State = dec.Action
	decider := actor
	updated.DecisionBy = &decider

	var evKind domain.EventKind
	reason := strings.TrimSpace(dec.Reason)
	switch dec.Action {
	case domain.FindingAcknowledged:
		updated.DecidedAt = nil
		updated.DismissalSource = ""
		evKind = domain.EventFindingAcknowledged
	case domain.FindingActed:
		decidedAt := at
		updated.DecidedAt = &decidedAt
		updated.DismissalSource = ""
		evKind = domain.EventFindingActed
	case domain.FindingDismissed:
		decidedAt := at
		updated.DecidedAt = &decidedAt
		srcMsg := strings.TrimSpace(dec.SourceMsgID)
		quote := strings.TrimSpace(dec.Quote)
		updated.SourceMsgID = srcMsg
		updated.Quote = quote
		if actor.Kind == domain.PrincipalHuman || (srcMsg != "" && quote != "") {
			updated.DismissalSource = domain.DismissalHumanVerbatim
		} else {
			updated.DismissalSource = domain.DismissalL3Provisional
		}
		if reason == "" {
			reason = string(updated.DismissalSource)
		}
		evKind = domain.EventFindingDismissed
	}

	dID := updated.DossierID
	ev := e.event(evKind, domain.EntityFinding, updated.ID, &dID, actor, at)
	ev.Detail.AuditCategory = updated.Category
	ev.Detail.ReasonCode = reason
	ev.Detail.Action = dec.Mark
	if err := tx.UpdateAuditFinding(ctx, current.State, updated, ev); err != nil {
		return domain.AuditFinding{}, fmt.Errorf("audit: update finding %s: %w", updated.ID, err)
	}
	return updated, nil
}

// ExpireFindings expires open or acknowledged findings at or past ExpiresAt (72h TTL) (SPEC §5.3).
func (e *engine) ExpireFindings(ctx context.Context, tx store.Tx, now time.Time) ([]domain.AuditFinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.requireIDs(); err != nil {
		return nil, err
	}
	at := domain.UTC(now)

	findings, err := tx.AuditFindings(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("audit: read findings for expiry: %w", err)
	}
	ordered := slices.Clone(findings)
	slices.SortFunc(ordered, func(a, b domain.AuditFinding) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})

	expired := []domain.AuditFinding{}
	for _, f := range ordered {
		if f.State != domain.FindingOpen && f.State != domain.FindingAcknowledged {
			continue
		}
		if at.Before(f.ExpiresAt) {
			continue
		}
		prevState := f.State
		decidedAt := laterTime(at, f.CreatedAt)
		decider := kernelActor
		updated := f
		updated.State = domain.FindingExpired
		updated.DecisionBy = &decider
		updated.DecidedAt = &decidedAt
		updated.DismissalSource = ""

		dID := updated.DossierID
		ev := e.event(domain.EventFindingExpired, domain.EntityFinding, updated.ID, &dID, kernelActor, decidedAt)
		ev.Detail.AuditCategory = updated.Category
		ev.Detail.ReasonCode = "finding_ttl_expired"
		if err := tx.UpdateAuditFinding(ctx, prevState, updated, ev); err != nil {
			return nil, fmt.Errorf("audit: expire finding %s: %w", updated.ID, err)
		}
		expired = append(expired, updated)
	}
	return expired, nil
}

func validFindingSeverity(s domain.Severity) bool {
	return s == domain.SeverityP0 || s == domain.SeverityP1 || s == domain.SeverityP2
}

func findingSeverityRank(s domain.Severity) int {
	switch s {
	case domain.SeverityP0:
		return 0
	case domain.SeverityP1:
		return 1
	case domain.SeverityP2:
		return 2
	default:
		return 3
	}
}

func findingTransitionAllowed(from, to domain.FindingState) bool {
	switch from {
	case domain.FindingOpen:
		return to == domain.FindingAcknowledged || to == domain.FindingActed || to == domain.FindingDismissed
	case domain.FindingAcknowledged:
		return to == domain.FindingActed || to == domain.FindingDismissed
	default:
		return false
	}
}
