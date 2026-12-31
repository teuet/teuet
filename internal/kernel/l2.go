package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// l2Refusal is why L0 does not do what L2 decided. The item then goes to the supervisor.
type l2Refusal struct{ error }

func (r l2Refusal) Unwrap() error { return r.error }

const upstreamEscalatedReason = "l2_upstream_escalated"

func (c command) escalateUpstreamOnly(runID, dossierID domain.ID) error {
	escEv := c.event(domain.EventL3Escalated, domain.EntityDossier, dossierID, &dossierID)
	escEv.Detail.RelatedIDs = []domain.ID{runID}
	escEv.Detail.ReasonCode = upstreamEscalatedReason
	return c.tx.AppendEvent(c.ctx, escEv)
}

func (c command) isUpstreamOnlyWake(run domain.Run, dossierID domain.ID) (bool, error) {
	triggers, err := c.tx.WakeTriggers(c.ctx, run.ShardKey, false)
	if err != nil {
		return false, err
	}
	found := false
	for _, tr := range triggers {
		if tr.DossierID == dossierID && tr.ConsumedByRunID != nil && *tr.ConsumedByRunID == run.ID {
			if tr.Cause != domain.WakeUpstreamChanged {
				return false, nil
			}
			found = true
		}
	}
	return found, nil
}

// applyL2Action does what L2 decided beside rework. The actor is the coordinator run, so the
// settings that L2 may not change refuse it like any other caller (SPEC §4.2).
func (c command) applyL2Action(d domain.Dossier, dec domain.CoordinatorDecision) (domain.Dossier, error) {
	if !hasText(dec.Brief) {
		return d, invalid("the decision gives no reason")
	}
	if dec.Decision == domain.CoordCloseAsRight {
		return c.closeAsRight(d, dec.Brief, dec.Evidence, c.actor.ID)
	}
	worker, refusal, err := dispatch.RefuseL2(c.ctx, c.tx, c.s.cfg.CAS, d, dec.Decision, c.actor.ID)
	if err != nil {
		return d, err
	}
	if refusal != "" {
		return d, invalid(refusal)
	}
	d, err = c.setWaiting(d, domain.WaitNone, "l2_"+string(dec.Decision))
	if err != nil {
		return d, err
	}
	switch dec.Decision {
	case domain.CoordSay, domain.CoordRestart:
		if dec.Decision == domain.CoordSay {
			_, err = c.s.steering.Apply(c.ctx, c.tx, nil, c.actor, steer.Request{
				DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
				TargetRunID: &worker.ID, Payload: domain.SteerPayload{Note: &dec.Brief},
			}, c.at)
			return d, err
		}
		if err := c.revokeRun(*worker, "coordinator_restart"); err != nil {
			return d, err
		}
		_, err = c.tryEnqueue(d, domain.RunWorker, nil, domain.RunFromRework, nil)
		return d, err
	case domain.CoordRoute:
		return c.routeForL2(d, dec)
	case domain.CoordOrder:
		result, err := c.setDependencies(d.ID, d.Rev, domain.Order{After: dec.After, AtMerge: dec.AtMerge, Setting: domain.Setting{Reason: dec.Brief}})
		return result.Dossier, err
	case domain.CoordLimit:
		if dec.Limit == nil {
			return d, invalid("the decision names no limit")
		}
		return d, c.setRunLimit(d.KRID, dec.Limit, domain.Setting{Reason: dec.Brief})
	}
	return d, invalid("unknown coordinator decision action")
}

// routeForL2 moves the item to another runtime or tier within what others allow: it replaces only
// an earlier choice of L2, keeps every exclusion and node capability, and never lowers the tier.
func (c command) routeForL2(d domain.Dossier, dec domain.CoordinatorDecision) (domain.Dossier, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierSteered, domain.EventIntentRevised}})
	if err != nil {
		return d, err
	}
	next := d
	for field, value := range map[string]any{"required_capabilities": &next.RequiredCapabilities, "min_model_tier": &next.MinModelTier} {
		if err := beforeL2(rows, field, value); err != nil {
			return d, err
		}
	}
	allowed := next
	next.RequiredCapabilities = slices.Clone(d.RequiredCapabilities)
	if dec.Tier == "" {
		next.MinModelTier = d.MinModelTier
	} else {
		tiers := domain.RoutingTiers()
		rank := slices.Index(tiers[:], dec.Tier)
		if rank < 0 || allowed.MinModelTier != nil && rank < slices.Index(tiers[:], *allowed.MinModelTier) {
			return d, invalid(fmt.Sprintf("tier %q is not allowed for this item", dec.Tier))
		}
		next.MinModelTier = &dec.Tier
	}
	if dec.Runtime != "" {
		if next.RequiredCapabilities, err = c.moveRuntime(allowed.RequiredCapabilities, dec.Runtime); err != nil {
			return d, err
		}
	}
	var changes []domain.FieldChange
	if changes, err = fieldChange(changes, "required_capabilities", d.RequiredCapabilities, next.RequiredCapabilities); err != nil {
		return d, err
	}
	if changes, err = fieldChange(changes, "min_model_tier", d.MinModelTier, next.MinModelTier); err != nil {
		return d, err
	}
	if len(changes) == 0 {
		return d, invalid("the item already has this routing")
	}
	return steerEffects{command: c, now: true}.reroute(d, next, domain.EventDetail{ReasonCode: string(dec.Decision), RelatedIDs: []domain.ID{c.actor.ID}, Changes: changes})
}

// beforeL2 sets value to what field held before L2 changed it, if L2 changed it last.
func beforeL2(rows []domain.AuditRow, field string, value any) error {
	var before json.RawMessage
	for _, row := range rows {
		for _, change := range row.Detail.Changes {
			switch {
			case change.Field != field:
			case row.Actor.Kind != domain.PrincipalRun:
				before = nil
			case before == nil:
				before = change.Before
			}
		}
	}
	if before == nil {
		return nil
	}
	return json.Unmarshal(before, value)
}

// moveRuntime returns the entries of allowed with the runtime narrowed to target.
func (c command) moveRuntime(allowed []string, target string) ([]string, error) {
	wanted, err := domain.RoutingEntries([]string{target})
	if err != nil {
		return nil, invalid(err.Error())
	}
	entries, err := domain.RoutingEntries(allowed)
	if err != nil {
		return nil, err
	}
	pools, err := c.activeNodePools()
	if err != nil {
		return nil, err
	}
	isRuntime := func(name string) bool {
		return slices.ContainsFunc(pools, func(p domain.PoolSnapshot) bool { return p.Runtime == name })
	}
	want := wanted[0]
	if want.Not || !isRuntime(want.Runtime) {
		return nil, invalid(fmt.Sprintf("%q is not a runtime with a pool", target))
	}
	kept := []string{want.String()}
	for _, e := range entries {
		if e.Not || e.Model == "" && !isRuntime(e.Runtime) {
			kept = append(kept, e.String())
		} else if !e.Covers(want.Runtime, want.Model) {
			return nil, invalid(fmt.Sprintf("the item does not allow %s", want))
		}
	}
	if _, err := domain.RoutingEntries(kept); err != nil {
		return nil, invalid(err.Error())
	}
	slices.Sort(kept)
	return kept, nil
}

// ownerGrant returns a grant of the owner under which the approval of a supervisor confirms d.
func (c command) ownerGrant(d domain.Dossier) (domain.ID, error) {
	return c.grants().accepting(func(grant domain.AuthorizationGrant) domain.Principal {
		return domain.Principal{ID: grant.GranteeID, Kind: domain.PrincipalL3}
	}, d, c.at)
}

// l2Analysis is what L2 last said about the item for its present goal, for the question to the
// supervisor.
func (c command) l2Analysis(d domain.Dossier) (string, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventL2Decision, domain.EventIntentRevised}})
	analysis := ""
	for _, row := range rows {
		if row.Kind == domain.EventIntentRevised {
			analysis = ""
		} else if dec := domain.L2DecisionOf(row); dec != nil && hasText(dec.Reason()) {
			analysis = fmt.Sprintf(" L2 decided %s: %s", dec.Decision, dec.Reason())
		}
	}
	return analysis, err
}

// l2Switches returns the last event that turned L2 off or on, by item, key result or objective.
func (c command) l2Switches() (map[domain.ID]domain.AuditRow, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventL2Switched}})
	last := make(map[domain.ID]domain.AuditRow, len(rows))
	for _, row := range rows {
		last[row.EntityID] = row
	}
	return last, err
}

const l2Off, l2On = "off", "on"

// l2OffFor returns the item, key result or objective that keeps L2 off d, or "".
func (c command) l2OffFor(d domain.Dossier, switches map[domain.ID]domain.AuditRow) (domain.ID, error) {
	if len(switches) == 0 {
		return "", nil
	}
	kr, err := c.tx.KeyResult(c.ctx, d.KRID)
	if err != nil {
		return "", err
	}
	for _, scope := range []domain.ID{kr.ObjectiveID, kr.ID, d.ID} {
		if switches[scope].Detail.ReasonCode == l2Off {
			return scope, nil
		}
	}
	return "", nil
}

// SwitchL2 turns L2 off or on for an item, a key result or an objective. Where it is off, its
// events go to the supervisor, also those already waiting for L2 (SPEC §4.2).
func (s *service) SwitchL2(ctx context.Context, actor domain.Principal, scope domain.ID, on bool, set domain.Setting) error {
	return s.plannerUpdate(ctx, actor, func(c command) error {
		kind, err := c.l2Scope(scope)
		if err != nil {
			return err
		}
		switches, err := c.l2Switches()
		if err != nil {
			return err
		}
		var held *domain.Setting
		if row, ok := switches[scope]; ok {
			held = &domain.Setting{By: row.Actor, At: row.At}
		}
		by, err := c.setting(held, "", set)
		if err != nil {
			return err
		}
		if err := c.requireMayChangeL2(kind, scope); err != nil {
			return err
		}
		ev := c.event(domain.EventL2Switched, kind, scope, nil)
		if kind == domain.EntityDossier {
			ev.DossierID = &scope
		}
		ev.Detail.ReasonCode = l2Off
		if on {
			ev.Detail.ReasonCode = l2On
		}
		if ev.Detail.Changes, err = fieldChange(nil, "reason", "", by.Reason); err != nil {
			return err
		}
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return err
		}
		switches[scope] = ev
		dossiers, err := c.tx.ActiveDossiers(c.ctx)
		if err != nil {
			return err
		}
		var triggers []domain.WakeTrigger
		if !on {
			if triggers, err = c.tx.WakeTriggers(c.ctx, "", false); err != nil {
				return err
			}
		}
		var upstreamItems []upstreamAlertItem
		for _, d := range dossiers {
			off, err := c.l2OffFor(d, switches)
			if err != nil {
				return err
			}
			if on && off != "" && off != d.ID && (d.ID == scope || d.KRID == scope) {
				return invalid(fmt.Sprintf("L2 stays off here: it is off for all of %s", off))
			}
			if off != scope {
				continue
			}
			ended := false
			if d.WaitingOn == domain.WaitL2 {
				if err := c.endWakes(d, nil); err != nil {
					return err
				}
				ended = true
				if _, err := c.holdForSupervisor(d, domain.AboutEscalation, l2OffHeadline); err != nil {
					return err
				}
			}
			if !on {
				details, err := c.unresolvedUpstreamDetails(d, triggers)
				if err != nil {
					return err
				}
				if len(details) > 0 {
					upstreamItems = append(upstreamItems, upstreamAlertItem{dossier: d, details: details})
					if !ended {
						if err := c.endWakes(d, nil); err != nil {
							return err
						}
					}
				}
			}
		}
		return c.emitUpstreamAlerts(upstreamItems)
	})
}

func (c command) unresolvedUpstreamDetails(d domain.Dossier, triggers []domain.WakeTrigger) ([]string, error) {
	var pending []domain.WakeTrigger
	for _, tr := range triggers {
		if tr.DossierID == d.ID && tr.Cause == domain.WakeUpstreamChanged && tr.IntentRev == d.Intent.Rev {
			pending = append(pending, tr)
		}
	}
	if len(pending) == 0 {
		return nil, nil
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventL2Decision, domain.EventReworkDecided}})
	if err != nil {
		return nil, err
	}
	decided := make(map[domain.ID]bool)
	for _, row := range rows {
		if row.Kind == domain.EventReworkDecided && row.Detail.ReasonCode != dispatch.ReviewReopenedCode {
			continue
		}
		for _, id := range row.Detail.RelatedIDs {
			decided[id] = true
		}
	}
	var details []string
	for _, tr := range pending {
		if tr.ConsumedByRunID == nil {
			details = append(details, tr.Detail)
			continue
		}
		if decided[*tr.ConsumedByRunID] {
			continue
		}
		run, err := c.tx.Run(c.ctx, *tr.ConsumedByRunID)
		if err != nil {
			return nil, err
		}
		if run.EndedAt == nil {
			details = append(details, tr.Detail)
		}
	}
	return details, nil
}

const l2OffHeadline = "L2 is off, so its event comes to you,"

func (c command) requireMayChangeL2(kind domain.EntityKind, id domain.ID) error {
	switch kind {
	case domain.EntityDossier:
		d, err := c.tx.Dossier(c.ctx, id)
		if err != nil {
			return err
		}
		return c.requireMayChangeItem(d.Owner, d.ID)
	case domain.EntityKeyResult:
		kr, err := c.tx.KeyResult(c.ctx, id)
		if err != nil {
			return err
		}
		return c.requireMayChangeGoal(kr.Owner, kr.ID)
	}
	o, err := c.tx.Objective(c.ctx, id)
	if err != nil {
		return err
	}
	all, err := c.tx.KeyResults(c.ctx)
	if err != nil {
		return err
	}
	var krs []domain.ID
	for _, kr := range all {
		if kr.ObjectiveID == o.ID {
			krs = append(krs, kr.ID)
		}
	}
	return c.requireMayChangeGoal(o.Owner, krs...)
}

func (c command) l2Scope(id domain.ID) (domain.EntityKind, error) {
	_, err := c.openDossier(id)
	if !errors.Is(err, store.ErrNotFound) {
		return domain.EntityDossier, err
	}
	if _, err = c.tx.KeyResult(c.ctx, id); !errors.Is(err, store.ErrNotFound) {
		return domain.EntityKeyResult, err
	}
	_, err = c.tx.Objective(c.ctx, id)
	return domain.EntityObjective, err
}
