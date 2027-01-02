package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// breakerPredicate releases a hold of the circuit-breaker. policyDisposition replaces it with the
// defect in plain words.
const breakerPredicate = "no further defect reported within the breaker window, or a human authorizes the effect"

// defectHoldMark stands in what defectHold says, and in no other held predicate.
const defectHoldMark = domain.DefectMergeHold

// policy is the single autonomy evaluator (SPEC §9.10). It is pure: it reads only recorded facts
// and the autonomy policy, makes no model call, and defaults to Proceed.
//
// fleet is the fleet-wide irreversible-action counter for the rolling window ending now (SPEC §9.10 damage floor).
func policy(facts domain.EffectFacts, ap domain.AutonomyPolicy, version string, fleet domain.IrreversibleBudgetCounter) domain.Disposition {
	for _, class := range facts.PendingAssumptions {
		if !ap.Acceptable(class) {
			return hold(version, "key decision: unresolved "+string(class)+" assumption", "human decision recorded on the "+string(class)+" question")
		}
	}
	if facts.EscapedDefect {
		return hold(version, "circuit-breaker: a defect escaped on this effect class", breakerPredicate)
	}
	if facts.Reversibility == domain.Irreversible {
		budget := ap.Envelope.IrreversibleActionBudget
		if budget.MaxActions <= 0 || budget.WindowSeconds <= 0 {
			return hold(version, "abstain: irreversible exposure cannot be bounded by the envelope budget", "human authorization recorded for the effect")
		}
		if fleet.Used+1 > budget.MaxActions {
			return hold(version, fmt.Sprintf("irreversible-action budget exhausted (%d of %d in window)", fleet.Used, budget.MaxActions),
				"fleet exposure falls under the irreversible-action budget or a human authorizes the effect")
		}
	}
	return domain.Disposition{Kind: domain.DispositionProceed, Reason: "policy " + version}
}

func hold(version, reason, predicate string) domain.Disposition {
	return domain.Disposition{Kind: domain.DispositionHold, Reason: fmt.Sprintf("%s (policy %s)", reason, version), HeldPredicate: predicate}
}

// reversibilityOf is the one classifier, keyed on action and target. A push to a worker branch is
// freely reversible; merge, push, and publish to a shared ref are undone by a revert the fleet issues
// (staged); every other action reaches outside the repository and is irreversible.
func reversibilityOf(action domain.SideEffectAction, target string) domain.Reversibility {
	switch action {
	case domain.ActionPush:
		if domain.IsFleetBranch(target) {
			return domain.Reversible
		}
		return domain.StagedReversible
	case domain.ActionMerge, domain.ActionPublish:
		return domain.StagedReversible
	}
	return domain.Irreversible
}

// pendingUncertainties returns the classes declared on the dossier's current intent revision.
func (c command) pendingUncertainties(d domain.Dossier) ([]domain.UncertaintyClass, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventUncertaintyDeclared}})
	if err != nil {
		return nil, err
	}
	var pending []domain.UncertaintyClass
	for _, row := range rows {
		run, err := c.tx.Run(c.ctx, row.Detail.RelatedIDs[0])
		if err != nil {
			return nil, err
		}
		if run.IntentRev == d.Intent.Rev {
			for _, class := range row.Detail.Uncertainties {
				if !slices.Contains(pending, class) {
					pending = append(pending, class)
				}
			}
		}
	}
	return pending, nil
}

// declareUncertainties records the classes req newly declares, so a held effect stays held on retry.
func (c command) declareUncertainties(d domain.Dossier, run domain.Run, req CheckSideEffectRequest) error {
	pending, err := c.pendingUncertainties(d)
	if err != nil {
		return err
	}
	var fresh []domain.UncertaintyClass
	for _, class := range req.Uncertainties {
		if !slices.Contains(pending, class) && !slices.Contains(fresh, class) {
			fresh = append(fresh, class)
		}
	}
	if len(fresh) == 0 || run.IntentRev != d.Intent.Rev {
		return nil
	}
	ev := c.event(domain.EventUncertaintyDeclared, domain.EntityDossier, d.ID, &d.ID)
	ev.Detail.RelatedIDs = []domain.ID{run.ID}
	ev.Detail.Uncertainties = fresh
	return c.tx.AppendEvent(c.ctx, ev)
}

// fleetExposure counts the irreversible effects recorded by any node or dossier inside the rolling
// window ending at now. The ledger is the only counter state: reversible effects never debit it.
func (c command) fleetExposure(window time.Duration, self domain.Hash) (domain.IrreversibleBudgetCounter, error) {
	counter := domain.IrreversibleBudgetCounter{ID: "fleet", WindowStart: c.at.Add(-window)}
	effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{})
	if err != nil {
		return counter, err
	}
	for _, se := range effects {
		if se.OpID != self && reversibilityOf(se.Action, se.Target) == domain.Irreversible &&
			(se.State == domain.SideEffectCommitted || se.State == domain.SideEffectOutcomeUnknown) &&
			!se.RequestedAt.Before(counter.WindowStart) {
			counter.Used++
		}
	}
	return counter, nil
}

type defectCause struct {
	predicate string
	item      domain.ID
}

// escapedDefect finds the latest open defect that shares work with this effect.
func (c command) escapedDefect(d domain.Dossier, next domain.SideEffect, window time.Duration) (defectCause, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened}})
	if err != nil {
		return defectCause{}, err
	}
	seen, repaired := map[domain.ID]bool{}, map[string]bool{}
	for _, row := range slices.Backward(rows) {
		if row.DossierID == nil || row.Detail.ReasonCode == batchReopenedCode || row.Detail.ReasonCode == branchReopenedCode || row.At.After(c.at) || window > 0 && row.At.Before(c.at.Add(-window)) {
			continue
		}
		fault := fmt.Sprint(*row.DossierID, row.Detail.ArtifactHashes)
		if repair := domain.DefectRepair(row); repair != "" && !repaired[fault] {
			item, err := c.tx.Dossier(c.ctx, repair)
			if err != nil {
				return defectCause{}, err
			}
			repaired[fault] = item.State == domain.DossierConfirmed
		}
		if repaired[fault] || seen[*row.DossierID] {
			continue
		}
		seen[*row.DossierID] = true
		named, err := c.tx.Dossier(c.ctx, *row.DossierID)
		if err != nil {
			return defectCause{}, err
		}
		if named.State == domain.DossierConfirmed && named.ConfirmedAt != nil && named.ConfirmedAt.After(row.At) {
			continue
		}
		shared := sharedWork(named, d)
		if shared == "" {
			continue
		}
		effects, err := c.tx.SideEffects(c.ctx, store.SideEffectFilter{DossierID: row.DossierID})
		if err != nil {
			return defectCause{}, err
		}
		if !slices.ContainsFunc(effects, func(se domain.SideEffect) bool {
			return se.Action == next.Action && se.State == domain.SideEffectCommitted && !se.UpdatedAt.After(c.at)
		}) {
			continue
		}
		cleared, err := c.probesAllPassed(d)
		if err != nil || cleared {
			return defectCause{}, err
		}
		return defectCause{predicate: defectHold(named, row, shared, next.Action, window), item: named.ID}, nil
	}
	return defectCause{}, nil
}

func defectHold(named domain.Dossier, row domain.AuditRow, shared string, action domain.SideEffectAction, window time.Duration) string {
	const minute = "2006-01-02 15:04 UTC"
	reason := strings.ReplaceAll(row.Detail.ReasonCode, "_", " ")
	for _, ch := range row.Detail.Changes {
		if ch.Field == "reason" {
			_ = json.Unmarshal(ch.After, &reason)
		}
	}
	if reason = clipKnownText(reason, knownChangeFieldCap); reason != "" {
		reason = ": " + reason
	}
	until := ""
	if window > 0 {
		until = fmt.Sprintf(" The hold lasts until %s unless the defect clears first.", row.At.Add(window).UTC().Format(minute))
	}
	return fmt.Sprintf("a person to approve this %s, because item %s %q, which shares %s with this one,"+defectHoldMark+"%s%s.%s",
		action, named.Handle.Handle, named.DisplayTitle(), shared, row.At.UTC().Format(minute), reason, until)
}

const policyHoldEnded = "policy_hold_ended"

func (c command) settlePolicyHold(d domain.Dossier, se domain.SideEffect, asks []domain.Ask) (bool, error) {
	if se.IntentRev != d.Intent.Rev || se.State != domain.SideEffectFenceRejected ||
		se.Reason != authorizationRequired || se.HeldPredicate == "" ||
		deniedSideEffect(asks, d.Owner, se.OpID) ||
		answeredAuthorization(asks, d.Owner, se.OpID, se.UpdatedAt) {
		return false, nil
	}
	run, err := c.tx.Run(c.ctx, se.RunID)
	if err != nil || run.EndedAt == nil {
		return false, err
	}
	stillHeld, err := c.effectStillHeld(d, se)
	if err != nil || stillHeld {
		return false, err
	}
	changes, err := fieldChange(nil, "held_predicate", se.HeldPredicate, "")
	if err != nil {
		return false, err
	}
	se.HeldPredicate = ""
	if se, err = c.saveSideEffectOutcome(se, se.State, "", policyHoldEnded, nil, changes...); err != nil {
		return false, err
	}
	return true, c.withdrawEffectAsks(se, domain.AboutAuthorization)
}

func answeredAuthorization(asks []domain.Ask, owner domain.ID, opID domain.Hash, since time.Time) bool {
	return slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		return isSideEffectAuthorizationAsk(ask, owner, opID) &&
			ask.State == domain.AskAnswered && ask.ClosedAt != nil && !ask.ClosedAt.Before(since)
	})
}

func reopenNeedsAuthorization(se domain.SideEffect) bool {
	return se.Action == domain.ActionPublish ||
		reversibilityOf(se.Action, se.Target) == domain.Irreversible ||
		merge.IsExternal(se)
}

// effectStillHeld reports whether the current policy still holds se for authorization.
func (c command) effectStillHeld(d domain.Dossier, se domain.SideEffect) (bool, error) {
	if se.HeldPredicate == breakerPredicate || strings.Contains(se.HeldPredicate, defectHoldMark) {
		if se.Action == domain.ActionMerge && !merge.IsExternal(se) {
			return false, nil
		}
		clear, err := c.defectHoldCleared(d, se)
		return !clear, err
	}
	logged, err := c.policyDisposition(d, CheckSideEffectRequest{
		OpID: se.OpID, DossierID: d.ID, IntentRev: se.IntentRev, Action: se.Action, Target: se.Target,
	})
	if err != nil {
		return false, err
	}
	if logged.Disposition.Kind == domain.DispositionHold {
		return true, nil
	}
	if !reopenNeedsAuthorization(se) {
		return false, nil
	}
	return c.needsReauthOnNewRev(d)
}

// defectHoldCleared evaluates the original breaker window against the current ledger.
func (c command) defectHoldCleared(d domain.Dossier, se domain.SideEffect) (bool, error) {
	_, ap, err := genome.ReadAutonomyPolicy(c.ctx, c.tx, d.PolicyPackVer)
	if err != nil {
		return false, err
	}
	c.at = se.UpdatedAt
	defect, err := c.escapedDefect(d, se, time.Duration(ap.Params.BreakerClearSeconds)*time.Second)
	return defect.predicate == "", err
}

func sharedWork(defect, candidate domain.Dossier) string {
	if defect.KRID != "" && defect.KRID == candidate.KRID {
		return "the key result"
	}
	for _, a := range defect.RepoTargets {
		for _, b := range candidate.RepoTargets {
			if a.RepoID == b.RepoID && (len(a.PathsHint) == 0 || len(b.PathsHint) == 0) {
				return "the repository"
			}
		}
	}
	return sharedFile(defect.RepoTargets, candidate.RepoTargets)
}

// sharedFile names a file that both sides change in the same repository, or "". Only this confines
// the breaker for a merge: a side without files shares none. Documents and the change log, which
// nearly every item changes, do not count.
func sharedFile(defect, candidate []domain.RepoTarget) string {
	code := func(paths []string) []string { return slices.DeleteFunc(slices.Clone(paths), domain.IsDocFile) }
	for _, a := range defect {
		for _, b := range candidate {
			if a.RepoID != b.RepoID {
				continue
			}
			if file := dispatch.SharedPath(code(a.PathsHint), code(b.PathsHint)); file != "" {
				return file
			}
		}
	}
	return ""
}

func requiredProbes(d domain.Dossier) (ids []domain.ID) {
	for _, check := range d.Intent.Acceptance {
		if check.Required && check.Kind == domain.CheckProbe {
			ids = append(ids, check.ID)
		}
	}
	return ids
}

// probesAllPassed reports whether every required probe check on d's current intent has a passing
// result recorded against d's current delivery.
func (c command) probesAllPassed(d domain.Dossier) (bool, error) {
	required := requiredProbes(d)
	if d.Delivery == nil || len(required) == 0 {
		return false, nil
	}
	results, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(required, func(checkID domain.ID) bool {
		return !slices.ContainsFunc(results, func(p domain.ProbeResult) bool {
			return p.CheckID == checkID && p.IntentRev == d.Intent.Rev && p.DeliverySHA256 == d.Delivery.ArtifactSHA256 &&
				p.Result == domain.VerificationPass
		})
	}), nil
}

// policyDisposition evaluates the side effect at the L0 boundary against the dossier's pinned policy pack.
func (c command) policyDisposition(d domain.Dossier, req CheckSideEffectRequest) (domain.DecisionLog, error) {
	if err := c.ensureGenome(); err != nil {
		return domain.DecisionLog{}, err
	}
	label, ap, err := genome.ReadAutonomyPolicy(c.ctx, c.tx, d.PolicyPackVer)
	if errors.Is(err, store.ErrNotFound) {
		return domain.DecisionLog{}, fmt.Errorf("autonomy policy unavailable: policy pack %q is not loaded", d.PolicyPackVer)
	}
	if err != nil {
		return domain.DecisionLog{}, err
	}
	facts := domain.EffectFacts{ID: domain.ID(req.OpID), Reversibility: reversibilityOf(req.Action, req.Target), FleetExposureRef: "fleet", BlastRadius: req.Target}
	if facts.PendingAssumptions, err = c.pendingUncertainties(d); err != nil {
		return domain.DecisionLog{}, err
	}
	fleet, err := c.fleetExposure(time.Duration(ap.Envelope.IrreversibleActionBudget.WindowSeconds)*time.Second, req.OpID)
	if err != nil {
		return domain.DecisionLog{}, err
	}
	next := domain.SideEffect{OpID: req.OpID, DossierID: d.ID, IntentRev: d.Intent.Rev, Action: req.Action, Target: req.Target}
	var defect defectCause
	if next.Action != domain.ActionMerge || merge.IsExternal(next) {
		defect, err = c.escapedDefect(d, next, time.Duration(ap.Params.BreakerClearSeconds)*time.Second)
		if err != nil {
			return domain.DecisionLog{}, err
		}
	}
	facts.EscapedDefect, facts.EscapedDefectItem = defect.predicate != "", defect.item
	disposition := policy(facts, ap, label, fleet)
	if disposition.HeldPredicate == breakerPredicate {
		disposition.HeldPredicate = defect.predicate
	}
	return domain.DecisionLog{PolicyVersion: label, Facts: facts, FleetExposure: fleet, Disposition: disposition}, nil
}
