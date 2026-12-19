package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// VerifierBeforeMerge reports whether command checks (required probes, any
// mutation) gate the merge, for any number of repositories. The kernel and the
// scheduler both use this one predicate.
func VerifierBeforeMerge(d domain.Dossier) bool {
	return len(d.RepoTargets) > 0 && (d.Intent.HasRequiredCommandCheck() || d.Intent.HasMutationCheck())
}

// MutationAllowsMerge applies the pre-publication checks to the current delivery.
func MutationAllowsMerge(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	if !VerifierBeforeMerge(d) {
		return true, nil
	}
	results, err := latestCommandResults(ctx, tx, d, nil)
	if err != nil {
		return false, err
	}
	for _, check := range d.Intent.Acceptance {
		result := results[check.ID]
		if (check.Kind == domain.CheckMutation && result == "") ||
			(check.Kind.IsCommand() && check.Required && result != domain.VerificationPass) {
			return false, nil
		}
	}
	return true, nil
}

// latestCommandResults returns, for the dossier's current delivery, each command check's most
// recent probe result among the runs named by eligible (nil eligible matches every run), keyed
// by check ID. Rows are read in commit order (store.Reader.Audit) so a later result for a check
// overwrites an earlier one from a different run: completeness is judged from a check's most
// recent applicable receipt, never from whether some one run as a whole completed (SPEC K7).
func latestCommandResults(ctx context.Context, tx store.Reader, d domain.Dossier, eligible map[domain.ID]bool) (map[domain.ID]domain.VerificationResult, error) {
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	byID := make(map[domain.ID]domain.ProbeResult)
	for _, p := range probes {
		if p.IntentRev != d.Intent.Rev || d.Delivery == nil || p.DeliverySHA256 != d.Delivery.ArtifactSHA256 {
			continue
		}
		if eligible != nil && !eligible[p.RunID] {
			continue
		}
		byID[p.ID] = p
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}})
	if err != nil {
		return nil, err
	}
	results := make(map[domain.ID]domain.VerificationResult)
	for _, row := range rows {
		if p, ok := byID[row.EntityID]; ok {
			results[p.CheckID] = p.Result
		}
	}
	return results, nil
}

// RequiredCommandChecksPass reports whether every required command check (probe or mutation) in
// d.Intent.Acceptance has Pass as its latest result among the runs named by eligible, for the
// dossier's current delivery. Completeness comes from each check's most recent applicable
// receipt, not from whether some one matching verifier run completed without being retried (SPEC
// K7): a later retry that lands Inconclusive or Fail on a required check must not be masked by an
// earlier Pass on that same check from a different run.
func RequiredCommandChecksPass(ctx context.Context, tx store.Reader, d domain.Dossier, eligible map[domain.ID]bool) (bool, error) {
	results, err := latestCommandResults(ctx, tx, d, eligible)
	if err != nil {
		return false, err
	}
	for _, check := range d.Intent.Acceptance {
		if check.Required && check.Kind.IsCommand() && results[check.ID] != domain.VerificationPass {
			return false, nil
		}
	}
	return true, nil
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
// (dossier goal: lighter pipeline). A fixed Appendix-A-style policy constant, not a tunable.
const SmallDeliveryMaxChangedLines = 200

// SmallDeliverySkipsReviewer reports whether a delivery qualifies for the dossier goal's
// LLM-reviewer skip: complexity S, a small diff (<=200 changed lines), and at least one
// required command check gating the merge -- the verifier that already runs for every delivery
// of this shape is what "whose required probes all pass" leans on; a failing required check
// still blocks merge exactly as it always does (RequiredCommandChecksPass / MutationAllowsMerge,
// unaffected by this rule). DeliveryProgress folds this into `reviewed` the same way a
// light-weight dossier's review-off default already is, so every caller that trusts `reviewed`
// (scheduling, receipt validation, confirmation) agrees. The auditor and the existing spot-check
// sampling are unaffected; only the LLM review round itself is skipped. A dossier with no
// required command check to lean on, or no file-stats evidence yet, never qualifies.
func SmallDeliverySkipsReviewer(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	if d.ComplexityTier == nil || *d.ComplexityTier != domain.ComplexityS || !VerifierBeforeMerge(d) {
		return false, nil
	}
	stats, err := DeliveredFileStats(ctx, tx, d)
	if err != nil || len(stats) == 0 {
		return false, err
	}
	changed := 0
	for _, s := range stats {
		changed += s.Added + s.Deleted
	}
	return changed <= SmallDeliveryMaxChangedLines, nil
}

// DeliveryProgress derives fleet acceptance prerequisites from the current delivery
// and the completed runs and protected publications that belong to it.
func DeliveryProgress(ctx context.Context, tx store.Reader, d domain.Dossier) (reviewed, published bool, err error) {
	reviewed = d.Weight != domain.WeightStandard
	published = len(d.RepoTargets) == 0
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev || (reviewed && published) {
		return reviewed, published, nil
	}
	if !reviewed {
		if reviewed, err = SmallDeliverySkipsReviewer(ctx, tx, d); err != nil {
			return false, false, err
		}
	}
	runs, err := tx.Runs(ctx, &d.ID)
	if err != nil {
		return false, false, err
	}
	matches, err := DeliveryRuns(ctx, tx, d)
	if err != nil {
		return false, false, err
	}
	var merged bool
	for _, run := range runs {
		if run.IntentRev != d.Intent.Rev || run.ShadowProposalID != nil ||
			run.Outcome == nil || *run.Outcome != domain.RunSucceeded || !matches[run.ID] {
			continue
		}
		switch run.Role {
		case domain.RunReviewer:
			reviewed = true
		case domain.RunMerge:
			merged = true
		}
	}
	if !published && merged {
		results, err := PublishedTargets(ctx, tx, d, matches)
		if err != nil {
			return false, false, err
		}
		published = len(results) == len(d.RepoTargets)
	}
	return reviewed, published, nil
}

// PublicationTarget identifies a protected ref within a delivery. Rework on
// the same intent gets a new operation only when a previous delivery landed.
func PublicationTarget(ctx context.Context, tx store.Reader, d domain.Dossier, repoID domain.ID, ref string) (string, error) {
	if len(d.RepoTargets) > 1 {
		ref = merge.RepositoryTarget(repoID, ref)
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

// ProtectedRef derives the node lease and target proxy's common publication ref:
// an explicit `repo bind` binding, else "refs/heads/main". The kernel never runs Git
// (K2); it only reads tips the observer already recorded. When the repository has
// been scanned and has no "main" branch, it fails clearly instead of guessing a
// target and letting the pipeline run to a confusing merge-time ask.
func ProtectedRef(repo domain.Repository, dossierID domain.ID) (string, error) {
	for _, binding := range repo.Bindings {
		if binding.DossierID == dossierID && !binding.Suspended() && binding.Ref != "" && !domain.IsFleetBranch(binding.Ref) {
			return binding.Ref, nil
		}
	}
	const ref = "refs/heads/main"
	if len(repo.RefTips) > 0 && !slices.ContainsFunc(repo.RefTips, func(t domain.GitTip) bool { return t.Ref == ref }) {
		return "", fmt.Errorf("repository %s has no %q branch and dossier %s has no bound merge target; run `teuet repo bind`",
			repo.ID, ref, dossierID)
	}
	return ref, nil
}

// PublishedTargets maps every published repository to its protected commit for this delivery.
func PublishedTargets(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (map[domain.ID]string, error) {
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return nil, err
	}
	committed := make(map[domain.Hash]string)
	for _, se := range effects {
		if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted &&
			se.IntentRev == d.Intent.Rev && matches[se.RunID] && domain.ValidOID(se.ResultRef) {
			committed[se.OpID] = se.ResultRef
		}
	}
	if len(committed) == 0 {
		return nil, nil
	}
	out := make(map[domain.ID]string)
	for _, target := range d.RepoTargets {
		repo, err := tx.Repository(ctx, target.RepoID)
		if err != nil {
			return nil, err
		}
		protected, err := ProtectedRef(repo, d.ID)
		if err != nil {
			return nil, err
		}
		ref, err := PublicationTarget(ctx, tx, d, repo.ID, protected)
		if err != nil {
			return nil, err
		}
		if oid := committed[domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, ref)]; oid != "" {
			out[repo.ID] = oid
		}
	}
	return out, nil
}

// SamePublishedTree reports whether every published repository's protected commit is the exact
// commit a pre-merge verifier already checked for this delivery: the merge runner only ever
// fast-forwards (SPEC §4.9), so a published commit identical to the delivered one proves the
// runner moved the ref straight to it, with no rebase and no multi-candidate replay changing the
// tree. A post-merge verifier adds nothing in that case -- the tree it would check is the one
// already verified -- which is the dossier goal's "skip the post-merge verifier on a fast-forward
// of the exact tree the pre-merge verifier passed" rule. Any repository published onto a
// different commit (a rebase, or a replay combined with another candidate in the same batch)
// means the tree changed, so the rule does not apply and a fresh post-merge verifier is still
// owed. False, never an error, when nothing has published yet.
func SamePublishedTree(ctx context.Context, tx store.Reader, d domain.Dossier, matches map[domain.ID]bool) (bool, error) {
	if len(d.RepoTargets) == 0 || d.Delivery == nil {
		return false, nil
	}
	published, err := PublishedTargets(ctx, tx, d, matches)
	if err != nil || len(published) != len(d.RepoTargets) {
		return false, err
	}
	delivered := map[domain.ID]domain.Hash{d.RepoTargets[0].RepoID: d.Delivery.ArtifactSHA256}
	if len(d.RepoTargets) > 1 {
		repos, err := repositoryDeliveries(ctx, tx, d)
		if err != nil {
			return false, err
		}
		delivered = make(map[domain.ID]domain.Hash, len(repos))
		for _, rd := range repos {
			delivered[rd.RepoID] = rd.CommitSHA256
		}
	}
	for _, target := range d.RepoTargets {
		want, ok := delivered[target.RepoID]
		if !ok || want == "" || domain.Hash(published[target.RepoID]) != want {
			return false, nil
		}
	}
	return true, nil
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
	for _, ev := range slices.Backward(rows) {
		if !slices.Contains(ev.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
			continue
		}
		for _, change := range ev.Detail.Changes {
			if change.Field == field {
				return change.After, nil
			}
		}
	}
	return nil, nil
}

func repositoryDeliveries(ctx context.Context, tx store.Reader, d domain.Dossier) ([]domain.RepositoryDelivery, error) {
	raw, err := deliveryChange(ctx, tx, d, "repo_deliveries")
	if raw == nil || err != nil {
		return nil, err
	}
	var repos []domain.RepositoryDelivery
	return repos, json.Unmarshal(raw, &repos)
}

// ChangedPathsField names the run_completed change that records the paths a delivery changed.
const ChangedPathsField = "changed_paths"

// FileStatsField names the run_completed change that records per-file numstat for a delivery.
const FileStatsField = "file_stats"

// DeliveredFileStats returns the per-file numstat recorded for the current delivery, or nil when absent.
func DeliveredFileStats(ctx context.Context, tx store.Reader, d domain.Dossier) ([]domain.FileStat, error) {
	raw, err := deliveryChange(ctx, tx, d, FileStatsField)
	if raw == nil || err != nil {
		return nil, err
	}
	var stats []domain.FileStat
	return stats, json.Unmarshal(raw, &stats)
}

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

// DeliveryRuns identifies work leased for the current delivery. Old lease rows
// use their position after the delivery event when they have no artifact hash.
func DeliveryRuns(ctx context.Context, tx store.Reader, d domain.Dossier) (map[domain.ID]bool, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged, domain.EventRunLeased},
	})
	if err != nil {
		return nil, err
	}
	matches := make(map[domain.ID]bool)
	if d.Delivery == nil {
		return matches, nil
	}
	seenDelivery := false
	for _, ev := range rows {
		if ev.Kind == domain.EventDossierStateChanged {
			if (ev.Detail.ReasonCode == "run_receipt" || ev.Detail.ReasonCode == "observed_commit") &&
				len(ev.Detail.ArtifactHashes) > 0 {
				clear(matches)
				seenDelivery = slices.Contains(ev.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256)
			}
			continue
		}
		if seenDelivery && (len(ev.Detail.ArtifactHashes) == 0 || slices.Contains(ev.Detail.ArtifactHashes, d.Delivery.ArtifactSHA256)) {
			matches[ev.EntityID] = true
		}
	}
	return matches, nil
}
