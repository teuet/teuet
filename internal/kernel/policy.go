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
	"github.com/teuet/teuet/internal/store"
)

// breakerPredicate releases a hold of the circuit-breaker. policyDisposition replaces it with the
// defect in plain words.
const breakerPredicate = "no further defect reported within the breaker window, or a human authorizes the effect"

// defectHoldMark stands in what defectHold says, and in no other held predicate.
const defectHoldMark = domain.DefectMergeHold

// policy is the single autonomy evaluator (SPEC §9.10). It is pure: it reads only recorded facts
// and the autonomy policy, makes no model call, and defaults to Proceed. It holds only for
// (a) a key decision, (b) the circuit-breaker tripped by an escaped defect on this effect class, or
// (c) an irreversible effect.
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
	effects, err := c.tx.SideEffects(c.ctx, nil)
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

// escapedDefect says in plain words why the breaker holds d's effect next, or an empty cause when it does not. It
// holds when a defect inside the window (all time when window is not positive) names a dossier that
// was not closed since and already ran an effect of this class, both share code (a merge) or other work (sharedWork), and
// d's own required probe checks have not all passed since, for a merge on the delivery replayed on a
// branch that contains the faulty code. A defect is repaired once the item that its report, or a later
// one with the same evidence, names as the repair is closed. The latest such defect is named. The breaker is derived from the ledger as of c.at on every check and writes no policy.
func (c command) escapedDefect(d domain.Dossier, next domain.SideEffect, window time.Duration, proofSince time.Time, publish *MergeRefUpdate) (hold defectCause, proved bool, err error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened}})
	if err != nil {
		return defectCause{}, false, err
	}
	var delivery domain.Hash
	if d.Delivery != nil {
		delivery = d.Delivery.ArtifactSHA256
	}
	waiting, err := c.changedFiles(d, next, delivery)
	if err != nil {
		return defectCause{}, false, err
	}
	seen, repaired := map[domain.ID]bool{}, map[string]bool{}
	repairing := map[string]bool{}
	if next.Action == domain.ActionMerge {
		// The repair of d's own defect: a merge gets here only after its review and required checks.
		seen[d.ID] = true
	}
	for _, row := range slices.Backward(rows) {
		if row.DossierID == nil || row.Detail.ReasonCode == batchReopenedCode {
			continue
		}
		fault := fmt.Sprint(*row.DossierID, row.Detail.ArtifactHashes)
		if repair := domain.DefectRepair(row); repair != "" && !repaired[fault] {
			repairing[fault] = repairing[fault] || next.Action == domain.ActionMerge && repair == d.ID
			item, err := c.tx.Dossier(c.ctx, repair)
			if err != nil {
				return defectCause{}, false, err
			}
			repaired[fault] = item.State == domain.DossierConfirmed
		}
		if repaired[fault] || repairing[fault] || seen[*row.DossierID] || row.At.After(c.at) || (window > 0 && row.At.Before(c.at.Add(-window))) {
			continue
		}
		seen[*row.DossierID] = true
		named, err := c.tx.Dossier(c.ctx, *row.DossierID)
		if err != nil {
			return defectCause{}, false, err
		}
		if named.State == domain.DossierConfirmed && named.ConfirmedAt != nil && named.ConfirmedAt.After(row.At) {
			continue
		}
		effects, err := c.tx.SideEffects(c.ctx, row.DossierID)
		if err != nil {
			return defectCause{}, false, err
		}
		deliveries, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: row.DossierID, Kinds: []domain.EventKind{domain.EventRunLeased, domain.EventDossierStateChanged}})
		if err != nil {
			return defectCause{}, false, err
		}
		for _, se := range effects {
			if se.Action != next.Action || se.State != domain.SideEffectCommitted || se.UpdatedAt.After(c.at) {
				continue
			}
			shared := sharedWork(named, d)
			if next.Action == domain.ActionMerge {
				landed, err := c.changedFiles(named, se, publishedDelivery(deliveries, se.RunID))
				if err != nil {
					return defectCause{}, false, err
				}
				shared = sharedFile(landed, waiting)
			}
			if shared == "" {
				continue
			}
			cleared, err := c.probesAllPassed(d)
			if next.Action == domain.ActionMerge {
				cleared, err = c.probesPassedSince(d, later(se.UpdatedAt, proofSince), true, publish)
			}
			if err != nil || cleared {
				return defectCause{}, err == nil && next.Action == domain.ActionMerge, err
			}
			return defectCause{predicate: defectHold(named, row, shared, next.Action, next.Action == domain.ActionMerge && provableMerge(d), window), item: named.ID}, false, nil
		}
	}
	return defectCause{}, false, nil
}

// provableMerge reports whether the required checks of d can pass on the merged tree before the merge:
// only a delivery to one repository is replayed for them.
func provableMerge(d domain.Dossier) bool {
	return len(d.RepoTargets) == 1 && len(requiredMergeChecks(d)) > 0
}

// heldVerification chooses the next step for a merge whose hold still stands.
func (c command) heldVerification(d domain.Dossier, se domain.SideEffect) (hold defectHoldDecision, err error) {
	hold.held = true
	ask := heldMergeQuestion(d, se)
	required := requiredMergeChecks(d)
	results, rows, runs, failure, err := c.mergeProofEvidence(d, se.UpdatedAt)
	if err != nil {
		return hold, err
	}
	if probesPassOnTree(d, required, results, rows, runs, "", "") {
		head, err := c.mergeProofHead(d)
		if err != nil {
			return hold, err
		}
		// A retry is useful when the target moved after the proof started.
		// A verifier that started on the current target and reported another
		// base needs the checkout or target to change before trying again.
		recent := slices.DeleteFunc(slices.Clone(runs), func(run domain.Run) bool {
			return run.LeasedAt.Before(head.at)
		})
		matchesHead := head.provedBy(d, required, results, rows, runs)
		hold.retry = !matchesHead && !probesPassOnTree(d, required, results, rows, recent, "", "")
		if !hold.retry {
			hold.question = mergeQuestion(se.Target, se.HeldPredicate) +
				" The checked tree passed, but the merge still needs authorization."
			if !matchesHead {
				hold.question = mergeQuestion(se.Target, se.HeldPredicate) +
					" The checks passed on a different base than the current target " + head.oid + "."
			}
		}
		return hold, nil
	}
	if failure.EventID != "" {
		oldQuestion, err := c.legacyHeldScopedQuestion(d, se, failure)
		hold.retry, hold.question = oldQuestion.ID != "", ask
		return hold, err
	}
	hold.retry = true
	missing := passesWithoutReplay(d, required, results, probeOIDs(rows, domain.TestedTreeField), probeOIDs(rows, domain.TargetCommitField), runs)
	switch len(missing) {
	case 1:
		if d.WaitingOn == domain.WaitNode {
			hold.retry, hold.question = false, ask
			return hold, nil
		}
		hold.retryFrom = &missing[0]
	case 0:
		if probesPassed(d, required, results, nil, time.Time{}) {
			hold.retry, hold.question = false, ask
			return hold, nil
		}
	default:
		hold.retry, hold.question = false, mergeQuestion(se.Target, se.HeldPredicate)+
			" The node does not report the checked tree and target commit and should be upgraded."
		return hold, nil
	}
	if d.WaitingOn == domain.WaitNode || slices.ContainsFunc(results, func(p domain.ProbeResult) bool {
		return p.Result == domain.VerificationFail
	}) {
		hold.question = ask
	}
	return hold, nil
}

// proofRuns includes verifier leases recorded after the hold, even when the
// hold and the lease were written by the same pull at the same clock time.
func (c command) proofRuns(d domain.Dossier, runs []domain.Run, since time.Time) ([]domain.Run, error) {
	var fresh []domain.Run
	var afterHold map[domain.ID]bool
	for _, run := range runs {
		if run.Role != domain.RunVerifier || run.Kind == domain.KindShadow || run.LeasedAt == nil || run.LeasedAt.Before(since) {
			continue
		}
		if run.LeasedAt.Equal(since) {
			if afterHold == nil {
				rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Window: domain.TimeRange{From: since},
					Kinds: []domain.EventKind{domain.EventSideEffectRequested, domain.EventSideEffectFenceRejected, domain.EventRunLeased}})
				if err != nil {
					return nil, err
				}
				afterHold = make(map[domain.ID]bool)
				held := false
				for _, row := range rows {
					if !row.At.Equal(since) {
						continue
					}
					if row.Detail.ReasonCode == authorizationRequired &&
						slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
						held = true
					}
					if held && row.Kind == domain.EventRunLeased {
						afterHold[row.EntityID] = true
					}
				}
			}
			if !afterHold[run.ID] {
				continue
			}
		}
		fresh = append(fresh, run)
	}
	return fresh, nil
}

// passesWithoutReplay counts complete passes that lack tree or base evidence.
func passesWithoutReplay(d domain.Dossier, required []domain.ID, results []domain.ProbeResult, trees, bases map[domain.ID]string, runs []domain.Run) (missing []domain.ID) {
	for _, run := range runs {
		if run.EndedAt == nil {
			continue
		}
		passed := make(map[domain.ID]bool)
		lacksReplay := false
		for _, p := range results {
			tree, recorded := trees[p.ID]
			if recorded && p.RunID == run.ID && p.IntentRev == d.Intent.Rev && p.DeliverySHA256 == d.Delivery.ArtifactSHA256 &&
				p.Result == domain.VerificationPass && slices.Contains(required, p.CheckID) {
				passed[p.CheckID] = true
				lacksReplay = lacksReplay || tree == "" || bases[p.ID] == ""
			}
		}
		if lacksReplay && len(passed) == len(required) {
			missing = append(missing, run.ID)
		}
	}
	return missing
}

// defectHold names what the effect waits for, the defect and how long it holds, worded to follow
// "waits for". The end of the window does not release a held effect (decideDefectHold).
func defectHold(named domain.Dossier, row domain.AuditRow, shared string, action domain.SideEffectAction, provable bool, window time.Duration) string {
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
		until = fmt.Sprintf(" New ones are held until %s, this one also after that.", row.At.Add(window).UTC().Format(minute))
	}
	waits, answer := fmt.Sprintf("a person to approve this %s", action), " Approve or deny it in the open question of this item."
	if provable {
		waits, answer = "the required checks of this merge on the merged tree", ""
	}
	return fmt.Sprintf("%s, because item %s %q, which shares %s with this one,"+defectHoldMark+"%s%s.%s It goes on by itself when that item is closed again, the item that a defect report names as the repair is closed, or the required checks of this one have passed on the merged tree.%s",
		waits, named.Handle.Handle, named.DisplayTitle(), shared, row.At.UTC().Format(minute), reason, until, answer)
}

type defectHoldDecision struct {
	held, over, proved bool
	retry              bool
	retryFrom          *domain.ID
	question           string
}

// decideDefectHold uses the same release decision for receipts and lease preparation.
func (c command) decideDefectHold(d domain.Dossier, se domain.SideEffect) (defectHoldDecision, error) {
	if se.HeldPredicate != breakerPredicate && !strings.Contains(se.HeldPredicate, defectHoldMark) {
		return defectHoldDecision{}, nil
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil || slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		return isSideEffectAuthorizationAsk(ask, d.Owner, se.OpID) && ask.State == domain.AskAnswered &&
			ask.ClosedAt != nil && !ask.ClosedAt.Before(se.UpdatedAt)
	}) {
		return defectHoldDecision{}, err
	}
	_, ap, err := genome.ReadAutonomyPolicy(c.ctx, c.tx, d.PolicyPackVer)
	if err != nil {
		return defectHoldDecision{}, err
	}
	asOfHold := c
	asOfHold.at = se.UpdatedAt
	defect, proved, err := asOfHold.publicationDefect(d, se, time.Duration(ap.Params.BreakerClearSeconds)*time.Second, se.UpdatedAt, nil)
	if err != nil {
		return defectHoldDecision{}, err
	}
	if se.Action != domain.ActionMerge || !provableMerge(d) {
		return defectHoldDecision{held: true, over: defect.predicate == "", question: heldMergeQuestion(d, se)}, nil
	}
	if defect.predicate == "" {
		if proved {
			return defectHoldDecision{held: true, over: true, proved: true}, nil
		}
		failure, err := c.heldMergeFailure(d)
		if err != nil {
			return defectHoldDecision{}, err
		}
		// A failed upgrade recheck still needs attention even if the defect clears.
		if failure.Detail.ReasonCode != heldScopedRecheckFailed || failure.At.Before(se.UpdatedAt) {
			ask, err := c.legacyHeldScopedQuestion(d, se, failure)
			if err != nil || ask.ID == "" {
				return defectHoldDecision{held: true, over: true}, err
			}
		}
		proved, err := c.probesPassedSince(d, se.UpdatedAt, true, nil)
		if err != nil || proved {
			return defectHoldDecision{held: true, over: proved, proved: proved}, err
		}
	}
	return c.heldVerification(d, se)
}

// settleDefectHold applies the decision and removes queued proof work when it is no longer owed.
func (c command) settleDefectHold(d domain.Dossier, se domain.SideEffect) (defectHoldDecision, bool, error) {
	if !awaitingSideEffectAuthorization(se, d) ||
		(se.HeldPredicate != breakerPredicate && !strings.Contains(se.HeldPredicate, defectHoldMark)) {
		return defectHoldDecision{}, false, nil
	}
	run, err := c.tx.Run(c.ctx, se.RunID)
	if err != nil || run.EndedAt == nil {
		return defectHoldDecision{}, false, err
	}
	hold, err := c.decideDefectHold(d, se)
	if err != nil || !hold.held {
		return hold, false, err
	}
	reason := dispatch.DefectHoldEndedCode
	if hold.proved {
		reason = dispatch.DefectHoldProvedCode
	}
	if hold.over {
		se.HeldPredicate = ""
		if se, err = c.saveSideEffectOutcome(se, se.State, "", reason, false, nil); err != nil {
			return hold, false, err
		}
		if err := c.withdrawEffectAsks(se, domain.AboutAuthorization); err != nil {
			return hold, false, err
		}
	}
	if hold.retry || !provableMerge(d) {
		return hold, hold.over, nil
	}
	if hold.over && !hold.proved {
		ready, err := dispatch.MutationAllowsMerge(c.ctx, c.tx, d)
		if err != nil || !ready {
			return hold, hold.over, err
		}
	} else if !hold.over {
		reason = authorizationRequired
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return hold, false, err
	}
	revoked := false
	for _, run := range runs {
		if run.Role == domain.RunVerifier && run.Kind == domain.KindItem && run.IntentRev == d.Intent.Rev &&
			run.EndedAt == nil && run.LeaseEpoch == 0 {
			if err := c.revokeRun(run, reason); err != nil {
				return hold, false, err
			}
			revoked = true
		}
	}
	return hold, hold.over || revoked, nil
}

// changedFiles narrows the targets of d to what se publishes of delivery: its repository, with the
// files recorded for the commit in place of paths_hint. What is not recorded keeps the hint.
func (c command) changedFiles(d domain.Dossier, se domain.SideEffect, delivery domain.Hash) ([]domain.RepoTarget, error) {
	if delivery == "" {
		return d.RepoTargets, nil
	}
	d.Delivery = &domain.Delivery{ArtifactSHA256: delivery}
	entry, manifest, err := publishedEntry(c.ctx, c.tx, d, se)
	if err != nil {
		return nil, err
	}
	if len(manifest) == 0 && len(d.RepoTargets) == 1 {
		entry.RepoID = d.RepoTargets[0].RepoID
	}
	i := slices.IndexFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return t.RepoID == entry.RepoID })
	if i < 0 {
		return d.RepoTargets, nil
	}
	target := d.RepoTargets[i]
	files, err := dispatch.EntryFiles(c.ctx, c.tx, d, entry)
	if len(files) > 0 {
		target.PathsHint = files
	}
	return []domain.RepoTarget{target}, err
}

// sharedWork names what relates two items for an effect other than a merge, or "". Such an effect
// need not change a file, so the key result or a repository without paths_hint relates them too.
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
	return c.probesPassedSince(d, time.Time{}, false, nil)
}

// probesPassedSince looks for passes after since. Merged proof needs one fresh verifier
// run on a replayed tree, which the publication fence matches to the candidate tree.
func (c command) probesPassedSince(d domain.Dossier, since time.Time, merged bool, publish *MergeRefUpdate) (bool, error) {
	required := requiredProbes(d)
	if d.Delivery == nil || !merged && len(required) == 0 || merged && !provableMerge(d) {
		return false, nil
	}
	if merged {
		results, rows, runs, _, err := c.mergeProofEvidence(d, since)
		if err != nil {
			return false, err
		}
		required := requiredMergeChecks(d)
		if publish != nil {
			if !domain.ValidOID(publish.TreeOID) || !domain.ValidOID(publish.OldOID) {
				return false, nil
			}
			tree, base := publish.TreeOID, publish.OldOID
			if publish.CheckReplay != nil {
				tree, base = publish.CheckReplay.Checked.Tree, publish.CheckReplay.Checked.Base
			}
			return probesPassOnTree(d, required, results, rows, runs, tree, base), nil
		}
		head, err := c.mergeProofHead(d)
		return err == nil && head.provedBy(d, required, results, rows, runs), err
	}
	results, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return false, err
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	return probesPassed(d, required, results, runs, since), nil
}

func requiredMergeChecks(d domain.Dossier) (ids []domain.ID) {
	for _, check := range d.Intent.Acceptance {
		if check.Required && (check.Kind.IsCommand() || check.Kind == "") {
			ids = append(ids, check.ID)
		}
	}
	return ids
}

// mergeProofEvidence keeps proof for this delivery after the hold and any real failure.
func (c command) mergeProofEvidence(d domain.Dossier, since time.Time) ([]domain.ProbeResult, []domain.AuditRow, []domain.Run, domain.AuditRow, error) {
	var failure domain.AuditRow
	results, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return nil, nil, nil, failure, err
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return nil, nil, nil, failure, err
	}
	merged := make(map[domain.ID]bool)
	for _, run := range runs {
		if run.Role == domain.RunMerge && run.Kind != domain.KindShadow {
			merged[run.ID] = true
		}
	}
	runs, err = c.proofRuns(d, runs, since)
	if err != nil {
		return nil, nil, nil, failure, err
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID,
		Kinds: []domain.EventKind{domain.EventProbeRecorded, domain.EventHeldMergeChecked}})
	if err != nil {
		return nil, nil, nil, failure, err
	}
	failure = heldMergeFailure(d, rows)
	if failure.At.Before(since) {
		failure = domain.AuditRow{}
	}
	required := requiredMergeChecks(d)
	verifiers := make(map[domain.ID]bool, len(runs))
	for _, run := range runs {
		verifiers[run.ID] = true
	}
	eligible := make(map[domain.ID]domain.ProbeResult)
	for _, p := range results {
		if p.IntentRev != d.Intent.Rev || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 ||
			(p.CheckID != domain.ScopedCheckID && !slices.Contains(required, p.CheckID)) {
			continue
		}
		if verifiers[p.RunID] || (merged[p.RunID] && p.Result == domain.VerificationFail && !p.RecordedAt.Before(since)) {
			eligible[p.ID] = p
		}
	}
	results = results[:0]
	var failedRun domain.ID
	for _, row := range rows {
		if row.EventID == failure.EventID {
			results = results[:0]
		}
		if p, ok := eligible[row.EntityID]; ok && row.Kind == domain.EventProbeRecorded {
			if p.Result == domain.VerificationFail {
				results = results[:0]
				failedRun = p.RunID
			}
			if p.RunID != failedRun || p.Result == domain.VerificationFail {
				results = append(results, p)
			}
		}
	}
	return results, rows, runs, failure, nil
}

func probesPassed(d domain.Dossier, required []domain.ID, results []domain.ProbeResult, runs []domain.Run, since time.Time) bool {
	fresh := map[domain.ID]bool{}
	for _, run := range runs {
		fresh[run.ID] = run.LeasedAt != nil && run.LeasedAt.After(since)
	}
	return !slices.ContainsFunc(required, func(checkID domain.ID) bool {
		return !slices.ContainsFunc(results, func(p domain.ProbeResult) bool {
			return p.CheckID == checkID && p.IntentRev == d.Intent.Rev && p.DeliverySHA256 == d.Delivery.ArtifactSHA256 &&
				p.Result == domain.VerificationPass && (since.IsZero() || fresh[p.RunID])
		})
	})
}

type mergeProofTarget struct {
	oid    string
	at     time.Time
	shared bool
}

func (head mergeProofTarget) provedBy(d domain.Dossier, required []domain.ID, results []domain.ProbeResult, rows []domain.AuditRow, runs []domain.Run) bool {
	if probesPassOnTree(d, required, results, rows, runs, "", head.oid) {
		return true
	}
	if !head.shared {
		return false
	}
	// A shared remote can advance outside L0. A verifier that fetched it
	// after the last fleet publication can report that newer base.
	newer := slices.DeleteFunc(slices.Clone(runs), func(run domain.Run) bool {
		return !run.LeasedAt.After(head.at)
	})
	return probesPassOnTree(d, required, results, rows, newer, "", "")
}

// mergeProofHead combines the observer's protected ref with subsequent fleet
// publications. Shared Git is observed by the publishing node, since the
// observer's local ref need not track the remote branch.
func (c command) mergeProofHead(d domain.Dossier) (mergeProofTarget, error) {
	repo, err := c.tx.Repository(c.ctx, d.RepoTargets[0].RepoID)
	if err != nil {
		return mergeProofTarget{}, err
	}
	ref, err := dispatch.ProtectedRef(repo, d)
	if err != nil {
		return mergeProofTarget{}, nil
	}
	entry, err := repo.Target(ref)
	if err != nil || entry.External() != "" {
		return mergeProofTarget{}, nil
	}
	head := mergeProofTarget{shared: entry.PublishTo != ""}
	if !head.shared {
		for _, tip := range repo.RefTips {
			if tip.Ref == ref && domain.ValidOID(tip.OID) {
				head.oid, head.at = tip.OID, repo.RegisteredAt
				// An unchanged scan updates freshness even when its local ref is
				// behind a fleet publication. Only a recorded checkpoint orders it.
				scans, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &repo.ID,
					Kinds: []domain.EventKind{domain.EventRepoScanned}})
				if err != nil {
					return mergeProofTarget{}, err
				}
				if len(scans) != 0 {
					head.at = scans[len(scans)-1].At
				}
				break
			}
		}
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSideEffectCommitted},
		Window: domain.TimeRange{From: head.at}})
	if err != nil {
		return mergeProofTarget{}, err
	}
	for _, row := range slices.Backward(rows) {
		se, err := c.tx.SideEffect(c.ctx, domain.Hash(row.EntityID))
		if err != nil {
			return mergeProofTarget{}, err
		}
		if se.State != domain.SideEffectCommitted || se.Action != domain.ActionMerge || !domain.ValidOID(se.ResultRef) {
			continue
		}
		landed, err := c.tx.Dossier(c.ctx, se.DossierID)
		if err != nil {
			return mergeProofTarget{}, err
		}
		if _, branch, ok := effectBranch([]domain.Repository{repo}, landed.RepoTargets, se); !ok || branch != ref {
			continue
		}
		head.oid, head.at = se.ResultRef, row.At
		break
	}
	return head, nil
}

// probesPassOnTree requires one verifier to have passed every required probe
// on the same tree, and on the publication tree when provided.
func probesPassOnTree(d domain.Dossier, required []domain.ID, results []domain.ProbeResult, rows []domain.AuditRow, runs []domain.Run, tree, base string) bool {
	trees, bases := probeOIDs(rows, domain.TestedTreeField), probeOIDs(rows, domain.TargetCommitField)
	for _, run := range runs {
		if run.Role != domain.RunVerifier || run.LeasedAt == nil || run.EndedAt == nil || run.Outcome == nil || *run.Outcome != domain.RunSucceeded {
			continue
		}
		passed := make(map[domain.ReplayBasis]map[domain.ID]bool)
		for _, p := range results {
			key := domain.ReplayBasis{Tree: trees[p.ID], Base: bases[p.ID]}
			if p.RunID != run.ID || p.IntentRev != d.Intent.Rev || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 ||
				p.Result != domain.VerificationPass || key.Tree == "" || key.Base == "" ||
				(tree != "" && tree != key.Tree) || (base != "" && base != key.Base) {
				continue
			}
			if passed[key] == nil {
				passed[key] = make(map[domain.ID]bool)
			}
			passed[key][p.CheckID] = true
		}
		for _, checks := range passed {
			if len(required) != 0 && !slices.ContainsFunc(required, func(id domain.ID) bool { return !checks[id] }) {
				return true
			}
		}
	}
	return false
}

// probeOIDs includes each probe that ran, with an empty value when it reported no OID for field.
func probeOIDs(rows []domain.AuditRow, field string) map[domain.ID]string {
	oids := make(map[domain.ID]string)
	for _, row := range rows {
		if row.Kind != domain.EventProbeRecorded || strings.HasPrefix(row.Detail.ReasonCode, "reused_from:") {
			continue
		}
		oids[row.EntityID] = ""
		for _, change := range row.Detail.Changes {
			var oid string
			if change.Field == field && json.Unmarshal(change.After, &oid) == nil && domain.ValidOID(oid) {
				oids[row.EntityID] = oid
				break
			}
		}
	}
	return oids
}

// publicationDefect keeps an existing hold tied to this delivery when its
// original breaker window has expired. A renewed hold must get fresh proof.
func (c command) publicationDefect(d domain.Dossier, next domain.SideEffect, window time.Duration, proofSince time.Time, publish *MergeRefUpdate) (hold defectCause, proved bool, err error) {
	defect, proved, err := c.escapedDefect(d, next, window, proofSince, publish)
	if err != nil || defect.predicate != "" || next.Action != domain.ActionMerge {
		return defect, proved, err
	}
	op := domain.ID(next.OpID)
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &op,
		Kinds: []domain.EventKind{domain.EventSideEffectRequested, domain.EventSideEffectFenceRejected}})
	if err != nil || len(rows) == 0 {
		return defectCause{}, proved, err
	}
	matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
	if err != nil {
		return defectCause{}, false, err
	}
	for _, row := range slices.Backward(rows) {
		decision := row.Detail.Decision
		if decision == nil ||
			!strings.Contains(decision.Disposition.HeldPredicate, defectHoldMark) ||
			len(row.Detail.RelatedIDs) == 0 || !matches[row.Detail.RelatedIDs[0]] {
			continue
		}
		c.at = row.At
		defect, passed, err := c.escapedDefect(d, next, window, later(row.At, proofSince), publish)
		if err != nil || defect.predicate != "" {
			return defect, false, err
		}
		proved = proved || passed
	}
	return defectCause{}, proved, nil
}

// policyDisposition evaluates the side effect at the L0 boundary against the dossier's pinned policy pack.
func (c command) policyDisposition(d domain.Dossier, req CheckSideEffectRequest) (domain.DecisionLog, error) {
	return c.effectDisposition(d, req, false)
}

func (c command) effectDisposition(d domain.Dossier, req CheckSideEffectRequest, checkedBatch bool) (domain.DecisionLog, error) {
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
	if !checkedBatch || !provableMerge(d) {
		defect, _, err = c.publicationDefect(d, next, time.Duration(ap.Params.BreakerClearSeconds)*time.Second, time.Time{}, req.Publish)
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
