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
		if req.Kind != domain.SteerAppendOnly {
			return fmt.Errorf("an info steer is append-only")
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
	if payload.Rework && (!req.Live || payload.Decision || payload.Replaces != nil || payload.Remark) {
		return fmt.Errorf("rework requires a live item message")
	}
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
	caps := payload.TokensCap != nil || payload.WallCap != nil
	if caps && req.Scope != domain.SteerGoalAcceptance {
		return fmt.Errorf("only a goal_acceptance steer can change a cap")
	}
	fields := 0
	for _, present := range []bool{payload.Note != nil, payload.Intent != nil, payload.Approach != nil, payload.Priority != nil, payload.Park != nil} {
		if present {
			fields++
		}
	}
	switch req.Scope {
	case domain.SteerInfo, domain.SteerCancel:
		if req.Scope == domain.SteerCancel && fields == 0 {
			return nil
		}
		if fields == 1 && payload.Note != nil && strings.TrimSpace(*payload.Note) != "" {
			return nil
		}
	case domain.SteerGoalAcceptance:
		if payload.Intent != nil {
			if err := validateIntent(*payload.Intent); err != nil {
				return err
			}
			fields--
		}
		if fields == 0 && (payload.Intent != nil || payload.RepoTargets != nil || payload.DependsOn != nil ||
			payload.RequiredCapabilities != nil || payload.MinModelTier != nil || caps) {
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
	case domain.SteerReactivate:
		if fields == 0 {
			return nil
		}
	default:
		return fmt.Errorf("unknown steer scope %q", req.Scope)
	}
	return fmt.Errorf("invalid payload for %s steer", req.Scope)
}

func validateIntent(intent domain.IntentDraft) error {
	if intent.Goal != "" && strings.TrimSpace(intent.Goal) == "" {
		return fmt.Errorf("a goal cannot be blank")
	}
	if intent.Goal == "" && intent.Title == "" && intent.Acceptance == nil {
		return fmt.Errorf("an intent requires a goal, a title or acceptance checks")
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

// normalizePayload drops routing that the item already has from a correction of its goal, title or
// checks: naming it again corrects nothing. On its own it stays, because --now may still end runs.
func normalizePayload(payload domain.SteerPayload, dossier domain.Dossier) domain.SteerPayload {
	if payload.Intent != nil {
		intent := *payload.Intent
		intent.Acceptance = slices.Clone(intent.Acceptance) // nil keeps the checks, empty clears them
		payload.Intent = &intent
	}
	if payload.RepoTargets != nil {
		targets := append([]domain.RepoTarget{}, (*payload.RepoTargets)...)
		for i := range targets {
			targets[i].PathsHint = slices.Clone(targets[i].PathsHint)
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
		if payload.Intent != nil && slices.Equal(caps, dossier.RequiredCapabilities) {
			payload.RequiredCapabilities = nil
		}
	}
	if payload.Intent != nil && reflect.DeepEqual(payload.ModelTierAfter(dossier.MinModelTier), dossier.MinModelTier) {
		payload.MinModelTier = nil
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

// KeepsIntent reports a goal_acceptance steer that names only routing, caps or the title, so the intent
// revision, delivery and evidence stay (SPEC §2.7).
func KeepsIntent(s domain.Steer) bool {
	p := s.Payload
	return s.Scope == domain.SteerGoalAcceptance && p.RepoTargets == nil && p.DependsOn == nil &&
		(p.Intent == nil || p.Intent.Goal == "" && p.Intent.Acceptance == nil && !p.Intent.DesignFirst)
}

// titleOnly reports a steer that replaces no position of another author.
func titleOnly(s domain.Steer) bool {
	return KeepsIntent(s) && s.Payload.RequiredCapabilities == nil && s.Payload.MinModelTier == nil
}

func isCorrective(s domain.Steer) bool {
	return s.Scope == domain.SteerApproach || s.Scope == domain.SteerGoalAcceptance && !KeepsIntent(s)
}

func inCorrectionWindow(at, now time.Time) bool {
	return at.After(now.Add(-CorrectionWindow)) && !at.After(now)
}

const interruptedReason = "interrupted"

func correctionLimit(ctx context.Context, tx store.Tx, dossierID domain.ID, candidate domain.Steer, byMember func(domain.Principal) domain.Principal) (time.Time, bool, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &dossierID, Kinds: []domain.EventKind{domain.EventSteerApplied}})
	if err != nil {
		return time.Time{}, false, err
	}
	var times []time.Time
	for _, row := range rows {
		if byMember(row.Actor) == byMember(candidate.Author) && row.Detail.ReasonCode == interruptedReason &&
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
	return a == b && KeepsIntent(first) == KeepsIntent(second) && !titleOnly(first) && !titleOnly(second) ||
		(a == domain.SteerPark && b == domain.SteerReactivate) ||
		(a == domain.SteerReactivate && b == domain.SteerPark)
}

func previousPosition(history []domain.Steer, dossier domain.Dossier, candidate domain.Steer, byMember func(domain.Principal) domain.Principal) *domain.Steer {
	var previous *domain.Steer
	for i := range history {
		prior := &history[i]
		if prior.AppliedRev != nil && samePosition(*prior, candidate) &&
			(previous == nil || *prior.AppliedRev > *previous.AppliedRev) {
			previous = prior
		}
	}
	if previous != nil && byMember(previous.Author) != byMember(candidate.Author) && replacesPosition(*previous, candidate, dossier) {
		return previous
	}
	return nil
}

func replacesPosition(previous, candidate domain.Steer, dossier domain.Dossier) bool {
	switch candidate.Scope {
	case domain.SteerApproach:
		return *candidate.Payload.Approach != dossier.Approach
	case domain.SteerPriority:
		return dossier.Priority == nil || *candidate.Payload.Priority != *dossier.Priority
	case domain.SteerGoalAcceptance:
		return true // the lifecycle refuses a correction that changes nothing
	case domain.SteerPark:
		return previous.Scope == domain.SteerReactivate && dossier.State == domain.DossierOpen
	case domain.SteerReactivate:
		return previous.Scope == domain.SteerPark && samePark(previous.Payload.Park, dossier.ParkReason)
	default:
		return false
	}
}

func samePark(a, b *domain.ParkReason) bool {
	if a == nil || b == nil || a.Kind != b.Kind || a.Text != b.Text {
		return false
	}
	at, otherAt := a.ReactivateWhen, b.ReactivateWhen
	return at == otherAt || (at != nil && otherAt != nil && at.Equal(*otherAt))
}
