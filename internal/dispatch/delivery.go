package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// WorkerScopedCheckLine is resolved by the node after it prepares the worker's checkout.
const WorkerScopedCheckLine = "- [required] " + string(domain.ScopedCheckID) + " (probe): added when this checkout has affected Go packages\n"

// NeedsVerifier reports whether a delivery that merges owes a verifier run: for command checks
// (required probes, any mutation), and always for several repositories, whose bases it looks at
// (SPEC §4.11). The kernel and the scheduler both use this one predicate.
func NeedsVerifier(d domain.Dossier) bool {
	return d.HasMerge() && (len(d.RepoTargets) > 1 || hasGatingCheck(d))
}

func hasGatingCheck(d domain.Dossier) bool {
	return d.Intent.HasRequiredCommandCheck() || d.Intent.HasMutationCheck()
}

// Git checks belong to the merge lease until the delivery lands. If the
// receipt was lost, the verifier needs the exact commits that landed.
func verifierChecks(ctx context.Context, tx store.Reader, d domain.Dossier) ([]domain.Check, map[domain.ID]domain.SideEffect, error) {
	checks := d.Intent.Acceptance
	if !d.HasMerge() || !slices.ContainsFunc(checks, beforeLanding) {
		return checks, nil, nil
	}
	if outside, err := hasExternalTarget(ctx, tx, d); outside || err != nil {
		return checks, nil, err
	}
	landings, err := BranchLandings(ctx, tx, d)
	if err != nil || len(landings) > 0 {
		return checks, landings, err
	}
	return slices.DeleteFunc(slices.Clone(checks), beforeLanding), nil, nil
}

func beforeLanding(c domain.Check) bool { return c.BeforeLanding }

// DeliveryChecksPass reports whether the current delivery passed all it owes a verifier.
func DeliveryChecksPass(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	if !NeedsVerifier(d) {
		return true, nil
	}
	checks, _, err := verifierChecks(ctx, tx, d)
	if err != nil {
		return false, err
	}
	d.Intent.Acceptance = checks
	results, err := LatestCommandResults(ctx, tx, d, nil)
	if err != nil || !commandChecksPass(d, results, true) {
		return false, err
	}
	if hasGatingCheck(d) {
		return true, nil
	}
	return verifierSucceeded(ctx, tx, d)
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

// DependencyRelease returns why an order is met or cannot hold. An empty reason means it waits.
// Work goes on from what landed; a reopening leaves an earlier confirmation valid for start
// orders (SPEC §3.2).
func DependencyRelease(ctx context.Context, r store.Reader, dep domain.Dossier, atMerge bool) (string, error) {
	switch {
	case atMerge && dep.State == domain.DossierCancelled:
		return "cancelled", nil
	case atMerge && !dep.HasMerge():
		return "has nothing to merge", nil
	case dep.State == domain.DossierConfirmed:
		return "already confirmed", nil
	case dep.State == domain.DossierCancelled:
		return "", nil
	}
	if landed, err := DeliveryLanded(ctx, r, dep); err != nil || landed {
		return "current delivery already merged", err
	}
	if atMerge {
		return "", nil
	}
	reopened, err := r.Audit(ctx, store.AuditFilter{DossierID: &dep.ID, Kinds: []domain.EventKind{domain.EventDossierReopened}})
	if err != nil || len(reopened) == 0 {
		return "", err
	}
	return "confirmed before it was reopened", nil
}

// LatestCommandResults returns, for the dossier's current delivery, each command check's most
// recent probe result among the runs matched by keep (nil matches every run), keyed by check ID.
// Rows are read in commit order (store.Reader.Audit) so a later result for a check overwrites an
// earlier one from a different run: completeness is judged from a check's most recent applicable
// receipt, never from whether some one run as a whole completed (SPEC K7).
func LatestCommandResults(ctx context.Context, tx store.Reader, d domain.Dossier, keep func(domain.ID) bool) (map[domain.ID]domain.ProbeResult, error) {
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
	results := make(map[domain.ID]domain.ProbeResult)
	for _, row := range rows {
		if p, ok := byID[row.EntityID]; ok {
			results[p.CheckID] = p
		}
	}
	return results, nil
}

// RequiredCommandChecksPass judges each check by its latest receipt among eligible runs.
func RequiredCommandChecksPass(ctx context.Context, tx store.Reader, d domain.Dossier, eligible map[domain.ID]bool) (bool, error) {
	var keep func(domain.ID) bool
	if eligible != nil {
		keep = func(id domain.ID) bool { return eligible[id] }
	}
	results, err := LatestCommandResults(ctx, tx, d, keep)
	if err != nil {
		return false, err
	}
	return commandChecksPass(d, results, false), nil
}

// PublishedChecksPass uses the checks sent to verifiers of publisher outcomes.
func PublishedChecksPass(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	eligible, err := PublishedVerifierRuns(ctx, tx, d)
	if err != nil {
		return false, err
	}
	d.Intent.Acceptance = publishedChecks(d.Intent.Acceptance)
	return RequiredCommandChecksPass(ctx, tx, d, eligible)
}

func publishedChecks(checks []domain.Check) []domain.Check {
	var published []domain.Check
	for _, check := range checks {
		if check.Kind != domain.CheckMutation {
			check.FailOnBase = false
			published = append(published, check)
		}
	}
	return published
}

func commandChecksPass(d domain.Dossier, results map[domain.ID]domain.ProbeResult, beforeMerge bool) bool {
	if results[domain.ScopedCheckID].Result == domain.VerificationInconclusive {
		return false
	}
	for _, check := range d.Intent.Acceptance {
		result := results[check.ID].Result
		if check.Required && check.Kind.IsCommand() && result != domain.VerificationPass ||
			beforeMerge && check.Kind == domain.CheckMutation && result == "" {
			return false
		}
	}
	return true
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

// PublisherVerificationTargets returns the recorded targets for a landed publisher delivery.
func PublisherVerificationTargets(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (map[domain.ID]string, error) {
	if !d.Intent.HasRequiredCommandCheck() {
		return nil, nil
	}
	effects, err := PublishedSideEffects(ctx, tx, d, matches)
	if err != nil {
		return nil, err
	}
	for _, effect := range effects {
		if merge.IsExternal(effect) {
			targets := publishedTargets(ctx, tx, d, effects)
			if PublishedMarker(d, targets) != "" {
				return targets, nil
			}
		}
	}
	return nil, nil
}

// PublishedVerifierRuns identifies leases that checked the current publisher result.
func PublishedVerifierRuns(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]bool, error) {
	if !NeedsVerifier(d) {
		return nil, nil
	}
	matches, err := DeliveryRuns(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	targets, err := PublisherVerificationTargets(ctx, tx, d, matches)
	if err != nil {
		return nil, err
	}
	oid := PublishedMarker(d, targets)
	if oid == "" {
		return nil, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunLeased}})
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
			if change.Field == verifierPublishedOID && json.Unmarshal(change.After, &recorded) == nil && recorded == oid {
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
	// A non-pass result or a completed run without proof requires fallback review.
	// Only an approval of this delivery clears it, even after a passing retry.
	passedRun := make(map[domain.ID]bool)
	for _, p := range probes {
		if p.IntentRev != d.Intent.Rev || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 || published[p.RunID] || !fob[p.CheckID] {
			continue
		}
		if p.Result != domain.VerificationPass {
			return false, false, ReasonSmallDeliveryFailOnBaseUnproven, nil
		}
		passedRun[p.RunID] = true
	}
	for _, r := range runs {
		if r.Role == domain.RunVerifier && r.IntentRev == d.Intent.Rev &&
			r.Kind != domain.KindShadow && r.EndedAt != nil && matches[r.ID] && !published[r.ID] &&
			!passedRun[r.ID] {
			return false, false, ReasonSmallDeliveryFailOnBaseUnproven, nil
		}
	}
	if len(passedRun) > 0 {
		return true, false, ReasonSmallDeliverySkipsReviewer, nil
	}
	return false, true, "", nil
}

type DeliveryStatus struct {
	DeliveryReviewStatus
	Published        bool
	PublisherTargets map[domain.ID]string
	ChecksPassed     bool
	ChecksFailed     bool // the latest result of a check says no to this delivery
	ChecksOwed       bool
}

// ReviewOwed reports whether a review should be queued. One after a failed check would judge what
// the repetition or the rework is about to settle.
func (p DeliveryStatus) ReviewOwed() bool { return !p.Cleared && !p.SmallPending && !p.ChecksFailed }

// DeliveryProgress derives what the current delivery owes from its ledger evidence.
func DeliveryProgress(ctx context.Context, tx store.Reader, d domain.Dossier) (DeliveryStatus, error) {
	var p DeliveryStatus
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return p, nil
	}
	review, err := DeliveryReview(ctx, tx, d)
	if err != nil {
		return p, err
	}
	p.DeliveryReviewStatus = review
	if p.Published, err = DeliveryPublished(ctx, tx, d, review); err != nil {
		return p, err
	}
	results, err := LatestCommandResults(ctx, tx, d, nil)
	if err != nil {
		return p, err
	}
	p.ChecksFailed = results[domain.ScopedCheckID].Result == domain.VerificationFail ||
		slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
			return check.Required && results[check.ID].Result == domain.VerificationFail
		})
	if p.ChecksPassed, err = DeliveryChecksPass(ctx, tx, d); err != nil {
		return p, err
	}
	p.ChecksOwed = !p.ChecksPassed
	if !d.HasMerge() {
		p.ChecksPassed, err = RequiredCommandChecksPass(ctx, tx, d, p.Matches)
		p.ChecksOwed = !p.ChecksPassed && p.Published
		return p, err
	}
	if !p.Published {
		return p, nil
	}
	if p.PublisherTargets, err = PublisherVerificationTargets(ctx, tx, d, p.Matches); err != nil {
		return p, err
	}
	if len(p.PublisherTargets) > 0 && !d.Bundled() {
		passed, err := PublishedChecksPass(ctx, tx, d)
		p.ChecksOwed = !passed
		return p, err
	}
	return p, nil
}

// Reasons why a delivery may not land yet.
const (
	LandingReviewHold = "delivery_review_not_cleared"
	LandingChecksHold = "delivery_checks_not_cleared"
)

// LandingHold returns why the current delivery may not land yet, or "". An ordinary delivery waits
// for no check and no review, only for a result that already says no to it. One that cannot be
// undone or is published outside needs both first. The commit of a stopped worker needs its checks,
// and so does one without a recorded base: once it landed, they would compare it with itself
// (SPEC §4.9).
func LandingHold(ctx context.Context, tx store.Reader, d domain.Dossier, p DeliveryStatus) (string, error) {
	switch {
	case p.Failed:
		return LandingReviewHold, nil
	case p.ChecksFailed:
		return LandingChecksHold, nil
	case p.Cleared && p.ChecksPassed:
		return "", nil
	}
	first, err := verifiedBeforeLanding(ctx, tx, d)
	if err != nil {
		return "", err
	}
	if first && !p.Cleared {
		return LandingReviewHold, nil
	}
	if !first {
		trial, err := OnTrial(ctx, tx, d)
		if err != nil {
			return "", err
		}
		if trial == nil {
			if pinned, err := basesRecorded(ctx, tx, d); err != nil || pinned || !NeedsVerifier(d) {
				return "", err
			}
		}
	}
	if !p.ChecksPassed {
		return LandingChecksHold, nil
	}
	return "", nil
}

// verifiedBeforeLanding reports whether d must pass its checks and review before it is published,
// because it cannot be undone or a target is outside.
func verifiedBeforeLanding(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	final, _, err := irreversible(ctx, tx, d)
	if err != nil || final {
		return final, err
	}
	return hasExternalTarget(ctx, tx, d)
}

func hasExternalTarget(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	for _, target := range d.RepoTargets {
		repo, err := tx.Repository(ctx, target.RepoID)
		if errors.Is(err, store.ErrNotFound) {
			continue // no publication can name it
		}
		if err != nil {
			return false, err
		}
		ref, _ := ItemBranch(repo, d)
		if entry, _ := repo.Target(ref); repo.External() || entry.External() != "" {
			return true, nil
		}
	}
	return false, nil
}

// CanVerify reports whether a queued verifier can run, including explicit reruns.
func CanVerify(d domain.Dossier) bool { return !d.HasMerge() || NeedsVerifier(d) }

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
	return se.DossierID == d.ID && se.Action == domain.ActionMerge && se.IntentRev == d.Intent.Rev && mayPublish(d, repo, se)
}

func publishes(repo domain.Repository, se domain.SideEffect) bool {
	_, external := repo.ExternalTarget(se.Target)
	return external || strings.HasPrefix(se.Target, merge.RepositoryTarget(repo.ID, ""))
}

// mayPublish also takes, for an item with one repository, a publication that names none.
func mayPublish(d domain.Dossier, repo domain.Repository, se domain.SideEffect) bool {
	return publishes(repo, se) || len(d.RepoTargets) == 1 && !strings.Contains(se.Target, ":refs/")
}

// Landed returns the publication that carries the current entry of each repository of a delivery. A
// later delivery that repeats an entry keeps its publication, one that changes it lands again
// (SPEC §4.9). For an item with one repository that holds only between deliveries with files;
// without them its next delivery is a new publication.
func Landed(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]domain.SideEffect, error) {
	if len(d.RepoTargets) == 0 || d.Delivery == nil {
		return nil, nil
	}
	effects, err := tx.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return nil, err
	}
	effects = slices.DeleteFunc(slices.Clone(effects), func(se domain.SideEffect) bool { return se.State != domain.SideEffectCommitted })
	if len(effects) == 0 {
		return nil, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{
		domain.EventDossierStateChanged, domain.EventRunCompleted, domain.EventRunLeased}})
	if err != nil {
		return nil, err
	}
	current := manifestEntries(d, rows, d.Delivery.ArtifactSHA256)
	out := make(map[domain.ID]domain.SideEffect)
	for _, target := range d.RepoTargets {
		repo, err := tx.Repository(ctx, target.RepoID)
		if err != nil {
			return nil, err
		}
		for _, se := range effects {
			if !PublishesRepository(d, repo, se) {
				continue
			}
			art := PublishedDelivery(se.RunID, rows)
			// The next delivery of one repository is a new publication, unless only its files differ.
			if len(d.RepoTargets) == 1 && FilesFromHistory(rows, art).SHA256 == "" && FilesFromHistory(rows, d.Delivery.ArtifactSHA256).SHA256 == "" {
				continue
			}
			if art == d.Delivery.ArtifactSHA256 || current[repo.ID] != "" && manifestEntries(d, rows, art)[repo.ID] == current[repo.ID] {
				out[repo.ID] = se
			}
		}
	}
	return out, nil
}

// PublishedDelivery returns what the merge run published: the delivery it was leased for, or the
// content its external change was given since.
func PublishedDelivery(runID domain.ID, rows []domain.AuditRow) domain.Hash {
	for _, row := range slices.Backward(rows) {
		if DeliveryEvent(row) && row.Detail.ReasonCode == ExternalCommitCode && row.Detail.RelatedIDs[0] == runID {
			return row.Detail.ArtifactHashes[0]
		}
	}
	return leasedDelivery(runID, rows)
}

// manifestEntries maps each repository of a delivery to its commit artifact. The delivery of one
// repository without a manifest is that artifact.
func manifestEntries(d domain.Dossier, rows []domain.AuditRow, artifact domain.Hash) map[domain.ID]domain.Hash {
	if len(d.RepoTargets) == 1 && FilesFromHistory(rows, artifact).SHA256 == "" {
		return map[domain.ID]domain.Hash{d.RepoTargets[0].RepoID: artifact}
	}
	entries := make(map[domain.ID]domain.Hash)
	for _, repo := range manifestFromHistory(rows, artifact) {
		entries[repo.RepoID] = repo.CommitSHA256
	}
	return entries
}

// PublicationTarget identifies a target ref, or the external target of its branch,
// within a delivery. Rework on the same intent gets a new operation only when a previous
// delivery landed or its external change was closed. A repository whose entry landed for an item
// over several keeps its operation.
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

// externalTarget keeps the target of an open external change across goal revisions (SPEC §12.4).
func externalTarget(ctx context.Context, tx store.Reader, d domain.Dossier, entry domain.PublicationTarget) (string, error) {
	target := entry.External()
	effects, err := tx.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return "", err
	}
	for _, se := range effects {
		if merge.ExternalOpen(se) && entry.PublishesTo(se.Target) {
			return se.Target, nil
		}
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
	if landed, err := Landed(ctx, tx, d); len(d.RepoTargets) > 1 || len(landed) > 0 || err != nil {
		return landed, err
	}
	effects, err := tx.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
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
		} else if fallback != nil && mayPublish(d, repo, *fallback) {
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

// BranchLandings returns the landing of the current delivery on each working branch, or nil
// unless every target of d is a Git branch that has it.
func BranchLandings(ctx context.Context, r store.Reader, d domain.Dossier) (map[domain.ID]domain.SideEffect, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || !d.HasMerge() || d.Bundled() {
		return nil, nil
	}
	runs, err := DeliveryRuns(ctx, r, d)
	if err != nil {
		return nil, err
	}
	effects, err := PublishedSideEffects(ctx, r, d, runs)
	if err != nil {
		return nil, err
	}
	for _, target := range d.RepoTargets {
		if se := effects[target.RepoID]; merge.IsExternal(se) || !domain.ValidOID(se.ResultRef) {
			return nil, nil
		}
	}
	return effects, nil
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
		return deliveryField(ev, field)
	}
	return nil
}

func deliveryField(row domain.AuditRow, field string) json.RawMessage {
	for _, change := range row.Detail.Changes {
		if change.Field == field {
			return change.After
		}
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

// DeliveryFilesField names the change that records the files that go with the commits of a
// delivery, next to the manifest under RepoDeliveriesField.
const DeliveryFilesField = "delivery_files"

// Files is what DeliveryFilesField records: the bundle and the paths in it.
type Files struct {
	SHA256 domain.Hash `json:"sha256"`
	Paths  []string    `json:"paths"`
}

// DeliveredFiles returns the files of the current delivery of an item with a repository.
func DeliveredFiles(ctx context.Context, tx store.Reader, d domain.Dossier) (Files, error) {
	if d.Delivery == nil || d.Bundled() {
		return Files{}, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted, domain.EventDossierStateChanged}})
	return FilesFromHistory(rows, d.Delivery.ArtifactSHA256), err
}

// FilesFromHistory returns the files of the delivery artifact. A record that names it also for
// another reason, as the run of a later delivery of the same commit does, is passed over.
func FilesFromHistory(rows []domain.AuditRow, artifact domain.Hash) Files {
	for _, row := range rows {
		if !slices.Contains(row.Detail.ArtifactHashes, artifact) {
			continue
		}
		var files Files
		var repos []domain.RepositoryDelivery
		_ = json.Unmarshal(deliveryField(row, DeliveryFilesField), &files)
		_ = json.Unmarshal(deliveryField(row, RepoDeliveriesField), &repos)
		if files.SHA256 != "" && domain.SHA256Hex(plugin.DeliveryManifest(repos, files.SHA256)) == artifact {
			return files
		}
	}
	return Files{}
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

// DeliveryBasesField names the run_completed change that records the commit each repository of a
// delivery was written on. A landing moves the target, so nothing read later can replace it.
const DeliveryBasesField = "delivery_bases"

// DeliveryBases returns the recorded base commits of the current delivery.
func DeliveryBases(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]string, error) {
	raw, err := deliveryChange(ctx, tx, d, DeliveryBasesField)
	return decodeBases(raw), err
}

// basesRecorded reports whether every repository of the current delivery has a recorded base.
func basesRecorded(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	bases, err := DeliveryBases(ctx, tx, d)
	return !slices.ContainsFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return bases[t.RepoID] == "" }), err
}

func decodeBases(raw json.RawMessage) map[domain.ID]string {
	var bases map[domain.ID]string
	_ = json.Unmarshal(raw, &bases)
	maps.DeleteFunc(bases, func(_ domain.ID, oid string) bool { return !domain.ValidOID(oid) })
	return bases
}

// firstDeliveryBase follows the first delivery to its own receipt, even if a
// later run delivered the same artifact. An unrecorded base stays unknown.
func firstDeliveryBase(rows []domain.AuditRow, repo domain.ID) string {
	first := slices.IndexFunc(rows, DeliveryEvent)
	if first < 0 {
		return ""
	}
	detail := rows[first].Detail
	if detail.ReasonCode != "run_receipt" || len(detail.RelatedIDs) != 1 {
		return ""
	}
	for _, row := range slices.Backward(rows[:first]) {
		if row.Kind == domain.EventRunCompleted && row.EntityID == detail.RelatedIDs[0] &&
			slices.Contains(row.Detail.ArtifactHashes, detail.ArtifactHashes[0]) {
			return decodeBases(deliveryField(row, DeliveryBasesField))[repo]
		}
	}
	return ""
}

// verifyBases returns the commits a verifier compares the current delivery with: the bases of the
// first delivery that landed in this round, else its own. What an earlier delivery of the item
// broke is therefore never excused as a failure of the base.
func verifyBases(ctx context.Context, tx store.Reader, d domain.Dossier, rows []domain.AuditRow) (map[domain.ID]string, error) {
	var bases map[domain.ID]string
	if d.Delivery != nil {
		bases = decodeBases(deliveryChangeFromHistory(rows, d.Delivery.ArtifactSHA256, DeliveryBasesField))
	}
	effects, err := tx.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return nil, err
	}
	round, _ := latestRoundFinding(rows)
	for _, target := range d.RepoTargets {
		repo, err := tx.Repository(ctx, target.RepoID)
		if err != nil {
			continue
		}
		var first domain.SideEffect
		for _, se := range effects {
			earlier := first.OpID == "" || se.UpdatedAt.Before(first.UpdatedAt)
			if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted && se.IntentRev >= round.rev && earlier &&
				mayPublish(d, repo, se) {
				first = se
			}
		}
		if first.OpID == "" {
			continue
		}
		raw := deliveryChangeFromHistory(rows, leasedDelivery(first.RunID, rows), DeliveryBasesField)
		if oid := decodeBases(raw)[repo.ID]; oid != "" {
			if bases == nil {
				bases = make(map[domain.ID]string)
			}
			bases[repo.ID] = oid
		}
	}
	return bases, nil
}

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
	return deliveryRunMatches(standingRows(rows), d.Delivery.ArtifactSHA256, pinned), nil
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
	if row.Kind != domain.EventDossierStateChanged || len(row.Detail.ArtifactHashes) != 1 {
		return false
	}
	if row.Detail.ReasonCode == DeliveryRestatedCode {
		return slices.ContainsFunc(row.Detail.Changes, func(change domain.FieldChange) bool { return change.Field == "delivery" })
	}
	return slices.Contains([]string{"run_receipt", "observed_commit", ExternalCommitCode}, row.Detail.ReasonCode)
}

const UnreadMessageCode = "unread_message"

// DeliveryWithdrawnCode marks the end of a delivery that its writer took off the branch. Its event
// names the landed delivery the item stands on again, if there is one.
const DeliveryWithdrawnCode = "delivery_withdrawn"

// DeliveryWithdrawn reports whether row withdrew the delivery of the item.
func DeliveryWithdrawn(row domain.AuditRow) bool {
	return row.Kind == domain.EventDossierStateChanged && row.Detail.ReasonCode == DeliveryWithdrawnCode
}

// WasWithdrawn reports whether the writer withdrew artifact.
func WasWithdrawn(rows []domain.AuditRow, artifact domain.Hash) bool {
	return slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		var before domain.Delivery
		return DeliveryWithdrawn(row) && slices.ContainsFunc(row.Detail.Changes, func(change domain.FieldChange) bool {
			return change.Field == "delivery" && json.Unmarshal(change.Before, &before) == nil && before.ArtifactSHA256 == artifact
		})
	})
}

// withdrawnSince reports whether a delivery was withdrawn after run took its lease.
func withdrawnSince(rows []domain.AuditRow, run domain.ID) bool {
	for _, row := range slices.Backward(rows) {
		if DeliveryWithdrawn(row) {
			return true
		}
		if row.Kind == domain.EventRunLeased && row.EntityID == run {
			return false
		}
	}
	return false
}

// standingRows leaves out what happened from a withdrawn delivery to its withdrawal, so that the
// landed delivery before it keeps its runs, reviews and landing.
func standingRows(rows []domain.AuditRow) []domain.AuditRow {
	if !slices.ContainsFunc(rows, DeliveryWithdrawn) {
		return rows
	}
	var out []domain.AuditRow
	for _, row := range rows {
		if !DeliveryWithdrawn(row) {
			out = append(out, row)
			continue
		}
		cut := len(out)
		for i, prior := range slices.Backward(out) {
			if !DeliveryEvent(prior) {
				continue
			}
			if len(row.Detail.ArtifactHashes) == 1 && prior.Detail.ArtifactHashes[0] == row.Detail.ArtifactHashes[0] {
				break
			}
			cut = i
			if len(row.Detail.ArtifactHashes) == 0 {
				break
			}
		}
		out = out[:cut]
	}
	return out
}

// WithdrawalBase returns the delivery to restore, if any, and whether withdrawal is allowed.
func WithdrawalBase(ctx context.Context, tx store.Reader, d domain.Dossier) (*domain.Delivery, bool, error) {
	landed, err := LandedRepos(ctx, tx, d)
	if err != nil || len(landed) > 0 && len(landed) == len(d.RepoTargets) {
		return nil, false, err
	}
	rows, err := deliveryReviewHistory(ctx, tx, d.ID)
	if err != nil {
		return nil, false, err
	}
	end := 0
	for i, row := range slices.Backward(rows) {
		if !DeliveryEvent(row) {
			continue
		}
		if end > 0 {
			earlier := d
			earlier.Delivery = &domain.Delivery{ArtifactSHA256: row.Detail.ArtifactHashes[0], IntentRev: d.Intent.Rev, DeliveredAt: row.At}
			matches := deliveryRunMatches(rows[:end], earlier.Delivery.ArtifactSHA256, false)
			published, err := PublishedTargets(ctx, tx, earlier, matches)
			if err != nil {
				return nil, false, err
			}
			if len(published) > 0 && len(published) == len(d.RepoTargets) {
				// Only entries carried over from this landing can stay on their targets.
				current := manifestEntries(d, rows, d.Delivery.ArtifactSHA256)
				previous := manifestEntries(d, rows, earlier.Delivery.ArtifactSHA256)
				for _, id := range landed {
					if current[id] == "" || current[id] != previous[id] {
						return nil, false, nil
					}
				}
				return earlier.Delivery, true, nil
			}
		}
		end = i
	}
	return nil, len(landed) == 0, nil
}

// DeliveryRestatedCode marks a worker's unchanged answer about an earlier delivery.
const DeliveryRestatedCode = "delivery_restated"

// ChecksRepeatedCode marks the return of an item to its delivery so that the checks that failed
// on it run again without a worker (SPEC §4.5).
const ChecksRepeatedCode = "checks_repeated"

// ChecksRepeatedEvent reports whether row opened the failed checks of delivery again.
func ChecksRepeatedEvent(row domain.AuditRow, delivery domain.Hash) bool {
	return row.Kind == domain.EventDossierStateChanged && row.Detail.ReasonCode == ChecksRepeatedCode &&
		slices.Contains(row.Detail.ArtifactHashes, delivery)
}

// ChecksReplayedFrom returns the prior delivery when the new delivery repeats its patch on a newer base.
func ChecksReplayedFrom(row domain.AuditRow) domain.Hash {
	if DeliveryEvent(row) && row.Detail.ReasonCode == "run_receipt" && len(row.Detail.RelatedIDs) == 1 {
		for _, change := range row.Detail.Changes {
			var previous domain.Hash
			if change.Field == ChecksRepeatedCode && json.Unmarshal(change.After, &previous) == nil && domain.ValidDigest(previous) {
				return previous
			}
		}
	}
	return ""
}

// RedScopedBase reads the base commit of an inconclusive check caused solely by a red base.
func RedScopedBase(ctx context.Context, r store.Reader, p domain.ProbeResult) (string, error) {
	if p.Result != domain.VerificationInconclusive || p.CheckID != domain.ScopedCheckID || p.ScopedTimeout != nil {
		return "", nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{EntityID: &p.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.Detail.ReasonCode != domain.ScopedBaseRed {
			continue
		}
		for _, change := range row.Detail.Changes {
			var oid string
			if change.Field == domain.ScopedBaseField && json.Unmarshal(change.After, &oid) == nil && domain.ValidOID(oid) {
				return oid, nil
			}
		}
	}
	return "", nil
}

// ScopedRetryTip reads the branch commit attached to a queued scoped verifier.
func ScopedRetryTip(ctx context.Context, r store.Reader, run domain.Run) (string, error) {
	brief, _, _, err := queuedBrief(ctx, r, run)
	if !domain.ValidOID(brief) {
		brief = ""
	}
	return brief, err
}

func DeliveredOutside(rows []domain.AuditRow) bool {
	for _, row := range slices.Backward(rows) {
		if DeliveryEvent(row) {
			return row.Detail.ReasonCode == ExternalCommitCode
		}
	}
	return false
}

// ReopenedIntentRevision returns the intent revision opened by a dossier.reopened audit row.
func ReopenedIntentRevision(row domain.AuditRow) domain.Revision {
	if row.Kind == domain.EventDossierReopened {
		for _, ch := range row.Detail.Changes {
			if ch.Field == "intent" {
				var after domain.Intent
				if json.Unmarshal(ch.After, &after) == nil {
					return after.Rev
				}
			}
		}
	}
	return 0
}

// CanCloseAsRight reports whether d may be closed as already right on its current revision,
// returning the reopening event when allowed or the refusal reason when not (SPEC §3.2).
// Both the kernel and the coordinator brief use this one rule.
func CanCloseAsRight(ctx context.Context, r store.Reader, objects cas.Store, d domain.Dossier) (domain.AuditRow, string, error) {
	if domain.TerminalState(d.State) {
		return domain.AuditRow{}, "terminal item cannot be closed as right", nil
	}
	reopenRows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierReopened}})
	if err != nil {
		return domain.AuditRow{}, "", err
	}
	var reopenRow domain.AuditRow
	found := false
	for i := len(reopenRows) - 1; i >= 0; i-- {
		if rev := ReopenedIntentRevision(reopenRows[i]); rev != 0 && rev == d.Intent.Rev {
			reopenRow, found = reopenRows[i], true
			break
		}
	}
	if !found {
		return domain.AuditRow{}, "only a reopened item can be closed as right", nil
	}
	if d.State != domain.DossierRunning && d.State != domain.DossierDelivered {
		return domain.AuditRow{}, "only a running or delivered item can be closed as right", nil
	}
	if d.Delivery == nil || d.Delivery.IntentRev < d.Intent.Rev {
		return reopenRow, "", nil
	}
	same, err := deliveryMatchesPriorConfirmed(ctx, r, objects, d, reopenRow)
	if err != nil {
		return domain.AuditRow{}, "", err
	}
	if !same {
		return domain.AuditRow{}, "item already has a new delivery on this revision", nil
	}
	return reopenRow, "", nil
}

// deliveryMatchesPriorConfirmed reports whether d's current delivery adds nothing to the delivery
// that was confirmed before reopenRow, comparing delivered content (artifact digest, landed commit,
// recorded patch identity, or stored patch diff) rather than timestamps or run IDs.
func deliveryMatchesPriorConfirmed(ctx context.Context, r store.Reader, objects cas.Store, d domain.Dossier, reopenRow domain.AuditRow) (bool, error) {
	stateRows, err := r.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID,
		Kinds:     []domain.EventKind{domain.EventDossierReopened, domain.EventDossierStateChanged},
	})
	if err != nil {
		return false, err
	}
	prior := priorConfirmedDelivery(stateRows, reopenRow.EventID)
	if prior == nil || prior.ArtifactSHA256 == "" {
		return false, nil
	}
	if d.Delivery.ArtifactSHA256 == prior.ArtifactSHA256 {
		return true, nil
	}
	if len(d.RepoTargets) == 0 {
		return false, nil
	}
	history, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted, domain.EventDossierStateChanged}})
	if err != nil || FilesFromHistory(history, prior.ArtifactSHA256).SHA256 != FilesFromHistory(history, d.Delivery.ArtifactSHA256).SHA256 {
		return false, err
	}
	completedRows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted}})
	if err != nil {
		return false, err
	}
	effects, err := r.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return false, err
	}
	landed := priorLandedCommitDigests(d, effects)
	if len(d.RepoTargets) == 1 {
		if digest := landed[d.RepoTargets[0].RepoID]; digest != "" && d.Delivery.ArtifactSHA256 == digest {
			return true, nil
		}
		return singleDeliveryPatchMatches(ctx, r, objects, d.ID, completedRows, prior.ArtifactSHA256, d.Delivery.ArtifactSHA256)
	}
	if priorPatch, curPatch := patchIdentityForArtifact(completedRows, prior.ArtifactSHA256), patchIdentityForArtifact(completedRows, d.Delivery.ArtifactSHA256); priorPatch != "" && curPatch != "" && curPatch == priorPatch {
		return true, nil
	}
	allRows := append(slices.Clone(stateRows), completedRows...)
	priorRepos := manifestFromHistory(allRows, prior.ArtifactSHA256)
	curRepos := manifestFromHistory(allRows, d.Delivery.ArtifactSHA256)
	if len(priorRepos) == 0 || len(curRepos) != len(priorRepos) {
		return false, nil
	}
	priorByRepo := make(map[domain.ID]domain.Hash, len(priorRepos))
	for _, entry := range priorRepos {
		priorByRepo[entry.RepoID] = entry.CommitSHA256
	}
	priorPatches := repoPatchIdentitiesForArtifact(completedRows, prior.ArtifactSHA256)
	curPatches := repoPatchIdentitiesForArtifact(completedRows, d.Delivery.ArtifactSHA256)
	for _, cur := range curRepos {
		priorCommit, ok := priorByRepo[cur.RepoID]
		if !ok {
			return false, nil
		}
		if cur.CommitSHA256 == priorCommit {
			continue
		}
		if digest := landed[cur.RepoID]; digest != "" && cur.CommitSHA256 == digest {
			continue
		}
		if p, c := priorPatches[cur.RepoID], curPatches[cur.RepoID]; p != "" && c != "" && p == c {
			continue
		}
		return false, nil
	}
	return true, nil
}

func priorConfirmedDelivery(rows []domain.AuditRow, reopenEventID domain.ID) *domain.Delivery {
	reopenIdx := slices.IndexFunc(rows, func(row domain.AuditRow) bool { return row.EventID == reopenEventID })
	if reopenIdx < 0 {
		return nil
	}
	// The first delivery change after reopening carries the exact prior delivery in Before.
	for _, row := range rows[reopenIdx+1:] {
		if row.Kind != domain.EventDossierStateChanged {
			continue
		}
		for _, ch := range row.Detail.Changes {
			if ch.Field != "delivery" {
				continue
			}
			var before *domain.Delivery
			if json.Unmarshal(ch.Before, &before) == nil {
				return before
			}
			return nil
		}
	}
	// Fallback when a delivery was updated outside save: latest delivery recorded before reopening.
	for _, row := range slices.Backward(rows[:reopenIdx]) {
		if row.Kind != domain.EventDossierStateChanged {
			continue
		}
		for _, ch := range row.Detail.Changes {
			if ch.Field == "delivery" {
				var after *domain.Delivery
				if json.Unmarshal(ch.After, &after) == nil {
					return after
				}
			}
		}
		if DeliveryEvent(row) {
			return &domain.Delivery{ArtifactSHA256: row.Detail.ArtifactHashes[0]}
		}
	}
	return nil
}

func priorLandedCommitDigests(d domain.Dossier, effects []domain.SideEffect) map[domain.ID]domain.Hash {
	type latest struct {
		rev    domain.Revision
		digest domain.Hash
	}
	byRepo := make(map[domain.ID]latest, len(d.RepoTargets))
	for _, se := range effects {
		if se.DossierID != d.ID || se.Action != domain.ActionMerge || se.State != domain.SideEffectCommitted ||
			se.IntentRev >= d.Intent.Rev || !domain.ValidOID(se.ResultRef) {
			continue
		}
		repoID := sideEffectRepoID(d, se.Target)
		if repoID == "" {
			continue
		}
		if prev, ok := byRepo[repoID]; ok && se.IntentRev < prev.rev {
			continue
		}
		_, digest := cas.CommitEnvelope(se.ResultRef)
		byRepo[repoID] = latest{rev: se.IntentRev, digest: digest}
	}
	out := make(map[domain.ID]domain.Hash, len(byRepo))
	for repoID, entry := range byRepo {
		out[repoID] = entry.digest
	}
	return out
}

func sideEffectRepoID(d domain.Dossier, target string) domain.ID {
	if len(d.RepoTargets) == 1 {
		return d.RepoTargets[0].RepoID
	}
	if prefix, _, ok := strings.Cut(target, ":"); ok {
		for _, rt := range d.RepoTargets {
			if string(rt.RepoID) == prefix {
				return rt.RepoID
			}
		}
	}
	return ""
}

func patchIdentityForArtifact(rows []domain.AuditRow, artifact domain.Hash) domain.Hash {
	for _, ev := range slices.Backward(rows) {
		if ev.Kind != domain.EventRunCompleted || !slices.Contains(ev.Detail.ArtifactHashes, artifact) {
			continue
		}
		for _, ch := range ev.Detail.Changes {
			var patch domain.Hash
			if ch.Field == PatchIdentityField && json.Unmarshal(ch.After, &patch) == nil && domain.ValidDigest(patch) {
				return patch
			}
		}
	}
	return ""
}

const maxUninspectedPatchBytes = 256 << 10

func singleDeliveryPatchMatches(ctx context.Context, r store.Reader, objects cas.Store, dossierID domain.ID, completedRows []domain.AuditRow, priorArtifact, curArtifact domain.Hash) (bool, error) {
	priorPatch := patchIdentityForArtifact(completedRows, priorArtifact)
	curPatch := patchIdentityForArtifact(completedRows, curArtifact)
	if priorPatch != "" && curPatch != "" {
		return curPatch == priorPatch, nil
	}
	links, err := r.ArtifactLinks(ctx, dossierID)
	if err != nil {
		return false, err
	}
	var priorRaw, curRaw domain.Hash
	if priorPatch == "" {
		if priorPatch, priorRaw, err = patchIdentityFromStoredDiff(ctx, r, objects, completedRows, links, priorArtifact); err != nil {
			return false, err
		}
	}
	if curPatch == "" {
		if curPatch, curRaw, err = patchIdentityFromStoredDiff(ctx, r, objects, completedRows, links, curArtifact); err != nil {
			return false, err
		}
	}
	if priorPatch != "" && curPatch != "" {
		return curPatch == priorPatch, nil
	}
	return objects == nil && priorRaw != "" && curRaw != "" && curRaw == priorRaw, nil
}

func patchIdentityFromStoredDiff(ctx context.Context, r store.Reader, objects cas.Store, completedRows []domain.AuditRow, links []domain.ArtifactLink, artifact domain.Hash) (patchID domain.Hash, rawPatchHash domain.Hash, err error) {
	var runID domain.ID
	for _, ev := range slices.Backward(completedRows) {
		if ev.Kind == domain.EventRunCompleted && slices.Contains(ev.Detail.ArtifactHashes, artifact) {
			runID = ev.EntityID
			break
		}
	}
	if runID == "" {
		return "", "", nil
	}
	for _, link := range slices.Backward(links) {
		if link.RunID == nil || *link.RunID != runID {
			continue
		}
		art, err := r.Artifact(ctx, link.ArtifactSHA256)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		if art.Type != domain.ArtifactPatch {
			continue
		}
		if art.SecretScan != domain.ScanClean {
			return "", "", nil
		}
		if objects == nil {
			if art.Size < maxUninspectedPatchBytes {
				return "", art.SHA256, nil
			}
			return "", "", nil
		}
		content, err := objects.Get(ctx, art.SHA256)
		if errors.Is(err, cas.ErrNotFound) {
			return "", "", nil
		}
		if err != nil {
			return "", "", err
		}
		header, _ := cas.Envelope(domain.ArtifactPatch, art.SchemaVer, nil)
		body, ok := bytes.CutPrefix(content, header)
		if !ok || domain.SHA256Hex(content) != art.SHA256 {
			return "", "", nil
		}
		return merge.PatchIdentityFromDiff(string(body)), art.SHA256, nil
	}
	return "", "", nil
}

func repoPatchIdentitiesForArtifact(rows []domain.AuditRow, artifact domain.Hash) map[domain.ID]domain.Hash {
	for _, ev := range slices.Backward(rows) {
		if ev.Kind != domain.EventRunCompleted || !slices.Contains(ev.Detail.ArtifactHashes, artifact) {
			continue
		}
		for _, ch := range ev.Detail.Changes {
			if ch.Field == RepoPatchIdentitiesField {
				var patches map[domain.ID]domain.Hash
				if json.Unmarshal(ch.After, &patches) == nil && len(patches) > 0 {
					return patches
				}
			}
		}
	}
	return nil
}
