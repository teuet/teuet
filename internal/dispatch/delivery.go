package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// VerifierBeforeMerge reports whether a verifier run gates the merge: for command checks
// (required probes, any mutation), and always for several repositories, whose bases it looks at
// (SPEC §4.11). The kernel and the scheduler both use this one predicate.
func VerifierBeforeMerge(d domain.Dossier) bool {
	return d.HasMerge() && (len(d.RepoTargets) > 1 || hasGatingCheck(d))
}

func hasGatingCheck(d domain.Dossier) bool {
	return d.Intent.HasRequiredCommandCheck() || d.Intent.HasMutationCheck()
}

// MutationAllowsMerge applies the pre-publication checks to the current delivery.
// A delivery that retained approval from an identical patch whose pre-merge checks already
// passed skips the pre-merge verifier and is tested once, on the merged result (SPEC §4.4).
func MutationAllowsMerge(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	recheck, pending, err := MergeVerification(ctx, tx, d)
	if err != nil || pending {
		return false, err
	}
	if !VerifierBeforeMerge(d) && !recheck {
		return true, nil
	}
	if !hasGatingCheck(d) {
		if recheck {
			results, err := LatestCommandResults(ctx, tx, d, nil)
			if err != nil || results[domain.ScopedCheckID].Result != domain.VerificationPass {
				return false, err
			}
		}
		return verifierSucceeded(ctx, tx, d)
	}
	results, err := LatestCommandResults(ctx, tx, d, nil)
	if err != nil {
		return false, err
	}
	if checksAllowMerge(d, results) {
		return true, nil
	}
	if len(results) > 0 {
		return false, nil
	}
	review, err := DeliveryReview(ctx, tx, d)
	if err != nil || review.RetainedFrom == "" {
		return false, err
	}
	prev := d
	prev.Delivery = &domain.Delivery{ArtifactSHA256: review.RetainedFrom, IntentRev: d.Intent.Rev}
	prevResults, err := LatestCommandResults(ctx, tx, prev, nil)
	if err != nil {
		return false, err
	}
	return checksAllowMerge(d, prevResults), nil
}

// verifierSucceeded reports whether a verifier run completed on the current delivery.
func verifierSucceeded(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	matches, err := DeliveryRuns(ctx, tx, d)
	if err != nil {
		return false, err
	}
	runs, err := tx.Runs(ctx, &d.ID)
	return slices.ContainsFunc(runs, func(run domain.Run) bool {
		return run.Role == domain.RunVerifier && run.Kind != domain.KindShadow && matches[run.ID] &&
			run.Outcome != nil && *run.Outcome == domain.RunSucceeded
	}), err
}

func checksAllowMerge(d domain.Dossier, results map[domain.ID]domain.ProbeResult) bool {
	if p := results[domain.ScopedCheckID]; p.ScopedTimeout != nil && p.Result == domain.VerificationInconclusive {
		return false
	}
	for _, check := range d.Intent.Acceptance {
		result := results[check.ID].Result
		if (check.Kind == domain.CheckMutation && result == "") ||
			(check.Kind.IsCommand() && check.Required && result != domain.VerificationPass) {
			return false
		}
	}
	return true
}

// DependencyRelease returns why an order is met or cannot hold. An empty reason means it waits.
func DependencyRelease(ctx context.Context, r store.Reader, dep domain.Dossier, atMerge bool) (string, error) {
	if atMerge && dep.State == domain.DossierCancelled {
		return "cancelled", nil
	}
	if atMerge && !dep.HasMerge() {
		return "has nothing to merge", nil
	}
	if dep.State == domain.DossierConfirmed {
		return "already confirmed", nil
	}
	if atMerge {
		landed, err := DeliveryLanded(ctx, r, dep)
		if landed {
			return "current delivery already merged", err
		}
		return "", err
	}
	released, err := startDependencyReleased(ctx, r, dep)
	if released {
		return "already released", err
	}
	return "", err
}

// A reopening leaves an earlier confirmation valid for start orders (SPEC §3.2).
func startDependencyReleased(ctx context.Context, r store.Reader, dep domain.Dossier) (bool, error) {
	reopened, err := r.Audit(ctx, store.AuditFilter{DossierID: &dep.ID, Kinds: []domain.EventKind{domain.EventDossierReopened}})
	if err != nil || len(reopened) > 0 {
		return len(reopened) > 0, err
	}
	if dep.State != domain.DossierDelivered || dep.Delivery == nil || dep.Delivery.IntentRev != dep.Intent.Rev ||
		!dep.HasMerge() || dep.Bundled() || !dep.Intent.HasRequiredCommandCheck() {
		return false, nil
	}
	if slices.ContainsFunc(dep.Intent.Acceptance, func(check domain.Check) bool {
		return check.Required && !check.Kind.IsCommand()
	}) {
		return false, nil
	}
	for _, target := range dep.RepoTargets {
		repo, err := r.Repository(ctx, target.RepoID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if repo.External() {
			return false, nil
		}
		ref, _ := ItemBranch(repo, dep)
		if entry, _ := repo.Target(ref); entry.PublishTo != "" {
			return false, nil
		}
	}
	ok, err := MutationAllowsMerge(ctx, r, dep)
	if err != nil || !ok {
		return false, err
	}
	review, err := DeliveryReview(ctx, r, dep)
	if err != nil || !review.Cleared || review.Failed {
		return false, err
	}
	return DeliveryPublished(ctx, r, dep, review)
}

// LatestCommandResults returns, for the dossier's current delivery, each command check's most
// recent probe result among the runs matched by keep (nil matches every run), keyed by check ID.
// Rows are read in commit order (store.Reader.Audit) so a later result for a check overwrites an
// earlier one from a different run: completeness is judged from a check's most recent applicable
// receipt, never from whether some one run as a whole completed (SPEC K7).
func LatestCommandResults(ctx context.Context, tx store.Reader, d domain.Dossier, keep func(domain.ID) bool) (map[domain.ID]domain.ProbeResult, error) {
	evidence, err := latestCommandEvidence(ctx, tx, d, keep)
	if err != nil {
		return nil, err
	}
	results := make(map[domain.ID]domain.ProbeResult, len(evidence))
	for id, check := range evidence {
		results[id] = check.ProbeResult
	}
	return results, nil
}

type commandEvidence struct {
	domain.ProbeResult
	changes []domain.FieldChange
}

func (p commandEvidence) replayBasis() map[domain.ID]domain.ReplayBasis {
	for _, change := range p.changes {
		if change.Field == domain.ReplayBasisField {
			var basis map[domain.ID]domain.ReplayBasis
			if json.Unmarshal(change.After, &basis) == nil {
				return basis
			}
		}
	}
	return nil
}

func latestCommandEvidence(ctx context.Context, tx store.Reader, d domain.Dossier, keep func(domain.ID) bool) (map[domain.ID]commandEvidence, error) {
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	byID := make(map[domain.ID]domain.ProbeResult)
	for _, p := range probes {
		if p.IntentRev != d.Intent.Rev || d.Delivery == nil || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 {
			continue
		}
		if keep != nil && !keep(p.RunID) {
			continue
		}
		byID[p.ID] = p
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
	if err != nil {
		return nil, err
	}
	results := make(map[domain.ID]commandEvidence)
	for _, row := range rows {
		if p, ok := byID[row.EntityID]; ok {
			results[p.CheckID] = commandEvidence{p, row.Detail.Changes}
		}
	}
	return results, nil
}

// MergeVerification reports whether this delivery was sent for replay checks
// and whether a successful replay check is still owed.
func MergeVerification(ctx context.Context, tx store.Reader, d domain.Dossier) (deferred, pending bool, err error) {
	deferred, pending, _, err = mergeVerification(ctx, tx, d)
	return deferred, pending, err
}

// mergeVerification also reports whether branch movement invalidated earlier check work.
func mergeVerification(ctx context.Context, tx store.Reader, d domain.Dossier) (deferred, pending, repeat bool, err error) {
	if len(d.RepoTargets) != 1 || d.Delivery == nil {
		return false, false, false, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID,
		Kinds:  []domain.EventKind{domain.EventRunLeased, domain.EventRunCompleted, domain.EventSideEffectFenceRejected, domain.EventHeldMergeChecked},
		Window: domain.TimeRange{From: d.Delivery.DeliveredAt}})
	if err != nil {
		return false, false, false, err
	}
	if !slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		switch row.Kind {
		case domain.EventSideEffectFenceRejected:
			return row.Detail.ReasonCode == merge.ReasonVerifyReplay || row.Detail.ReasonCode == merge.ReasonStaleBase
		case domain.EventHeldMergeChecked:
			return row.Detail.ReasonCode == merge.ReasonStaleBase
		case domain.EventRunCompleted:
			return auditString(row, domain.ReceiptErrorMessageField) == merge.ReasonStaleBase
		}
		return false
	}) {
		return false, false, false, nil
	}
	leased := make(map[domain.ID]domain.AuditRow)
	passed := false
	for _, row := range rows {
		switch row.Kind {
		case domain.EventRunLeased:
			if slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
				leased[row.EntityID] = row
			} else {
				delete(leased, row.EntityID)
			}
		case domain.EventSideEffectFenceRejected:
			if len(row.Detail.RelatedIDs) == 0 {
				continue
			}
			lease, ok := leased[row.Detail.RelatedIDs[0]]
			if !ok {
				continue
			}
			switch row.Detail.ReasonCode {
			case merge.ReasonVerifyReplay:
				deferred, pending, repeat = true, true, repeat || passed
			case merge.ReasonStaleBase:
				// The guarded ref update can lose its base after the stack passed.
				if slices.ContainsFunc(lease.Detail.Changes, func(change domain.FieldChange) bool {
					return change.Field == domain.HeldMergeBatchField
				}) {
					pending, repeat = deferred, true
				}
			}
		case domain.EventHeldMergeChecked:
			if _, ok := leased[row.EntityID]; ok && row.Detail.ReasonCode == merge.ReasonStaleBase {
				pending, repeat = deferred, true
			}
		case domain.EventRunCompleted:
			if _, ok := leased[row.EntityID]; !ok {
				continue
			}
			run, err := tx.Run(ctx, row.EntityID)
			if err != nil {
				return false, false, false, err
			}
			if run.Role != domain.RunVerifier || run.IntentRev != d.Intent.Rev || run.Outcome == nil {
				continue
			}
			if *run.Outcome == domain.RunSucceeded {
				passed, pending = true, false
			} else if auditString(row, domain.ReceiptErrorMessageField) == merge.ReasonStaleBase {
				deferred, pending, repeat = true, true, true
			}
		}
	}
	return deferred, pending, repeat, nil
}

func verifiedTree(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (tree string, replay bool, err error) {
	basis, replay, err := VerifiedBasis(ctx, tx, d, matches)
	return basis.Tree, replay, err
}

// VerifiedBasis returns the shared replay snapshot of the latest passing required commands.
func VerifiedBasis(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (basis domain.ReplayBasis, replay bool, err error) {
	if len(d.RepoTargets) != 1 {
		return basis, false, nil
	}
	evidence, err := latestCommandEvidence(ctx, tx, d, func(id domain.ID) bool { return matches[id] })
	if err != nil {
		return basis, false, err
	}
	repoID := d.RepoTargets[0].RepoID
	complete := true
	var required bool
	for _, check := range d.Intent.Acceptance {
		if !check.Required || !(check.Kind.IsCommand() || check.Kind == "") {
			continue
		}
		required = true
		p := evidence[check.ID]
		checked := p.replayBasis()[repoID]
		replay = replay || checked.Tree != ""
		if basis.Tree == "" {
			basis = checked
		}
		complete = complete && p.Result == domain.VerificationPass && checked.Tree != "" && checked == basis
	}
	if !required && evidence[domain.ScopedCheckID].Result == domain.VerificationPass {
		basis = evidence[domain.ScopedCheckID].replayBasis()[repoID]
		replay = basis.Tree != ""
	}
	if !complete {
		basis = domain.ReplayBasis{}
	}
	return basis, replay, nil
}

// RequiredCommandChecksPass reports whether every required command check (probe or mutation) in
// d.Intent.Acceptance has Pass as its latest result among the runs named by eligible, for the
// dossier's current delivery. Completeness comes from each check's most recent applicable
// receipt, not from whether some one matching verifier run completed without being retried (SPEC
// K7): a later retry that lands Inconclusive or Fail on a required check must not be masked by an
// earlier Pass on that same check from a different run.
func RequiredCommandChecksPass(ctx context.Context, tx store.Reader, d domain.Dossier, eligible map[domain.ID]bool, skipMutation bool) (bool, error) {
	var keep func(domain.ID) bool
	if eligible != nil {
		keep = func(id domain.ID) bool { return eligible[id] }
	}
	results, err := LatestCommandResults(ctx, tx, d, keep)
	if err != nil {
		return false, err
	}
	return requiredCommandChecksPass(d, results, skipMutation), nil
}

func requiredCommandChecksPass(d domain.Dossier, results map[domain.ID]domain.ProbeResult, skipMutation bool) bool {
	if p := results[domain.ScopedCheckID]; p.ScopedTimeout != nil && p.Result == domain.VerificationInconclusive {
		return false
	}
	for _, check := range d.Intent.Acceptance {
		if skipMutation && check.Kind == domain.CheckMutation {
			continue
		}
		if check.Required && check.Kind.IsCommand() && results[check.ID].Result != domain.VerificationPass {
			return false
		}
	}
	return true
}

// scopedProbeBase reuses the base measured by the pre-merge verifier, even after the target advances.
func scopedProbeBase(ctx context.Context, r store.Reader, d domain.Dossier) (string, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
	if err != nil {
		return "", err
	}
	for _, row := range slices.Backward(rows) {
		if !slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			continue
		}
		for _, change := range row.Detail.Changes {
			var base string
			if change.Field == domain.ScopedBaseField && json.Unmarshal(change.After, &base) == nil {
				return base, nil
			}
		}
	}
	return "", nil
}

// repeatsPostMergeCheck reports whether a post-merge verifier already failed a check on d's
// current delivery, so the next run is a repetition (SPEC §4.5). It covers the automatic
// retry and rerun_check alike; the first run after the merge is not a repetition.
func repeatsPostMergeCheck(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	if len(d.RepoTargets) != 1 || d.Delivery == nil {
		return false, nil
	}
	runs, err := PublishedVerifierRuns(ctx, tx, d)
	if err != nil || len(runs) == 0 {
		return false, err
	}
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(probes, func(p domain.ProbeResult) bool {
		return p.Result == domain.VerificationFail && runs[p.RunID] && p.IntentRev == d.Intent.Rev &&
			p.DeliverySHA256 == d.Delivery.ArtifactSHA256
	}), nil
}

// postMergeChecks keeps a failed final check out of other checks' retries.
func postMergeChecks(ctx context.Context, tx store.Reader, d domain.Dossier, checks []domain.Check) ([]domain.Check, error) {
	if !slices.ContainsFunc(checks, func(check domain.Check) bool { return check.Final }) {
		return checks, nil
	}
	runs, err := PublishedVerifierRuns(ctx, tx, d)
	if err != nil || len(runs) == 0 {
		return checks, err
	}
	results, err := latestCommandEvidence(ctx, tx, d, func(id domain.ID) bool { return runs[id] })
	if err != nil {
		return nil, err
	}
	asks, err := tx.Asks(ctx, &d.ID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(checks, func(check domain.Check) bool {
		p := results[check.ID]
		if !check.Final || p.Result != domain.VerificationFail {
			return false
		}
		key := domain.PostMergeRegressionKey(check.ID, d.Delivery.ArtifactSHA256, p.ID)
		return !slices.ContainsFunc(asks, func(ask domain.Ask) bool {
			return ask.RootCauseKey == key && ask.AnswerOption != nil && *ask.AnswerOption == domain.RerunCheckOption
		})
	}), nil
}

const verifierPublishedOID = "verifier_published_oid"

// PublishedMarker identifies the protected commits a verifier checked: the
// commit itself for one repository, else the sorted "repo=oid" list. It is
// empty until every target is published.
func PublishedMarker(d domain.Dossier, published map[domain.ID]string) string {
	var parts []string
	for _, t := range d.RepoTargets {
		oid := published[t.RepoID]
		if !domain.ValidOID(oid) {
			return ""
		}
		if len(d.RepoTargets) == 1 {
			return oid
		}
		parts = append(parts, string(t.RepoID)+"="+oid)
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// PublishedVerifierRuns identifies leases that checked the current protected
// commit for a delivery that also ran checks on the worker commit.
// A nil map means there is no separate published commit to verify yet.
func PublishedVerifierRuns(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]bool, error) {
	if !VerifierBeforeMerge(d) {
		return nil, nil
	}
	matches, err := DeliveryRuns(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	targets, err := PublishedTargets(ctx, tx, d, matches)
	if err != nil {
		return nil, err
	}
	oid := PublishedMarker(d, targets)
	if oid == "" {
		return nil, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunLeased, domain.EventHeldMergeChecked}})
	if err != nil {
		return nil, err
	}
	runs := make(map[domain.ID]bool)
	for _, row := range rows {
		if !matches[row.EntityID] {
			continue
		}
		for _, change := range row.Detail.Changes {
			var recorded string
			if (change.Field == verifierPublishedOID || change.Field == domain.BatchPublishedCommitField) && json.Unmarshal(change.After, &recorded) == nil && recorded == oid {
				runs[row.EntityID] = true
			}
		}
	}
	return runs, nil
}

// SmallDeliveryMaxChangedLines bounds "small" diffs for the complexity-S reviewer skip below
// (SPEC §4.4). A fixed Appendix-A-style policy constant, not a tunable.
const SmallDeliveryMaxChangedLines = 200

// Reason codes explaining why a complexity-S delivery skipped or required review.
const (
	ReasonSmallDeliverySkipsReviewer      = "small_delivery_skips_reviewer"
	ReasonSmallDeliveryNoFailOnBase       = "small_delivery_no_fail_on_base"
	ReasonSmallDeliveryOverLineLimit      = "small_delivery_over_line_limit"
	ReasonSmallDeliveryFailOnBaseUnproven = "small_delivery_fail_on_base_unproven"
)

// smallDeliveryReview decides whether a complexity-S single-repository delivery skips review,
// is waiting on its fail_on_base check before deciding, or requires review (with a reason code).
func smallDeliveryReview(ctx context.Context, tx store.Reader, d domain.Dossier, history []domain.AuditRow, runs []domain.Run, matches map[domain.ID]bool) (small, pending bool, reason string, err error) {
	if d.ComplexityTier == nil || *d.ComplexityTier != domain.ComplexityS || d.Bundled() || len(d.RepoTargets) != 1 {
		return false, false, "", nil
	}
	if slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool { return check.Kind == domain.CheckReview && check.Required }) {
		return false, false, "", nil
	}
	if !d.Intent.HasRequiredFailOnBaseCheck() {
		return false, false, ReasonSmallDeliveryNoFailOnBase, nil
	}
	raw := deliveryChangeFromHistory(history, d.Delivery.ArtifactSHA256, FileStatsField)
	if raw == nil {
		return false, false, ReasonSmallDeliveryOverLineLimit, nil
	}
	var stats []domain.FileStat
	if err := json.Unmarshal(raw, &stats); err != nil {
		return false, false, "", err
	}
	changed := 0
	for _, s := range stats {
		changed += s.Added + s.Deleted
	}
	if len(stats) == 0 || changed > SmallDeliveryMaxChangedLines {
		return false, false, ReasonSmallDeliveryOverLineLimit, nil
	}
	published, err := PublishedVerifierRuns(ctx, tx, d)
	if err != nil {
		return false, false, "", err
	}
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return false, false, "", err
	}
	fob := make(map[domain.ID]bool)
	for _, check := range d.Intent.Acceptance {
		if check.Required && check.Kind.IsCommand() && check.FailOnBase {
			fob[check.ID] = true
		}
	}
	passedRun := make(map[domain.ID]bool)
	var fobProbes []domain.ProbeResult
	for _, p := range probes {
		if p.IntentRev != d.Intent.Rev || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 || published[p.RunID] || !fob[p.CheckID] {
			continue
		}
		fobProbes = append(fobProbes, p)
		if p.Result == domain.VerificationPass {
			passedRun[p.RunID] = true
		}
	}
	// Once a pre-merge verifier run ends without proving a required fail_on_base check,
	// or records a non-pass result on one, fallback review is required and only an
	// approval of this delivery clears it (a later passing retry must not).
	for _, r := range runs {
		if r.Role == domain.RunVerifier && r.IntentRev == d.Intent.Rev &&
			r.Kind != domain.KindShadow && r.EndedAt != nil && matches[r.ID] && !published[r.ID] &&
			!passedRun[r.ID] {
			return false, false, ReasonSmallDeliveryFailOnBaseUnproven, nil
		}
	}
	for _, p := range fobProbes {
		if p.Result != domain.VerificationPass && !passedRun[p.RunID] {
			return false, false, ReasonSmallDeliveryFailOnBaseUnproven, nil
		}
	}
	if len(passedRun) > 0 {
		return true, false, ReasonSmallDeliverySkipsReviewer, nil
	}
	return false, true, "", nil
}

// DeliveryProgress derives fleet acceptance prerequisites from the current delivery
// and the completed runs and protected publications that belong to it.
func DeliveryProgress(ctx context.Context, tx store.Reader, d domain.Dossier) (reviewed, published bool, err error) {
	review, err := DeliveryReview(ctx, tx, d)
	if err != nil {
		return false, false, err
	}
	published, err = DeliveryPublished(ctx, tx, d, review)
	return review.Cleared, published, err
}

// DeliveryPublished uses the leases already read for the delivery under review.
func DeliveryPublished(ctx context.Context, tx store.Reader, d domain.Dossier, review DeliveryReviewStatus) (bool, error) {
	if d.Delivery != nil && d.Delivery.IntentRev != d.Intent.Rev {
		return false, nil
	}
	if d.Operation() != "" {
		return OperationDone(ctx, tx, d)
	}
	if !d.HasMerge() {
		return true, nil
	}
	lost := make(map[domain.ID]bool)
	for _, run := range review.Runs {
		if run.Role != domain.RunMerge || run.IntentRev != d.Intent.Rev || run.Kind == domain.KindShadow ||
			!review.Matches[run.ID] || run.Outcome == nil {
			continue
		}
		switch *run.Outcome {
		case domain.RunSucceeded:
			results, err := PublishedTargets(ctx, tx, d, review.Matches)
			return len(results) == len(d.RepoTargets), err
		case domain.RunOutcomeUnknown, domain.RunLeaseLost:
			lost[run.ID] = true
		}
	}
	if len(lost) == 0 {
		return false, nil
	}
	return ownerSettledPublication(ctx, tx, d, review.Matches, lost)
}

// An owner's recorded commit substitutes for the lost merge receipt. Automatic read-back
// still lets a successor record a successful run for the operation it found committed.
func ownerSettledPublication(ctx context.Context, tx store.Reader, d domain.Dossier, matches, lost map[domain.ID]bool) (bool, error) {
	effects, err := PublishedSideEffects(ctx, tx, d, matches)
	if err != nil || len(publishedTargets(ctx, tx, d, effects)) != len(d.RepoTargets) {
		return false, err
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventSideEffectCommitted}})
	if err != nil {
		return false, err
	}
	byHuman := make(map[domain.ID]bool)
	for _, row := range rows {
		byHuman[row.EntityID] = row.Actor.Kind == domain.PrincipalHuman
	}
	for _, se := range effects {
		if lost[se.RunID] && byHuman[domain.ID(se.OpID)] {
			return true, nil
		}
	}
	return false, nil
}

// OperationDone reports whether the operation of the current goal is known to have happened.
func OperationDone(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	se, err := tx.SideEffect(ctx, d.OperationID())
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return se.State == domain.SideEffectCommitted, err
}

// PublishesRepository reports whether se publishes repo for the current goal of d.
func PublishesRepository(d domain.Dossier, repo domain.Repository, se domain.SideEffect) bool {
	_, external := repo.ExternalTarget(se.Target)
	return se.DossierID == d.ID && se.Action == domain.ActionMerge && se.IntentRev == d.Intent.Rev &&
		(external || strings.HasPrefix(se.Target, merge.RepositoryTarget(repo.ID, "")))
}

// Landed returns the publication that landed for each repository of an item over several, for the
// current goal. It is final: later deliveries repeat its entry (SPEC §4.9). An item with one
// repository has none, because its next delivery is a new publication.
func Landed(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]domain.SideEffect, error) {
	if len(d.RepoTargets) <= 1 {
		return nil, nil
	}
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return nil, err
	}
	effects = slices.DeleteFunc(slices.Clone(effects), func(se domain.SideEffect) bool { return se.State != domain.SideEffectCommitted })
	if len(effects) == 0 {
		return nil, nil
	}
	out := make(map[domain.ID]domain.SideEffect)
	for _, target := range d.RepoTargets {
		repo, err := tx.Repository(ctx, target.RepoID)
		if err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(effects, func(se domain.SideEffect) bool { return PublishesRepository(d, repo, se) }); i >= 0 {
			out[repo.ID] = effects[i]
		}
	}
	return out, nil
}

// PublicationTarget identifies a protected ref, or the external target of its branch,
// within a delivery. Rework on the same intent gets a new operation only when a previous
// delivery landed or its external change was closed. A repository that landed for an item over
// several keeps its operation.
func PublicationTarget(ctx context.Context, tx store.Reader, d domain.Dossier, repo domain.Repository, ref string) (string, error) {
	landed, err := Landed(ctx, tx, d)
	if err != nil {
		return "", err
	}
	if se, ok := landed[repo.ID]; ok {
		return se.Target, nil
	}
	if entry, _ := repo.Target(ref); entry.External() != "" { // the fence refuses an unlisted branch
		return externalTarget(ctx, tx, d, entry)
	}
	if len(d.RepoTargets) > 1 {
		ref = merge.RepositoryTarget(repo.ID, ref)
	}
	base := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, ref)
	prior, err := tx.SideEffect(ctx, base)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if d.Delivery == nil || prior.State != domain.SideEffectCommitted {
		return ref, nil
	}
	matches, err := DeliveryRuns(ctx, tx, d)
	if err != nil {
		return "", err
	}
	if !matches[prior.RunID] {
		return ref + "@" + string(d.Delivery.ArtifactSHA256), nil
	}
	return ref, nil
}

// externalTarget keeps the operation of an external change until the change ends (SPEC §12.4).
func externalTarget(ctx context.Context, tx store.Reader, d domain.Dossier, entry domain.PublicationTarget) (string, error) {
	target := entry.External()
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return "", err
	}
	matches, err := DeliveryRuns(ctx, tx, d)
	if err != nil || d.Delivery == nil {
		return target, err
	}
	next := target
	for _, se := range effects {
		if se.Action != domain.ActionMerge || se.IntentRev != d.Intent.Rev || !entry.PublishesTo(se.Target) {
			continue
		}
		if !merge.ExternalClosed(se) && (se.State != domain.SideEffectCommitted || matches[se.RunID]) {
			return se.Target, nil
		}
		next = target + "@" + string(d.Delivery.ArtifactSHA256)
	}
	return next, nil
}

// ProtectedRef derives the node lease and target proxy's common publication ref:
// the branch the item names or is bound to, else "refs/heads/main". The kernel never runs Git
// (K2); it only reads tips the observer already recorded. When the repository has
// been scanned and has no "main" branch, it fails clearly instead of guessing a
// target and letting the pipeline run to a confusing merge-time ask.
func ProtectedRef(repo domain.Repository, d domain.Dossier) (string, error) {
	ref, selected := ItemBranch(repo, d)
	if !selected && repo.Lacks(ref) {
		return "", fmt.Errorf("repository %s has no %q branch and dossier %s has no bound merge target; run `teuet repo bind`",
			repo.ID, ref, d.ID)
	}
	return ref, nil
}

// ItemBranch is the branch an item lands on in repo: the one its target names, else its ref
// binding, else main. selected is false for that default. An external place has no branch.
func ItemBranch(repo domain.Repository, d domain.Dossier) (ref string, selected bool) {
	if repo.External() {
		return "", false
	}
	for _, target := range d.RepoTargets {
		if target.RepoID == repo.ID && target.Branch != "" {
			return target.Branch, true
		}
	}
	for _, binding := range repo.Bindings {
		if binding.DossierID == d.ID && !binding.Suspended() && binding.Ref != "" && !domain.IsFleetBranch(binding.Ref) {
			return binding.Ref, true
		}
	}
	return "refs/heads/main", false
}

// ReplayBranch reports whether the target lands on a Git branch.
func ReplayBranch(repo domain.Repository, ref string) bool {
	entry, _ := repo.Target(ref)
	return strings.HasPrefix(ref, "refs/heads/") && entry.External() == ""
}

// SideEffectPublishToField is the EventSideEffectRequested change key that records the
// granted publication target ("git=<URL>#<branch>") with the merge operation.
const SideEffectPublishToField = "publish_to"

// RecordedPublishTo returns the publication target recorded with se's grant, or "" if
// the operation landed locally or had no recorded shared target.
func RecordedPublishTo(ctx context.Context, r store.Reader, se domain.SideEffect) (string, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{
		DossierID: &se.DossierID,
		Kinds:     []domain.EventKind{domain.EventSideEffectRequested},
	})
	if err != nil {
		return "", err
	}
	var publishTo string
	for _, row := range rows {
		if row.EntityID != domain.ID(se.OpID) || !slices.Contains(row.Detail.RelatedIDs, se.RunID) {
			continue
		}
		for _, change := range row.Detail.Changes {
			var v string
			if change.Field == SideEffectPublishToField && json.Unmarshal(change.After, &v) == nil {
				publishTo = v
			}
		}
	}
	return publishTo, nil
}

// PublishedSideEffects maps every published repository to its committed merge side effect
// for this delivery.
func PublishedSideEffects(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (map[domain.ID]domain.SideEffect, error) {
	if len(d.RepoTargets) > 1 {
		return Landed(ctx, tx, d)
	}
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return nil, err
	}
	committed := make(map[domain.Hash]domain.SideEffect)
	var fallback *domain.SideEffect
	for i := range effects {
		se := effects[i]
		if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted &&
			se.IntentRev == d.Intent.Rev && matches[se.RunID] && se.ResultRef != "" {
			committed[se.OpID] = se
			fallback = &effects[i]
		}
	}
	if len(committed) == 0 {
		return nil, nil
	}
	out := make(map[domain.ID]domain.SideEffect)
	for _, target := range d.RepoTargets {
		repo, err := tx.Repository(ctx, target.RepoID)
		if err != nil {
			return nil, err
		}
		protected, err := ProtectedRef(repo, d)
		if err != nil {
			return nil, err
		}
		ref, err := PublicationTarget(ctx, tx, d, repo, protected)
		if err != nil {
			return nil, err
		}
		if se, ok := committed[domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, ref)]; ok {
			out[repo.ID] = se
		} else if fallback != nil {
			out[repo.ID] = *fallback
		}
	}
	return out, nil
}

// DeliveryLanded reports whether every target carries the delivery on d's intent revision.
func DeliveryLanded(ctx context.Context, r store.Reader, d domain.Dossier) (bool, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || len(d.RepoTargets) == 0 {
		return false, nil
	}
	runs, err := DeliveryRuns(ctx, r, d)
	if err != nil {
		return false, err
	}
	published, err := PublishedTargets(ctx, r, d, runs)
	return len(published) == len(d.RepoTargets), err
}

// PublishedTargets maps every published repository to its protected commit for this delivery,
// and an external place to the delivery itself: the node compared what the place holds with it.
func PublishedTargets(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (map[domain.ID]string, error) {
	effects, err := PublishedSideEffects(ctx, tx, d, matches)
	if err != nil || len(effects) == 0 {
		return nil, err
	}
	return publishedTargets(ctx, tx, d, effects), nil
}

func publishedTargets(ctx context.Context, tx store.Reader, d domain.Dossier, effects map[domain.ID]domain.SideEffect) map[domain.ID]string {
	out := make(map[domain.ID]string, len(effects))
	for id, se := range effects {
		landed := se.ResultRef
		if len(d.RepoTargets) == 1 {
			if repo, err := tx.Repository(ctx, id); err == nil && repo.External() && landed != "" && d.Delivery != nil {
				landed = string(d.Delivery.ArtifactSHA256)
			}
		}
		if domain.ValidOID(landed) {
			out[id] = landed
		}
	}
	return out
}

// PublishedTreeField records the commit and tree named by a publication grant.
const PublishedTreeField = "published_tree"

// SamePublishedTree reports whether a single repository publication can use pre-merge checks.
// An item with several repositories checks the published workspace as a whole.
func SamePublishedTree(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (bool, error) {
	if len(d.RepoTargets) != 1 || d.Delivery == nil {
		return false, nil
	}
	repoID := d.RepoTargets[0].RepoID
	tree, replay, err := verifiedTree(ctx, tx, d, matches)
	if err != nil {
		return false, err
	}
	if replay {
		if tree == "" {
			return false, nil
		}
		effects, err := PublishedSideEffects(ctx, tx, d, matches)
		if err != nil {
			return false, err
		}
		se, ok := effects[repoID]
		if !ok {
			return false, nil
		}
		rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventSideEffectRequested}})
		if err != nil {
			return false, err
		}
		return tree == publishedTree(rows, se), nil
	}
	if d.Intent.HasMutationCheck() {
		return false, nil
	}
	published, err := PublishedTargets(ctx, tx, d, matches)
	if err != nil {
		return false, err
	}
	oid := published[repoID]
	if oid == "" {
		return false, nil
	}
	want := d.Delivery.ArtifactSHA256
	_, digest := cas.CommitEnvelope(oid)
	if digest == want {
		return true, nil
	}
	// PublishedTargets represents an external place by its already-compared delivery digest.
	if oid == string(want) {
		repo, err := tx.Repository(ctx, repoID)
		return repo.External(), err
	}
	return false, nil
}

func publishedTree(rows []domain.AuditRow, se domain.SideEffect) string {
	for _, row := range slices.Backward(rows) {
		if row.EntityID != domain.ID(se.OpID) || !slices.Contains(row.Detail.RelatedIDs, se.RunID) {
			continue
		}
		var tree string
		var proof domain.CheckReplay
		for _, change := range row.Detail.Changes {
			var published [2]string
			if change.Field == PublishedTreeField && json.Unmarshal(change.After, &published) == nil && published[0] == se.ResultRef {
				tree = published[1]
			}
			if change.Field == domain.CheckReplayField {
				_ = json.Unmarshal(change.After, &proof)
			}
		}
		if tree != "" {
			return cmp.Or(proof.Checked.Tree, tree)
		}
	}
	return ""
}

// deliveryChange returns the raw field recorded on the run_completed row that produced
// the dossier's current delivery, or nil when absent.
func deliveryChange(ctx context.Context, tx store.Reader, d domain.Dossier, field string) (json.RawMessage, error) {
	if d.Delivery == nil {
		return nil, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return nil, err
	}
	return deliveryChangeFromHistory(rows, d.Delivery.ArtifactSHA256, field), nil
}

func deliveryChangeFromHistory(rows []domain.AuditRow, artifact domain.Hash, field string) json.RawMessage {
	for _, ev := range slices.Backward(rows) {
		if ev.Kind != domain.EventRunCompleted || !slices.Contains(ev.Detail.ArtifactHashes, artifact) {
			continue
		}
		for _, change := range ev.Detail.Changes {
			if change.Field == field {
				return change.After
			}
		}
		return nil
	}
	return nil
}

// RepoDeliveriesField names the change that records the manifest of a delivery over several
// repositories: on run_completed, or on the delivery itself when it was changed outside.
const RepoDeliveriesField = "repo_deliveries"

// RepositoryDeliveries returns the manifest of the current delivery, in publication order. The
// delivery of one repository has none.
func RepositoryDeliveries(ctx context.Context, tx store.Reader, d domain.Dossier) ([]domain.RepositoryDelivery, error) {
	if d.Delivery == nil {
		return nil, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted, domain.EventDossierStateChanged}})
	return manifestFromHistory(rows, d.Delivery.ArtifactSHA256), err
}

func manifestFromHistory(rows []domain.AuditRow, artifact domain.Hash) (repos []domain.RepositoryDelivery) {
	for _, row := range rows {
		if !slices.Contains(row.Detail.ArtifactHashes, artifact) {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field == RepoDeliveriesField && json.Unmarshal(change.After, &repos) == nil {
				return repos // the artifact is the hash of its manifest, so every record is the same
			}
		}
	}
	return nil
}

// RepoPatchIdentitiesField names the run_completed change that records per-repository patch identities.
const RepoPatchIdentitiesField = "repo_patch_identities"

// DeliveredRepoPatchIdentities returns the per-repository patch identities recorded for the current delivery.
func DeliveredRepoPatchIdentities(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]domain.Hash, error) {
	raw, err := deliveryChange(ctx, tx, d, RepoPatchIdentitiesField)
	if raw == nil || err != nil {
		return nil, err
	}
	var patches map[domain.ID]domain.Hash
	return patches, json.Unmarshal(raw, &patches)
}

// ChangedPathsField names the run_completed change that records the paths a delivery changed.
const ChangedPathsField = domain.ChangedPathsField

// FileStatsField names the run_completed change that records per-file numstat for a delivery.
const FileStatsField = "file_stats"

// DeliveredPaths returns the paths the current delivery changed, or nil when unknown. The
// scheduler uses this to narrow a queued merge run's path claim to what it actually changed;
// the dossier wait projection reuses it so a reported path conflict matches (SPEC §4.9).
func DeliveredPaths(ctx context.Context, tx store.Reader, d domain.Dossier) ([]string, error) {
	raw, err := deliveryChange(ctx, tx, d, ChangedPathsField)
	if raw == nil || err != nil {
		return nil, err
	}
	var paths []string
	return paths, json.Unmarshal(raw, &paths)
}

// EntryFiles returns the files that the commit of entry changed, relative to its repository, or nil
// when no run recorded them. A round that kept the commit names no files of it, an earlier one does.
func EntryFiles(ctx context.Context, tx store.Reader, d domain.Dossier, entry domain.RepositoryDelivery) ([]string, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return nil, err
	}
	dirs, err := repoDirs(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	for _, row := range slices.Backward(rows) {
		hashes := row.Detail.ArtifactHashes
		if len(hashes) == 0 || !slices.Contains(hashes, entry.CommitSHA256) &&
			!slices.Contains(manifestFromHistory([]domain.AuditRow{row}, hashes[0]), entry) {
			continue
		}
		var paths []string
		var stats []domain.FileStat
		for _, change := range row.Detail.Changes {
			switch change.Field {
			case ChangedPathsField:
				err = json.Unmarshal(change.After, &paths)
			case FileStatsField:
				err = json.Unmarshal(change.After, &stats)
			}
			if err != nil {
				return nil, err
			}
		}
		if len(stats) > 0 { // the changed paths can also name files that were left uncommitted
			paths = nil
			for _, stat := range stats {
				paths = append(paths, stat.Path)
			}
		}
		var files []string
		for _, p := range paths {
			if dirs == nil {
				files = append(files, p)
			} else if file, ok := strings.CutPrefix(p, dirs[entry.RepoID]+"/"); ok {
				files = append(files, file)
			}
		}
		if len(files) > 0 {
			return files, nil
		}
	}
	return nil, nil
}

// DeliveryRuns identifies work bound to the current delivery by a lease or
// a merge hold recorded before leasing. Old lease rows without an artifact hash
// use their position after the delivery event.
func DeliveryRuns(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]bool, error) {
	return deliveryRuns(ctx, tx, d, false)
}

// PinnedDeliveryRuns requires the event binding the run to name the artifact.
func PinnedDeliveryRuns(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]bool, error) {
	return deliveryRuns(ctx, tx, d, true)
}

func deliveryRuns(ctx context.Context, tx store.Reader, d domain.Dossier, pinned bool) (map[domain.ID]bool, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged, domain.EventRunLeased, domain.EventSideEffectRequested, domain.EventSideEffectFenceRejected},
	})
	if err != nil {
		return nil, err
	}
	if d.Delivery == nil {
		return map[domain.ID]bool{}, nil
	}
	return deliveryRunMatches(rows, d.Delivery.ArtifactSHA256, pinned), nil
}

func deliveryRunMatches(rows []domain.AuditRow, artifact domain.Hash, pinned bool) map[domain.ID]bool {
	matches := make(map[domain.ID]bool)
	seenDelivery := false
	for _, ev := range rows {
		if DeliveryEvent(ev) {
			clear(matches)
			seenDelivery = ev.Detail.ArtifactHashes[0] == artifact
			if seenDelivery && ev.Detail.ReasonCode == ExternalCommitCode {
				matches[ev.Detail.RelatedIDs[0]] = true // its change carries this content already
			}
		}
		if ev.Kind == domain.EventRunLeased && seenDelivery &&
			(slices.Contains(ev.Detail.ArtifactHashes, artifact) || (!pinned && len(ev.Detail.ArtifactHashes) == 0)) {
			matches[ev.EntityID] = true
		}
		if (ev.Kind == domain.EventSideEffectRequested || ev.Kind == domain.EventSideEffectFenceRejected) &&
			seenDelivery && len(ev.Detail.RelatedIDs) == 1 &&
			slices.Contains(ev.Detail.ArtifactHashes, artifact) {
			matches[ev.Detail.RelatedIDs[0]] = true
		}
	}
	return matches
}

// ExternalCommitCode marks a delivery whose content was changed on the external system (SPEC
// §12.4). Its event relates the merge run that published the change, then the operation.
const ExternalCommitCode = "external_commit"

// DeliveryEvent reports whether row made its one artifact the delivery of the item.
func DeliveryEvent(row domain.AuditRow) bool {
	return row.Kind == domain.EventDossierStateChanged && len(row.Detail.ArtifactHashes) == 1 &&
		slices.Contains([]string{"run_receipt", "observed_commit", ExternalCommitCode}, row.Detail.ReasonCode)
}

const UnreadMessageCode = "unread_message"
const MessageReadCode = "message_read"

// DeliveryTakenBackForMessage reports whether the current worker is continuing a delivery
// held for unread words. Read the transition from the ledger so a replacement lease can use it.
func DeliveryTakenBackForMessage(ctx context.Context, r store.Reader, d domain.Dossier, run domain.Run) (bool, error) {
	if run.Kind != domain.KindItem || run.Role != domain.RunWorker || d.State != domain.DossierRunning ||
		d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return false, nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil {
		return false, err
	}
	for _, row := range slices.Backward(rows) {
		if slices.ContainsFunc(row.Detail.Changes, func(change domain.FieldChange) bool { return change.Field == "state" }) {
			return row.Detail.ReasonCode == UnreadMessageCode, nil
		}
	}
	return false, nil
}

// ChecksRepeatedCode marks the return of an item to its delivery so that the checks that failed
// on it run again without a worker (SPEC §4.5).
const ChecksRepeatedCode = "checks_repeated"

// ChecksRepeatedEvent reports whether row opened the failed checks of delivery again.
func ChecksRepeatedEvent(row domain.AuditRow, delivery domain.Hash) bool {
	return row.Kind == domain.EventDossierStateChanged && row.Detail.ReasonCode == ChecksRepeatedCode &&
		slices.Contains(row.Detail.ArtifactHashes, delivery)
}

// checksToRepeat omits checks that already passed on the delivery. For a prior replay,
// the node compares the recorded basis with the checkout before skipping the check.
// The scoped check and a small item's fail_on_base check stay in the brief (SPEC §4.4).
func checksToRepeat(ctx context.Context, r store.Reader, d domain.Dossier, checks []domain.Check, replay bool) ([]domain.Check, map[domain.ID]map[domain.ID]domain.ReplayBasis, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil {
		return nil, nil, err
	}
	if !slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return ChecksRepeatedEvent(row, d.Delivery.ArtifactSHA256) ||
			row.Detail.ReasonCode == MessageReadCode && slices.Contains(row.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256)
	}) {
		return checks, nil, nil
	}
	results, err := latestCommandEvidence(ctx, r, d, nil)
	if err != nil {
		return nil, nil, err
	}
	small := d.ComplexityTier != nil && *d.ComplexityTier == domain.ComplexityS
	previous := make(map[domain.ID]map[domain.ID]domain.ReplayBasis)
	checks = slices.DeleteFunc(slices.Clone(checks), func(check domain.Check) bool {
		p := results[check.ID]
		if p.Result != domain.VerificationPass || check.ID == domain.ScopedCheckID || small && check.FailOnBase {
			return false
		}
		if replay {
			if basis := p.replayBasis(); len(basis) != 0 {
				previous[check.ID] = basis
			}
			return false
		}
		return true
	})
	return checks, previous, nil
}

// DeliveredOutside reports whether the last delivery in rows was changed on the external system.
func DeliveredOutside(rows []domain.AuditRow) bool {
	for _, row := range slices.Backward(rows) {
		if DeliveryEvent(row) {
			return row.Detail.ReasonCode == ExternalCommitCode
		}
	}
	return false
}
