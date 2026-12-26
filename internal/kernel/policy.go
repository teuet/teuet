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

// escapedDefect says in plain words why the breaker holds d's effect next, or "" when it does not. It
// holds when a defect inside the window (all time when window is not positive) names a dossier that
// was not closed since and already ran an effect of this class, both share code (a merge) or other work (sharedWork), and
// d's own required probe checks have not all passed since, for a merge on the delivery replayed on a
// branch that contains the faulty code. A defect is repaired once the item that its report, or a later
// one with the same evidence, names as the repair is closed. The latest such defect is named. The breaker is derived from the ledger as of c.at on every check and writes no policy.
func (c command) escapedDefect(d domain.Dossier, next domain.SideEffect, window time.Duration, proofSince time.Time, publish *MergeRefUpdate) (hold string, proved bool, err error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened}})
	if err != nil {
		return "", false, err
	}
	var delivery domain.Hash
	if d.Delivery != nil {
		delivery = d.Delivery.ArtifactSHA256
	}
	waiting, err := c.changedFiles(d, next, delivery)
	if err != nil {
		return "", false, err
	}
	seen, repaired := map[domain.ID]bool{}, map[string]bool{}
	if next.Action == domain.ActionMerge {
		// The repair of d's own defect: a merge gets here only after its review and required checks.
		seen[d.ID] = true
	}
	for _, row := range slices.Backward(rows) {
		if row.DossierID == nil {
			continue
		}
		fault := fmt.Sprint(*row.DossierID, row.Detail.ArtifactHashes)
		if repair := defectRepair(row); repair != "" && !repaired[fault] {
			item, err := c.tx.Dossier(c.ctx, repair)
			if err != nil {
				return "", false, err
			}
			repaired[fault] = item.State == domain.DossierConfirmed
		}
		if repaired[fault] || seen[*row.DossierID] || row.At.After(c.at) || (window > 0 && row.At.Before(c.at.Add(-window))) {
			continue
		}
		seen[*row.DossierID] = true
		named, err := c.tx.Dossier(c.ctx, *row.DossierID)
		if err != nil {
			return "", false, err
		}
		if named.State == domain.DossierConfirmed && named.ConfirmedAt != nil && named.ConfirmedAt.After(row.At) {
			continue
		}
		effects, err := c.tx.SideEffects(c.ctx, row.DossierID)
		if err != nil {
			return "", false, err
		}
		deliveries, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: row.DossierID, Kinds: []domain.EventKind{domain.EventRunLeased, domain.EventDossierStateChanged}})
		if err != nil {
			return "", false, err
		}
		for _, se := range effects {
			if se.Action != next.Action || se.State != domain.SideEffectCommitted || se.UpdatedAt.After(c.at) {
				continue
			}
			shared := sharedWork(named, d)
			if next.Action == domain.ActionMerge {
				landed, err := c.changedFiles(named, se, publishedDelivery(deliveries, se.RunID))
				if err != nil {
					return "", false, err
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
				return "", err == nil && next.Action == domain.ActionMerge, err
			}
			return defectHold(named, row, shared, next.Action, next.Action == domain.ActionMerge && provableMerge(d), window), false, nil
		}
	}
	return "", false, nil
}

// defectRepair is the item that the report of a defect names as its repair, or "".
func defectRepair(row domain.AuditRow) domain.ID {
	if row.Kind != domain.EventDefectReported || row.Detail.ReasonCode != "" || len(row.Detail.RelatedIDs) == 0 {
		return ""
	}
	return row.Detail.RelatedIDs[0]
}

// provableMerge reports whether the required checks of d can pass on the merged tree before the merge:
// only a delivery to one repository is replayed for them.
func provableMerge(d domain.Dossier) bool {
	return len(d.RepoTargets) == 1 && len(requiredProbes(d)) > 0
}

// defectHoldProof decides whether to keep checking a held merge and what to ask if proof is missing.
// A complete pass without tree evidence gets one retry, preferably away from the node that ran it.
func (c command) defectHoldProof(d domain.Dossier, se domain.SideEffect, runs []domain.Run) (proving bool, retryFrom *domain.ID, question string, err error) {
	ask := heldMergeQuestion(d, se)
	if !provableMerge(d) {
		return false, nil, ask, nil
	}
	failure, err := c.heldMergeFailure(d)
	if err != nil {
		return false, nil, "", err
	}
	if failure.EventID != "" {
		oldQuestion, err := c.legacyHeldScopedQuestion(d, se, failure)
		return oldQuestion.ID != "", nil, ask, err
	}
	results, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return false, nil, "", err
	}
	runs, err = c.proofRuns(d, runs, se.UpdatedAt)
	if err != nil {
		return false, nil, "", err
	}
	results = slices.DeleteFunc(results, func(p domain.ProbeResult) bool {
		return !slices.ContainsFunc(runs, func(run domain.Run) bool { return run.ID == p.RunID })
	})
	required := requiredProbes(d)
	if probesPassed(d, required, results, nil, time.Time{}) {
		rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
		if err != nil {
			return false, nil, "", err
		}
		missing := passesWithoutReplay(d, required, results, probeOIDs(rows, domain.TestedTreeField), probeOIDs(rows, domain.TargetCommitField), runs)
		switch len(missing) {
		case 0:
			// A coherent proof that no longer matches the target can be replaced
			// by another verifier, without asking for authorization.
			if probesPassOnTree(d, required, results, rows, runs, time.Time{}, "") {
				return true, nil, "", nil
			}
			return false, nil, ask, nil
		case 1:
			if d.WaitingOn == domain.WaitNode {
				return false, nil, ask, nil
			}
			retryFrom = &missing[0]
		default:
			return false, nil, mergeQuestion(se.Target, se.HeldPredicate) +
				" The node does not report the checked tree and target commit and should be upgraded.", nil
		}
	}
	failed := slices.ContainsFunc(results, func(p domain.ProbeResult) bool {
		return p.Result == domain.VerificationFail && p.IntentRev == d.Intent.Rev &&
			p.DeliverySHA256 == d.Delivery.ArtifactSHA256 && slices.Contains(required, p.CheckID)
	})
	if failed || d.WaitingOn == domain.WaitNode {
		return true, retryFrom, ask, nil
	}
	return true, retryFrom, "", nil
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
// "waits for". The end of the window does not release a held effect (defectHoldOver).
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

// defectHoldOver reports whether se, held for a defect, is held no longer: the item with the defect
// was closed again or the defect repaired in another item, the required probes of d have passed, or it
// was d's own defect that an earlier release did not spare. The breaker is asked as of the hold, so
// neither the end of a window nor a defect found later changes the answer. held is false for another
// hold and once a person has answered this one.
func (c command) defectHoldOver(d domain.Dossier, se domain.SideEffect) (held, over, proved bool, err error) {
	if se.HeldPredicate != breakerPredicate && !strings.Contains(se.HeldPredicate, defectHoldMark) {
		return false, false, false, nil
	}
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil || slices.ContainsFunc(asks, func(ask domain.Ask) bool {
		return isSideEffectAuthorizationAsk(ask, d.Owner, se.OpID) && ask.State == domain.AskAnswered &&
			ask.ClosedAt != nil && !ask.ClosedAt.Before(se.UpdatedAt)
	}) {
		return false, false, false, err
	}
	_, ap, err := genome.ReadAutonomyPolicy(c.ctx, c.tx, d.PolicyPackVer)
	if err != nil {
		return false, false, false, err
	}
	c.at = se.UpdatedAt
	defect, proved, err := c.publicationDefect(d, se, time.Duration(ap.Params.BreakerClearSeconds)*time.Second, se.UpdatedAt, nil)
	if err != nil || defect != "" || se.Action != domain.ActionMerge || !provableMerge(d) {
		return true, defect == "", proved, err
	}
	failure, err := c.heldMergeFailure(d)
	if err != nil || failure.Detail.ReasonCode == heldScopedRecheckFailed && !failure.At.Before(se.UpdatedAt) {
		return true, false, false, err
	}
	// An existing question still needs its upgrade recheck if the defect clears first.
	ask, err := c.legacyHeldScopedQuestion(d, se, failure)
	return true, ask.ID == "", proved, err
}

// releaseDefectHold ends the hold of a merge when defectHoldOver says so; the ordinary merge then
// checks all again. held reports a hold that stands.
func (c command) releaseDefectHold(d domain.Dossier, se domain.SideEffect) (released, held bool, err error) {
	if !awaitingSideEffectAuthorization(se, d) {
		return false, false, nil
	}
	run, err := c.tx.Run(c.ctx, se.RunID)
	if err != nil || run.EndedAt == nil {
		return false, false, err
	}
	held, over, proved, err := c.defectHoldOver(d, se)
	if err != nil || !over {
		return false, held, err
	}
	reason := dispatch.DefectHoldEndedCode
	if proved {
		reason = dispatch.DefectHoldProvedCode
	}
	se.HeldPredicate = ""
	if se, err = c.saveSideEffectOutcome(se, se.State, "", reason, false, nil); err != nil {
		return false, false, err
	}
	if err := c.withdrawEffectAsks(se, domain.AboutAuthorization); err != nil {
		return false, false, err
	}
	if run.LeasedAt != nil || proved || !provableMerge(d) {
		return true, false, nil
	}
	matches, err := dispatch.PinnedDeliveryRuns(c.ctx, c.tx, d)
	if err != nil || !matches[se.RunID] {
		return true, false, err
	}
	ready, err := dispatch.MutationAllowsMerge(c.ctx, c.tx, d)
	if err != nil || !ready {
		return true, false, err
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return false, false, err
	}
	for _, run := range runs {
		if run.Role == domain.RunVerifier && run.Kind == domain.KindItem && run.IntentRev == d.Intent.Rev &&
			run.EndedAt == nil && run.LeaseEpoch == 0 {
			if err := c.revokeRun(run, reason); err != nil {
				return false, false, err
			}
		}
	}
	return true, false, nil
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
	if len(required) == 0 || d.Delivery == nil {
		return false, nil
	}
	if merged {
		if inherited, err := c.heldMergeInheritedFailure(d); inherited || err != nil {
			return false, err
		}
	}
	results, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return false, err
	}
	runs, err := c.tx.Runs(c.ctx, &d.ID)
	if err != nil {
		return false, err
	}
	if merged {
		rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
		if err != nil {
			return false, err
		}
		var tree string
		if publish != nil {
			tree = publish.TreeOID
			if !domain.ValidOID(tree) {
				return false, nil
			}
		}
		runs, err = c.proofRuns(d, runs, since)
		if err != nil {
			return false, err
		}
		passed := probesPassOnTree(d, required, results, rows, runs, time.Time{}, tree)
		if tree != "" || !passed {
			return passed, nil
		}
		results, err = c.probesOnTarget(d, rows, runs, results)
		if err != nil {
			return false, err
		}
		return probesPassOnTree(d, required, results, rows, runs, time.Time{}, ""), nil
	}
	return probesPassed(d, required, results, runs, since), nil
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

// probesOnTarget drops passes whose replay base has been superseded. A verifier
// reads the protected ref after leasing, so it can also observe an advance
// that has not reached the ledger yet.
func (c command) probesOnTarget(d domain.Dossier, rows []domain.AuditRow, runs []domain.Run, results []domain.ProbeResult) ([]domain.ProbeResult, error) {
	if len(d.RepoTargets) != 1 {
		return nil, nil
	}
	first := *runs[0].LeasedAt
	for _, run := range runs[1:] {
		if run.LeasedAt.Before(first) {
			first = *run.LeasedAt
		}
	}
	head, observedAt, err := c.mergeProofHead(d, first)
	if err != nil {
		return nil, err
	}
	bases := probeOIDs(rows, domain.TargetCommitField)
	newer := make(map[domain.ID]bool)
	for _, run := range runs {
		newer[run.ID] = run.LeasedAt.After(observedAt)
	}
	return slices.DeleteFunc(results, func(p domain.ProbeResult) bool {
		base := bases[p.ID]
		return base == "" || (head != "" && base != head && !newer[p.RunID])
	}), nil
}

// mergeProofHead combines the observer's protected ref with subsequent fleet
// publications. Shared Git is observed by the publishing node, since the
// observer's local ref need not track the remote branch.
func (c command) mergeProofHead(d domain.Dossier, since time.Time) (string, time.Time, error) {
	repo, err := c.tx.Repository(c.ctx, d.RepoTargets[0].RepoID)
	if err != nil {
		return "", time.Time{}, err
	}
	ref, err := dispatch.ProtectedRef(repo, d)
	if err != nil {
		return "", time.Time{}, nil
	}
	entry, err := repo.Target(ref)
	if err != nil || entry.External() != "" {
		return "", time.Time{}, nil
	}
	var head string
	var observedAt time.Time
	if entry.PublishTo == "" {
		for _, tip := range repo.RefTips {
			if tip.Ref == ref && domain.ValidOID(tip.OID) {
				head, observedAt = tip.OID, repo.RegisteredAt
				if repo.LastScanAt != nil {
					observedAt = *repo.LastScanAt
				}
				break
			}
		}
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSideEffectCommitted},
		Window: domain.TimeRange{From: later(since, observedAt)}})
	if err != nil {
		return "", time.Time{}, err
	}
	for _, row := range slices.Backward(rows) {
		se, err := c.tx.SideEffect(c.ctx, domain.Hash(row.EntityID))
		if err != nil {
			return "", time.Time{}, err
		}
		if se.State != domain.SideEffectCommitted || se.Action != domain.ActionMerge || !domain.ValidOID(se.ResultRef) {
			continue
		}
		landed, err := c.tx.Dossier(c.ctx, se.DossierID)
		if err != nil {
			return "", time.Time{}, err
		}
		if _, branch, ok := effectBranch([]domain.Repository{repo}, landed.RepoTargets, se); !ok || branch != ref {
			continue
		}
		return se.ResultRef, row.At, nil
	}
	return head, observedAt, nil
}

// probesPassOnTree requires one verifier to have passed every required probe
// on the same tree, and on the publication tree when provided.
func probesPassOnTree(d domain.Dossier, required []domain.ID, results []domain.ProbeResult, rows []domain.AuditRow, runs []domain.Run, since time.Time, tree string) bool {
	trees := probeOIDs(rows, domain.TestedTreeField)
	for _, run := range runs {
		if run.Role != domain.RunVerifier || run.LeasedAt == nil || !run.LeasedAt.After(since) {
			continue
		}
		passed := make(map[string]map[domain.ID]bool)
		for _, p := range results {
			oid := trees[p.ID]
			if p.RunID == run.ID && p.IntentRev == d.Intent.Rev && p.DeliverySHA256 == d.Delivery.ArtifactSHA256 &&
				p.Result == domain.VerificationPass && oid != "" && (tree == "" || oid == tree) {
				if passed[oid] == nil {
					passed[oid] = make(map[domain.ID]bool)
				}
				passed[oid][p.CheckID] = true
			}
		}
		for _, checks := range passed {
			if !slices.ContainsFunc(required, func(id domain.ID) bool { return !checks[id] }) {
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
		if strings.HasPrefix(row.Detail.ReasonCode, "reused_from:") {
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
func (c command) publicationDefect(d domain.Dossier, next domain.SideEffect, window time.Duration, proofSince time.Time, publish *MergeRefUpdate) (hold string, proved bool, err error) {
	defect, proved, err := c.escapedDefect(d, next, window, proofSince, publish)
	if err != nil || defect != "" || next.Action != domain.ActionMerge {
		return defect, proved, err
	}
	op := domain.ID(next.OpID)
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &op,
		Kinds: []domain.EventKind{domain.EventSideEffectRequested, domain.EventSideEffectFenceRejected}})
	if err != nil || len(rows) == 0 {
		return "", proved, err
	}
	matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
	if err != nil {
		return "", false, err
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
		if err != nil || defect != "" {
			return defect, false, err
		}
		proved = proved || passed
	}
	return "", proved, nil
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
	var defect string
	if !checkedBatch {
		defect, _, err = c.publicationDefect(d, next, time.Duration(ap.Params.BreakerClearSeconds)*time.Second, time.Time{}, req.Publish)
		if err != nil {
			return domain.DecisionLog{}, err
		}
	}
	facts.EscapedDefect = defect != ""
	disposition := policy(facts, ap, label, fleet)
	if disposition.HeldPredicate == breakerPredicate {
		disposition.HeldPredicate = defect
	}
	return domain.DecisionLog{PolicyVersion: label, Facts: facts, FleetExposure: fleet, Disposition: disposition}, nil
}
