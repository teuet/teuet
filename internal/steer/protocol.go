package steer

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func validateRequest(actor domain.Principal, req Request, canVerifyRelay bool) error {
	// A run is L2, which only adds a line to a running worker (SPEC §4.2).
	if strings.TrimSpace(string(actor.ID)) == "" || (actor.Kind != domain.PrincipalHuman && actor.Kind != domain.PrincipalL3 &&
		(actor.Kind != domain.PrincipalRun || !req.Live)) {
		return fmt.Errorf("a human or L3 principal is required to steer")
	}
	if req.OnBehalfOf != nil || req.SourceMsgID != "" {
		if !canVerifyRelay {
			return fmt.Errorf("relayed steers require verified provenance, which this build cannot verify yet")
		}
		if actor.Kind != domain.PrincipalL3 || req.OnBehalfOf == nil || strings.TrimSpace(string(*req.OnBehalfOf)) == "" || strings.TrimSpace(req.SourceMsgID) == "" {
			return fmt.Errorf("relayed steers require an L3 actor, human on_behalf_of, and source_msg_id")
		}
	}
	if req.DossierID == "" {
		return fmt.Errorf("a dossier is required to steer")
	}
	if req.Scope == domain.SteerInfo {
		if req.Kind != domain.SteerAppendOnly || len(req.Overrides) != 0 || req.ResolvesConflictID != nil {
			return fmt.Errorf("an info steer is append-only and cannot override or resolve a contest")
		}
	} else {
		if req.Live || req.TargetRunID != nil {
			return fmt.Errorf("only an info steer can be live")
		}
		if req.Kind != domain.SteerStateMutating || req.BaseRev == nil || *req.BaseRev < 1 {
			return fmt.Errorf("a state-mutating steer requires a positive base revision")
		}
	}

	payload := req.Payload
	if len(payload.Invalidates) > 0 && req.Scope != domain.SteerApproach {
		return fmt.Errorf("only an approach steer can invalidate runs")
	}
	if payload.RepoTargets != nil && req.Scope != domain.SteerGoalAcceptance {
		return fmt.Errorf("only a goal_acceptance steer can replace repository targets")
	}
	if payload.DependsOn != nil && req.Scope != domain.SteerGoalAcceptance {
		return fmt.Errorf("only a goal_acceptance steer can replace dependencies")
	}
	if tier := payload.MinModelTier; tier != nil {
		if req.Scope != domain.SteerGoalAcceptance {
			return fmt.Errorf("only a goal_acceptance steer can change the minimum model tier")
		}
		if !tier.Valid() && *tier != domain.SteerClearModelTier {
			return fmt.Errorf("invalid minimum model tier %q", *tier)
		}
	}
	if payload.RequiredCapabilities != nil {
		if req.Scope != domain.SteerGoalAcceptance {
			return fmt.Errorf("only a goal_acceptance steer can change required capabilities")
		}
		if _, err := domain.RoutingEntries(*payload.RequiredCapabilities); err != nil {
			return err
		}
	}
	fields := 0
	for _, present := range []bool{payload.Note != nil, payload.Intent != nil, payload.Approach != nil, payload.Priority != nil, payload.Park != nil} {
		if present {
			fields++
		}
	}
	switch req.Scope {
	case domain.SteerInfo:
		if fields == 1 && payload.Note != nil && strings.TrimSpace(*payload.Note) != "" {
			return nil
		}
	case domain.SteerGoalAcceptance:
		routingOnly := fields == 0 && payload.RepoTargets == nil && payload.DependsOn == nil &&
			(payload.RequiredCapabilities != nil || payload.MinModelTier != nil)
		if routingOnly {
			return nil
		}
		if fields == 1 && payload.Intent != nil {
			if err := validateIntent(*payload.Intent); err != nil {
				return err
			}
			return validateRepoTargets(payload.RepoTargets)
		}
	case domain.SteerApproach:
		if fields == 1 && payload.Approach != nil {
			return nil
		}
	case domain.SteerPriority:
		if fields == 1 && payload.Priority != nil && *payload.Priority >= 0 {
			return nil
		}
	case domain.SteerPark:
		if fields == 1 && payload.Park != nil && strings.TrimSpace(payload.Park.Text) != "" &&
			(payload.Park.Kind == "" || payload.Park.Kind == domain.ParkSteer || payload.Park.Kind == domain.ParkExternal) {
			return nil
		}
	case domain.SteerCancel, domain.SteerReactivate:
		if fields == 0 {
			return nil
		}
	default:
		return fmt.Errorf("unknown steer scope %q", req.Scope)
	}
	return fmt.Errorf("invalid payload for %s steer", req.Scope)
}

func validateIntent(intent domain.IntentDraft) error {
	if strings.TrimSpace(intent.Goal) == "" {
		return fmt.Errorf("an intent requires a goal")
	}
	ids := make(map[domain.ID]bool, len(intent.Acceptance))
	for _, check := range intent.Acceptance {
		if strings.TrimSpace(string(check.ID)) == "" || ids[check.ID] || strings.TrimSpace(check.Spec) == "" {
			return fmt.Errorf("acceptance checks require distinct IDs and a specification")
		}
		ids[check.ID] = true
	}
	return nil
}

// validateRepoTargets reports whether a non-nil replacement list names distinct, nonempty
// repository IDs. A nil list means the current targets are kept (SPEC §2.1, §2.7).
func validateRepoTargets(targets *[]domain.RepoTarget) error {
	if targets == nil {
		return nil
	}
	seen := make(map[domain.ID]bool, len(*targets))
	for _, t := range *targets {
		if strings.TrimSpace(string(t.RepoID)) == "" {
			return fmt.Errorf("repository target requires a repository ID")
		}
		if seen[t.RepoID] {
			return fmt.Errorf("repository targets must be distinct")
		}
		seen[t.RepoID] = true
	}
	return nil
}

func normalizePayload(payload domain.SteerPayload) domain.SteerPayload {
	if payload.Intent != nil {
		intent := *payload.Intent
		intent.Acceptance = append([]domain.Check{}, intent.Acceptance...)
		payload.Intent = &intent
	}
	if payload.RepoTargets != nil {
		targets := append([]domain.RepoTarget{}, (*payload.RepoTargets)...)
		for i := range targets {
			targets[i].PathsHint = append([]string{}, targets[i].PathsHint...)
		}
		payload.RepoTargets = &targets
	}
	if payload.DependsOn != nil {
		deps := domain.OrderedIDs(*payload.DependsOn)
		payload.DependsOn = &deps
	}
	if payload.RequiredCapabilities != nil {
		caps := make([]string, 0, len(*payload.RequiredCapabilities))
		for _, cap := range *payload.RequiredCapabilities {
			caps = append(caps, strings.TrimSpace(cap))
		}
		slices.Sort(caps)
		caps = slices.Compact(caps)
		payload.RequiredCapabilities = &caps
	}
	if payload.Park != nil {
		park := *payload.Park
		if park.Kind != domain.ParkExternal {
			park.Kind = domain.ParkSteer
		}
		if park.ReactivateWhen != nil {
			when := domain.UTC(*park.ReactivateWhen)
			park.ReactivateWhen = &when
		}
		payload.Park = &park
	}
	return payload
}

func validateTransition(state domain.DossierState, scope domain.SteerScope) error {
	if domain.TerminalState(state) {
		return fmt.Errorf("cannot change a %s dossier: %w", state, store.ErrConflict)
	}
	switch scope {
	case domain.SteerPark:
		if state != domain.DossierOpen && state != domain.DossierRunning && state != domain.DossierDelivered {
			return fmt.Errorf("cannot park a %s dossier: %w", state, store.ErrConflict)
		}
	case domain.SteerReactivate:
		if state != domain.DossierParked && state != domain.DossierDelivered {
			return fmt.Errorf("cannot reactivate a %s dossier: %w", state, store.ErrConflict)
		}
	}
	return nil
}

func RoutingOnly(s domain.Steer) bool {
	p := s.Payload
	return s.Scope == domain.SteerGoalAcceptance && p.Intent == nil && p.RepoTargets == nil && p.DependsOn == nil &&
		(p.RequiredCapabilities != nil || p.MinModelTier != nil)
}

func isCorrective(s domain.Steer) bool {
	return s.Scope == domain.SteerApproach || s.Scope == domain.SteerGoalAcceptance && !RoutingOnly(s)
}

func inCorrectionWindow(at, now time.Time) bool {
	return at.After(now.Add(-CorrectionWindow)) && !at.After(now)
}

const interruptedReason = "interrupted"

func correctionLimit(ctx context.Context, tx store.Tx, dossierID domain.ID, candidate domain.Steer) (time.Time, bool, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &dossierID, Kinds: []domain.EventKind{domain.EventSteerApplied}})
	if err != nil {
		return time.Time{}, false, err
	}
	var times []time.Time
	for _, row := range rows {
		if row.Actor.ID == candidate.Author.ID && row.Detail.ReasonCode == interruptedReason &&
			inCorrectionWindow(row.At, candidate.CreatedAt) {
			times = append(times, row.At)
		}
	}
	if len(times) < CorrectionLimit {
		return time.Time{}, false, nil
	}
	slices.SortFunc(times, time.Time.Compare)
	return times[len(times)-CorrectionLimit].Add(CorrectionWindow), true, nil
}

// Park and reactivate change the same reversible lifecycle decision. Cancellation
// is terminal and has its own guard.
func samePosition(first, second domain.Steer) bool {
	a, b := first.Scope, second.Scope
	return a == b && RoutingOnly(first) == RoutingOnly(second) ||
		(a == domain.SteerPark && b == domain.SteerReactivate) ||
		(a == domain.SteerReactivate && b == domain.SteerPark)
}

func informedOverride(history []domain.Steer, dossier domain.Dossier, candidate domain.Steer, resolving bool) (*domain.Steer, error) {
	var previous *domain.Steer
	for i := range history {
		prior := &history[i]
		if prior.AppliedRev != nil && samePosition(*prior, candidate) &&
			(previous == nil || *prior.AppliedRev > *previous.AppliedRev) {
			previous = prior
		}
	}
	reverses := previous != nil && previous.Author.ID != candidate.Author.ID && replacesPosition(*previous, candidate, dossier)
	if len(candidate.Overrides) == 0 {
		if reverses && !resolving {
			return nil, fmt.Errorf("an informed override must cite effective steer %q: %w", previous.ID, store.ErrConflict)
		}
		return nil, nil
	}
	if !reverses || !slices.Contains(candidate.Overrides, previous.ID) {
		return nil, fmt.Errorf("overrides must cite the effective position by another author: %w", store.ErrConflict)
	}
	byID := indexSteers(history)
	seen := make(map[domain.ID]bool, len(candidate.Overrides))
	for _, id := range candidate.Overrides {
		prior := byID[id]
		if seen[id] || prior.AppliedRev == nil || prior.Author.ID == candidate.Author.ID || !samePosition(prior, candidate) {
			return nil, fmt.Errorf("override references must be distinct applied positions on this scope by another author: %w", store.ErrConflict)
		}
		seen[id] = true
	}
	return previous, nil
}

func replacesPosition(previous, candidate domain.Steer, dossier domain.Dossier) bool {
	switch candidate.Scope {
	case domain.SteerApproach:
		return *candidate.Payload.Approach != dossier.Approach
	case domain.SteerPriority:
		return dossier.Priority == nil || *candidate.Payload.Priority != *dossier.Priority
	case domain.SteerGoalAcceptance:
		intent := candidate.Payload.Intent
		return (intent != nil && (intent.Goal != dossier.Intent.Goal || intent.Title != "" && intent.Title != dossier.Intent.Title || !slices.Equal(intent.Acceptance, dossier.Intent.Acceptance))) ||
			!reflect.DeepEqual(candidate.Payload.ModelTierAfter(dossier.MinModelTier), dossier.MinModelTier) ||
			(candidate.Payload.RequiredCapabilities != nil && !slices.Equal(*candidate.Payload.RequiredCapabilities, dossier.RequiredCapabilities)) ||
			(candidate.Payload.DependsOn != nil && !slices.Equal(*candidate.Payload.DependsOn, dossier.DependsOn)) ||
			(candidate.Payload.RepoTargets != nil && !domain.EqualRepoTargets(*candidate.Payload.RepoTargets, dossier.RepoTargets))
	case domain.SteerPark:
		return previous.Scope == domain.SteerReactivate && dossier.State == domain.DossierOpen
	case domain.SteerReactivate:
		return previous.Scope == domain.SteerPark && samePark(previous.Payload.Park, dossier.ParkReason)
	default:
		return false
	}
}

func equalRepoTargetsPtr(a, b *[]domain.RepoTarget) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return domain.EqualRepoTargets(*a, *b)
}

func samePark(a, b *domain.ParkReason) bool {
	if a == nil || b == nil || a.Kind != b.Kind || a.Text != b.Text {
		return false
	}
	at, otherAt := a.ReactivateWhen, b.ReactivateWhen
	return at == otherAt || (at != nil && otherAt != nil && at.Equal(*otherAt))
}

func indexSteers(history []domain.Steer) map[domain.ID]domain.Steer {
	byID := make(map[domain.ID]domain.Steer, len(history))
	for _, prior := range history {
		byID[prior.ID] = prior
	}
	return byID
}

// Additional citations record context. Only the latest cited revision was
// effective when the override was made.
func reversedSteer(steer domain.Steer, byID map[domain.ID]domain.Steer) domain.Steer {
	var effective domain.Steer
	for _, id := range steer.Overrides {
		prior := byID[id]
		if prior.AppliedRev != nil && (effective.AppliedRev == nil || *prior.AppliedRev > *effective.AppliedRev) {
			effective = prior
		}
	}
	return effective
}

func reasserts(prior, candidate domain.Steer) bool {
	if prior.Author.ID != candidate.Author.ID || !samePosition(prior, candidate) {
		return false
	}
	switch candidate.Scope {
	case domain.SteerApproach:
		return prior.Payload.Approach != nil && *prior.Payload.Approach == *candidate.Payload.Approach
	case domain.SteerPriority:
		return prior.Payload.Priority != nil && *prior.Payload.Priority == *candidate.Payload.Priority
	case domain.SteerGoalAcceptance:
		a, b := prior.Payload.Intent, candidate.Payload.Intent
		return (a == nil) == (b == nil) && (a == nil || a.Goal == b.Goal && slices.Equal(a.Acceptance, b.Acceptance)) &&
			equalRepoTargetsPtr(prior.Payload.RepoTargets, candidate.Payload.RepoTargets) &&
			reflect.DeepEqual(prior.Payload.MinModelTier, candidate.Payload.MinModelTier) &&
			reflect.DeepEqual(prior.Payload.RequiredCapabilities, candidate.Payload.RequiredCapabilities) &&
			reflect.DeepEqual(prior.Payload.DependsOn, candidate.Payload.DependsOn)
	case domain.SteerPark:
		return samePark(prior.Payload.Park, candidate.Payload.Park)
	case domain.SteerReactivate:
		return true
	default:
		return false
	}
}

func isContest(history []domain.Steer, previous, candidate domain.Steer) bool {
	byID := indexSteers(history)
	if reasserts(reversedSteer(previous, byID), candidate) {
		return true
	}

	// Count the current reversal and earlier reversals in the opposite
	// direction. Revisions on other positions leave this history intact.
	count := 1
	for _, prior := range history {
		if prior.AppliedRev == nil || prior.Author.ID != previous.Author.ID ||
			!samePosition(prior, candidate) || !inCorrectionWindow(prior.CreatedAt, candidate.CreatedAt) {
			continue
		}
		if reversedSteer(prior, byID).Author.ID == candidate.Author.ID {
			count++
			if count >= ReversalLimit {
				return true
			}
		}
	}
	return false
}

func openContest(conflicts []domain.SteerConflict, history []domain.Steer, candidate domain.Steer) *domain.SteerConflict {
	for i := range conflicts {
		conflict := &conflicts[i]
		if conflict.ResolvedAt != nil {
			continue
		}
		for _, prior := range history {
			if prior.ID == conflict.EffectiveSteerID && samePosition(prior, candidate) {
				return conflict
			}
		}
	}
	return nil
}

func resolutionTarget(conflicts []domain.SteerConflict, dossier domain.Dossier, actor domain.Principal, id *domain.ID) (*domain.SteerConflict, error) {
	if id == nil {
		return nil, nil
	}
	if actor.Kind != domain.PrincipalHuman || actor.ID != dossier.Owner {
		return nil, fmt.Errorf("only the dossier owner can resolve a steer contest")
	}
	for i := range conflicts {
		conflict := &conflicts[i]
		if conflict.ID != *id {
			continue
		}
		if conflict.ResolvedAt != nil || conflict.Owner != dossier.Owner {
			return nil, fmt.Errorf("steer contest %q is no longer open for this owner: %w", *id, store.ErrConflict)
		}
		return conflict, nil
	}
	return nil, fmt.Errorf("steer contest %q on dossier %q: %w", *id, dossier.ID, store.ErrNotFound)
}

func (p *processor) contest(ctx context.Context, tx store.Tx, lifecycle Lifecycle, dossier domain.Dossier, previous, steer domain.Steer, interrupts bool) (Result, error) {
	conflict := domain.SteerConflict{
		ID: p.ids.NewID(), DossierID: dossier.ID, Owner: dossier.Owner,
		PreviousSteerID: previous.ID, ChallengingSteerID: steer.ID,
		EffectiveSteerID: previous.ID, OpenedAt: steer.CreatedAt,
	}
	ownerChallenges := steer.Author.ID == dossier.Owner
	if ownerChallenges {
		var err error
		dossier, steer, err = applyEffect(ctx, tx, lifecycle, dossier, steer)
		if err != nil {
			return Result{}, err
		}
		conflict.EffectiveSteerID = steer.ID
	} else {
		steer.Disposition = domain.SteerDissent
	}
	result, err := p.record(ctx, tx, dossier, steer, Contested, &conflict, ownerChallenges && interrupts)
	if err != nil {
		return Result{}, err
	}
	event := p.conflictEvent(conflict, steer.Author, steer.CreatedAt, domain.EventSteerContested)
	if ownerChallenges || previous.Author.ID == dossier.Owner {
		event.Detail.ReasonCode = "owner_precedence"
	}
	if err := tx.InsertConflict(ctx, conflict, event); err != nil {
		return Result{}, err
	}
	if ownerChallenges {
		if err := p.notifyOverride(ctx, tx, previous, steer); err != nil {
			return Result{}, err
		}
		// The earlier steer stays an applied historical event. Record that its
		// position lost this contest without modifying its original row.
		event := p.event(steer, domain.EventSteerDissentRecorded)
		event.EntityID = previous.ID
		event.Detail.RelatedIDs = []domain.ID{conflict.ID, conflict.Owner}
		if err := tx.AppendEvent(ctx, event); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

func (p *processor) ResolveByVerdict(ctx context.Context, tx store.Tx, id domain.ID, verdict domain.Verdict) error {
	if id == "" || verdict.ID == "" || verdict.DossierID == "" || verdict.Principal.ID == "" ||
		verdict.Principal.Kind != domain.PrincipalHuman || verdict.Provenance != domain.VerdictHuman ||
		verdict.OnBehalfOf != nil || verdict.SourceMsgID != "" || verdict.DeniedAt != nil {
		return fmt.Errorf("contest resolution requires an authenticated human verdict")
	}
	switch verdict.Decision {
	case domain.DecisionApprove, domain.DecisionReject, domain.DecisionModify:
	default:
		return fmt.Errorf("invalid verdict decision for contest resolution")
	}
	dossier, err := tx.Dossier(ctx, verdict.DossierID)
	if err != nil {
		return err
	}
	if verdict.Principal.ID != dossier.Owner {
		return fmt.Errorf("only the dossier owner can resolve a steer contest")
	}
	conflicts, err := tx.Conflicts(ctx, &dossier.ID)
	if err != nil {
		return err
	}
	for _, prior := range conflicts {
		if prior.ID == id && prior.ResolutionVerdictID != nil && *prior.ResolutionVerdictID == verdict.ID {
			return nil
		}
	}
	target, err := resolutionTarget(conflicts, dossier, verdict.Principal, &id)
	if err != nil {
		return err
	}
	now := domain.UTC(verdict.CreatedAt)
	if verdict.IntentRev != dossier.Intent.Rev || now.Before(target.OpenedAt) {
		return fmt.Errorf("verdict predates current contest or intent: %w", store.ErrConflict)
	}
	target.ResolutionVerdictID, target.ResolvedAt = &verdict.ID, &now
	event := p.conflictEvent(*target, verdict.Principal, now, domain.EventSteerResolved)
	return tx.ResolveConflict(ctx, *target, event)
}

func (p *processor) conflictEvent(conflict domain.SteerConflict, actor domain.Principal, at time.Time, kind domain.EventKind) domain.AuditRow {
	related := []domain.ID{conflict.PreviousSteerID, conflict.ChallengingSteerID, conflict.EffectiveSteerID, conflict.Owner}
	if conflict.ResolutionSteerID != nil {
		related = append(related, *conflict.ResolutionSteerID)
	}
	if conflict.ResolutionVerdictID != nil {
		related = append(related, *conflict.ResolutionVerdictID)
	}
	return domain.AuditRow{
		EventID: p.ids.NewID(), Kind: kind, EntityKind: domain.EntityConflict, EntityID: conflict.ID,
		DossierID: &conflict.DossierID, Actor: actor, At: at, Detail: domain.EventDetail{RelatedIDs: related},
	}
}
