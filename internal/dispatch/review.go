package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

const MultiRepoReviewUnsupported = "multi_repository_review_unsupported"

// A reviewer checks out one repository. Its verdict cannot cover a manifest.
func UnsupportedReview(d domain.Dossier, role domain.RunRole) bool {
	return role == domain.RunReviewer && len(d.RepoTargets) > 1
}

const ReviewDispositionCode = "review_disposition"
const ReviewReopenedCode = "review_reopened"
const PatchIdentityField = "patch_identity"

// ReviewDispositionKey is reserved for verdicts written by the receipt transaction.
func ReviewDispositionKey(run domain.Run) string {
	return fmt.Sprintf("%s:%d", ReviewDispositionCode, run.LeaseEpoch)
}

// BlockingReviewFinding implements the independent severity and scenario rule in SPEC §4.4.
func BlockingReviewFinding(v domain.Verdict) bool {
	return v.DeniedAt == nil && v.Provenance == domain.VerdictAgent &&
		v.Decision == domain.DecisionReject && v.Severity != nil &&
		(*v.Severity == domain.SeverityP0 || *v.Severity == domain.SeverityP1) &&
		strings.TrimSpace(v.ProductionScenario) != ""
}

type DeliveryReviewStatus struct {
	Cleared           bool
	Failed            bool
	ExplicitRejection bool
	Inconclusive      int
	Small             bool
	Approvers         []domain.ID
	Verdicts          []domain.Verdict
	Runs              []domain.Run
	Matches           map[domain.ID]bool
}

// DeliveryReview reads the current delivery's review and lease evidence together.
func DeliveryReview(ctx context.Context, tx store.Reader, d domain.Dossier) (DeliveryReviewStatus, error) {
	if d.Delivery == nil {
		return DeliveryReviewStatus{Cleared: d.Weight != domain.WeightStandard}, nil
	}
	if d.Delivery.IntentRev != d.Intent.Rev {
		return DeliveryReviewStatus{}, nil
	}
	runs, err := tx.Runs(ctx, &d.ID)
	if err != nil {
		return DeliveryReviewStatus{}, err
	}
	history, err := deliveryReviewHistory(ctx, tx, d.ID)
	if err != nil {
		return DeliveryReviewStatus{}, err
	}
	matches := deliveryRunMatches(history, d.Delivery.ArtifactSHA256, false)
	verdicts, err := tx.Verdicts(ctx, d.ID)
	if err != nil {
		return DeliveryReviewStatus{}, err
	}
	result := DeliveryReviewStatus{Runs: runs, Matches: matches, Verdicts: verdicts}
	f := collectReviewFacts(d, runs, history, verdicts)
	current := d.Delivery.ArtifactSHA256
	roundMatches := reviewRoundMatches(history, current)
	result.Approvers, result.Failed, result.ExplicitRejection, result.Inconclusive = f.review(current, matches, roundMatches)
	if result.Failed {
		return result, nil
	}
	result.Small, err = smallDeliverySkipsReviewer(d, deliveryChangeFromHistory(history, current, FileStatsField))
	// A previous one-checkout approval is not proof for the other repositories.
	if len(result.Approvers) == 0 && len(d.RepoTargets) == 1 {
		result.Approvers = f.retainedApprovers(history, current)
	}
	result.Cleared = (len(result.Approvers) > 0 && !UnsupportedReview(d, domain.RunReviewer)) || result.Small || d.Weight != domain.WeightStandard
	return result, err
}

func deliveryReviewHistory(ctx context.Context, tx store.Reader, id domain.ID) ([]domain.AuditRow, error) {
	return tx.Audit(ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{
		domain.EventDossierStateChanged, domain.EventRunLeased, domain.EventRunCompleted,
		domain.EventVerdictRecorded, domain.EventRunQueued, domain.EventRunFailover, domain.EventReworkDecided,
	}})
}

type reviewFacts struct {
	runs         map[domain.ID]domain.Run
	completed    map[domain.ID]domain.AuditRow
	dispositions map[domain.ID]domain.AuditRow
	mechanical   map[domain.ID]bool
	verdicts     map[domain.Hash][]domain.Verdict
}

func collectReviewFacts(d domain.Dossier, runs []domain.Run, history []domain.AuditRow, verdicts []domain.Verdict) reviewFacts {
	f := reviewFacts{
		runs: make(map[domain.ID]domain.Run), completed: make(map[domain.ID]domain.AuditRow),
		dispositions: make(map[domain.ID]domain.AuditRow), mechanical: make(map[domain.ID]bool),
		verdicts: make(map[domain.Hash][]domain.Verdict),
	}
	for _, run := range runs {
		if run.IntentRev == d.Intent.Rev && run.ShadowProposalID == nil && !run.SampleReview() {
			f.runs[run.ID] = run
		}
	}
	for _, row := range history {
		switch {
		case row.Kind == domain.EventRunCompleted:
			f.completed[row.EntityID] = row
		case row.Kind == domain.EventVerdictRecorded && row.Detail.ReasonCode == ReviewDispositionCode:
			f.dispositions[row.EntityID] = row
		case queuedLowestEffort(row):
			f.mechanical[row.EntityID] = true
		}
	}
	for _, v := range verdicts {
		if v.IntentRev == d.Intent.Rev && v.Provenance == domain.VerdictAgent {
			f.verdicts[v.ArtifactSHA256] = append(f.verdicts[v.ArtifactSHA256], v)
		}
	}
	return f
}

func reviewRoundMatches(rows []domain.AuditRow, artifact domain.Hash) map[domain.ID]bool {
	matches := make(map[domain.ID]bool)
	seenDelivery := false
	for _, ev := range rows {
		if DeliveryEvent(ev) || reviewReopenedEvent(ev) {
			clear(matches)
			seenDelivery = ev.Detail.ArtifactHashes[0] == artifact
		}
		if ev.Kind == domain.EventRunLeased && seenDelivery &&
			(slices.Contains(ev.Detail.ArtifactHashes, artifact) || len(ev.Detail.ArtifactHashes) == 0) {
			matches[ev.EntityID] = true
		}
	}
	return matches
}

func reviewReopenedEvent(row domain.AuditRow) bool {
	return row.Kind == domain.EventDossierStateChanged &&
		row.Detail.ReasonCode == ReviewReopenedCode &&
		len(row.Detail.ArtifactHashes) == 1
}

func (f reviewFacts) review(artifact domain.Hash, matches, roundMatches map[domain.ID]bool) (reviewed []domain.ID, failed, explicitReject bool, inconclusive int) {
	approvals := make(map[domain.ID]int)
	for _, v := range f.verdicts[artifact] {
		if BlockingReviewFinding(v) {
			return nil, true, true, 0
		}
		id := v.Principal.ID
		run := f.runs[id]
		if v.Principal.Kind != domain.PrincipalRun || run.Role != domain.RunReviewer || !matches[id] {
			continue
		}
		// A final change request is independent of both the approval receipt and advisory findings.
		if v.Decision == domain.DecisionModify && v.DeniedAt == nil {
			return nil, true, true, 0
		}
		row, recorded := f.dispositions[v.ID]
		keyMatches := v.IdempotencyKey == ReviewDispositionKey(run)
		if !recorded && !keyMatches {
			continue
		}
		if !recorded || !keyMatches || len(row.Detail.RelatedIDs) != 1 || row.Detail.RelatedIDs[0] != id ||
			v.DeniedAt != nil || v.Decision != domain.DecisionApprove ||
			len(row.Detail.ArtifactHashes) < 2 || row.Detail.ArtifactHashes[0] != artifact {
			return nil, true, true, 0
		}
		approvals[id]++
	}
	missing := 0
	for id := range roundMatches {
		run := f.runs[id]
		if run.Role != domain.RunReviewer || run.EndedAt == nil || run.Outcome == nil {
			continue
		}
		switch *run.Outcome {
		case domain.RunFailed:
			if done, ok := f.completed[id]; ok && (done.Detail.ReasonCode == "failure" || done.Detail.ReasonCode == "") {
				missing++
			}
		case domain.RunSucceeded:
			switch approvals[id] {
			case 0:
				missing++
			case 1:
				reviewed = append(reviewed, id)
			default:
				return nil, true, true, 0
			}
		}
	}
	return slices.Sorted(slices.Values(reviewed)), len(reviewed) == 0 && missing >= 2, false, missing
}

// retainedApprovers follows only conflict reworks with identical file transitions
// back to the approval they inherited. It uses the enqueue event even after a store reload.
func (f reviewFacts) retainedApprovers(history []domain.AuditRow, artifact domain.Hash) []domain.ID {
	var currentPatch domain.Hash
	var cleared []domain.Hash
	var end int
	for i, row := range slices.Backward(history) {
		if !DeliveryEvent(row) {
			if end > 0 && row.Kind == domain.EventReworkDecided && row.Detail.ReasonCode == "merge_conflict" && cleared == nil {
				if len(row.Detail.ArtifactHashes) == 0 {
					return nil
				}
				cleared = row.Detail.ArtifactHashes
			}
			continue
		}
		patch, run := f.deliveryPatch(row)
		if end > 0 {
			previous := row.Detail.ArtifactHashes[0]
			if patch != currentPatch || !slices.Contains(cleared, previous) {
				return nil
			}
			prevMatches := deliveryRunMatches(history[i:end], previous, false)
			reviewed, failed, _, _ := f.review(previous, prevMatches, reviewRoundMatches(history[i:end], previous))
			if len(reviewed) > 0 || failed {
				return reviewed
			}
		} else if row.Detail.ArtifactHashes[0] != artifact {
			return nil
		}
		if patch == "" || !f.mechanical[run.ID] || run.Provenance == nil || *run.Provenance != domain.RunFromRework {
			return nil
		}
		currentPatch, end, cleared = patch, i, nil
	}
	return nil
}

func (f reviewFacts) deliveryPatch(row domain.AuditRow) (domain.Hash, domain.Run) {
	if row.Detail.ReasonCode == "run_receipt" && len(row.Detail.RelatedIDs) == 1 {
		id := row.Detail.RelatedIDs[0]
		run := f.runs[id]
		done := f.completed[id]
		if run.Role == domain.RunWorker && run.Outcome != nil && *run.Outcome == domain.RunSucceeded &&
			slices.Contains(done.Detail.ArtifactHashes, row.Detail.ArtifactHashes[0]) {
			for _, change := range done.Detail.Changes {
				var patch domain.Hash
				if change.Field == PatchIdentityField && json.Unmarshal(change.After, &patch) == nil && domain.ValidDigest(patch) {
					return patch, run
				}
			}
		}
	}
	return "", domain.Run{}
}

// reviewerRaised reports whether recorded ledger facts outside the item row require a
// high-tier review on the current goal: an irreversible side effect (domain.DeriveRisk), or
// an earlier reviewer approval on the current goal that was followed by a failing required
// or scoped check on that delivery, a combined merge failure, or a post-merge failure.
func reviewerRaised(ctx context.Context, tx store.Reader, d domain.Dossier, runs []domain.Run) (bool, error) {
	if domain.DeriveRisk(d, false).Class == domain.RiskIrreversible {
		return true, nil
	}
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return false, err
	}
	var dossierEffects []domain.SideEffect
	for _, se := range effects {
		if se.DossierID == d.ID {
			dossierEffects = append(dossierEffects, se)
		}
	}
	if domain.HasIrreversibleEffect(dossierEffects) {
		return true, nil
	}
	verdicts, err := tx.Verdicts(ctx, d.ID)
	if err != nil {
		return false, err
	}
	if runs == nil {
		runs, err = tx.Runs(ctx, &d.ID)
		if err != nil {
			return false, err
		}
	}
	reviewerRuns := make(map[domain.ID]bool)
	for _, run := range runs {
		if run.Role == domain.RunReviewer && run.IntentRev == d.Intent.Rev && run.ShadowProposalID == nil && !run.SampleReview() {
			reviewerRuns[run.ID] = true
		}
	}
	approved := make(map[domain.Hash]bool)
	for _, v := range verdicts {
		if v.IntentRev == d.Intent.Rev && v.Provenance == domain.VerdictAgent &&
			v.Principal.Kind == domain.PrincipalRun && v.Decision == domain.DecisionApprove &&
			v.DeniedAt == nil && v.ArtifactSHA256 != "" && reviewerRuns[v.Principal.ID] {
			approved[v.ArtifactSHA256] = true
		}
	}
	if len(approved) == 0 {
		return false, nil
	}
	for _, se := range dossierEffects {
		if se.IntentRev == d.Intent.Rev && se.Action == domain.ActionMerge && merge.IsCombinedFailure(se.Reason) {
			return true, nil
		}
	}
	required := make(map[domain.ID]bool, len(d.Intent.Acceptance))
	for _, c := range d.Intent.Acceptance {
		if c.Required {
			required[c.ID] = true
		}
	}
	probes, err := tx.ProbeResults(ctx, d.ID)
	if err != nil {
		return false, err
	}
	type probeKey struct {
		delivery domain.Hash
		checkID  domain.ID
	}
	latest := make(map[probeKey]domain.ProbeResult)
	for _, p := range probes {
		if p.DossierID != d.ID || p.IntentRev != d.Intent.Rev || !approved[p.DeliverySHA256] {
			continue
		}
		if p.CheckID != domain.ScopedCheckID && !required[p.CheckID] {
			continue
		}
		k := probeKey{delivery: p.DeliverySHA256, checkID: p.CheckID}
		prev, ok := latest[k]
		if !ok || p.RecordedAt.After(prev.RecordedAt) || (p.RecordedAt.Equal(prev.RecordedAt) && p.ID > prev.ID) {
			latest[k] = p
		}
	}
	for _, p := range latest {
		if p.Result == domain.VerificationFail {
			return true, nil
		}
	}
	return false, nil
}
