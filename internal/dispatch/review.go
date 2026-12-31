package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const ReviewDispositionCode = "review_disposition"
const ReviewReopenedCode = "review_reopened"
const PatchIdentityField = "patch_identity"

// ReviewDispositionKey is reserved for verdicts written by the receipt transaction.
func ReviewDispositionKey(run domain.Run) string {
	return fmt.Sprintf("%s:%d", ReviewDispositionCode, run.LeaseEpoch)
}

type DeliveryReviewStatus struct {
	Cleared           bool
	Failed            bool
	ExplicitRejection bool
	Inconclusive      int
	Small             bool
	SmallPending      bool
	SmallReason       string
	RetainedFrom      domain.Hash
	Seen              *domain.Verdict // the supervisor's approval that replaces the review
	Repair            *domain.Verdict // the rejection whose reviewer made the current delivery itself
	Approvers         []domain.ID
	Verdicts          []domain.Verdict
	Runs              []domain.Run
	Matches           map[domain.ID]bool
}

// DeliveryReview reads the current delivery's review and lease evidence together.
func DeliveryReview(ctx context.Context, tx store.Reader, d domain.Dossier) (DeliveryReviewStatus, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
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
	if result.Seen = SeenByL3(d, history, verdicts); result.Seen != nil && !result.ExplicitRejection {
		result.Cleared, result.Failed = true, false
		return result, nil
	}
	if result.Failed {
		return result, nil
	}
	if result.Repair = f.repair(current); result.Repair != nil {
		result.Approvers, result.Cleared = []domain.ID{result.Repair.Principal.ID}, true
		return result, nil
	}
	result.Small, result.SmallPending, result.SmallReason, err = smallDeliveryReview(ctx, tx, d, history, runs, matches)
	if len(result.Approvers) == 0 && len(d.RepoTargets) > 0 {
		result.Approvers, result.RetainedFrom = f.retainedApprovers(history, current)
	}
	result.Cleared = len(result.Approvers) > 0 || result.Small
	return result, err
}

func deliveryReviewHistory(ctx context.Context, tx store.Reader, id domain.ID) ([]domain.AuditRow, error) {
	rows, err := tx.Audit(ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{
		domain.EventDossierStateChanged, domain.EventRunLeased, domain.EventRunCompleted,
		domain.EventVerdictRecorded, domain.EventRunQueued, domain.EventRunFailover, domain.EventReworkDecided,
		domain.EventSideEffectRequested, domain.EventSideEffectFenceRejected,
	}})
	return standingRows(rows), err
}

// MayRepair reports whether the reviewer of d may repair a small problem itself (SPEC §4.4). Its
// commit gets no second review, so the item must have a check and be reversible.
func MayRepair(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	if len(d.RepoTargets) != 1 || !NeedsVerifier(d) {
		return false, nil
	}
	// A repair delivers a commit alone, which would leave the files of the delivery behind.
	files, err := DeliveredFiles(ctx, tx, d)
	if err != nil || files.SHA256 != "" {
		return false, err
	}
	final, _, err := irreversible(ctx, tx, d)
	return !final && err == nil, err
}

// irreversible reports whether d cannot be undone, and returns its side effects.
func irreversible(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, []domain.SideEffect, error) {
	effects, err := tx.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return false, nil, err
	}
	effects = slices.DeleteFunc(slices.Clone(effects), func(se domain.SideEffect) bool { return se.DossierID != d.ID })
	return domain.DeriveRisk(d, domain.HasIrreversibleEffect(effects)).Class == domain.RiskIrreversible, effects, nil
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
		if run.IntentRev == d.Intent.Rev && !run.Kind.In(domain.KindShadow, domain.KindSample) {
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
	completed := make(map[domain.ID]bool)
	disposition := make(map[domain.ID]bool)
	seenDelivery := false
	for _, ev := range rows {
		switch {
		case DeliveryEvent(ev) || reviewReopenedEvent(ev):
			clear(matches)
			seenDelivery = ev.Detail.ArtifactHashes[0] == artifact
		case ev.Kind == domain.EventRunLeased && seenDelivery &&
			(slices.Contains(ev.Detail.ArtifactHashes, artifact) || len(ev.Detail.ArtifactHashes) == 0):
			matches[ev.EntityID] = true
		case ev.Kind == domain.EventRunCompleted:
			completed[ev.EntityID] = true
		case ev.Kind == domain.EventVerdictRecorded && ev.Detail.ReasonCode == ReviewDispositionCode && len(ev.Detail.RelatedIDs) == 1:
			disposition[ev.Detail.RelatedIDs[0]] = true
		case ev.Kind == domain.EventDossierStateChanged && ev.Detail.ReasonCode == DeliveryRestatedCode && seenDelivery:
			// A review without a verdict can run again. A concluded review keeps its verdict.
			for id := range matches {
				if completed[id] && !disposition[id] {
					delete(matches, id)
				}
			}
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
		id := v.Principal.ID
		run := f.runs[id]
		if v.Principal.Kind != domain.PrincipalRun || run.Role != domain.RunReviewer || !matches[id] {
			continue
		}
		// A final change request is independent of the approval receipt.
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
	var missing []domain.ID
	for id := range roundMatches {
		run := f.runs[id]
		if run.Role != domain.RunReviewer || run.CommentReview() || run.EndedAt == nil || run.Outcome == nil {
			continue
		}
		switch *run.Outcome {
		case domain.RunFailed:
			if done, ok := f.completed[id]; ok && (done.Detail.ReasonCode == "failure" || done.Detail.ReasonCode == "") {
				missing = append(missing, id)
			}
		case domain.RunSucceeded:
			switch approvals[id] {
			case 0:
				missing = append(missing, id)
			case 1:
				reviewed = append(reviewed, id)
			default:
				return nil, true, true, 0
			}
		}
	}
	count, final := domain.WakeReviewUnfinished.CountFailures(missing, 0)
	return slices.Sorted(slices.Values(reviewed)), len(reviewed) == 0 && final, false, count
}

// repair returns the verdict whose reviewer delivered artifact as its own repair, or nil.
func (f reviewFacts) repair(artifact domain.Hash) *domain.Verdict {
	for _, verdicts := range f.verdicts {
		for _, v := range verdicts {
			if v.Repairs(artifact) {
				return &v
			}
		}
	}
	return nil
}

// approvedReviewContext anchors a rework review to the last approved patch.
type approvedReviewContext struct {
	Approved      domain.Hash
	Approval      domain.Verdict
	ConflictOnly  bool
	ConflictFiles []string
}

func approvedReview(ctx context.Context, tx store.Reader, d domain.Dossier) (*approvedReviewContext, error) {
	if tx == nil || d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil, nil
	}
	runs, err := tx.Runs(ctx, &d.ID)
	if err != nil {
		return nil, err
	}
	history, err := deliveryReviewHistory(ctx, tx, d.ID)
	if err != nil {
		return nil, err
	}
	verdicts, err := tx.Verdicts(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	return approvedReviewFromHistory(d, runs, history, verdicts), nil
}

func approvedReviewFromHistory(d domain.Dossier, runs []domain.Run, history []domain.AuditRow, verdicts []domain.Verdict) *approvedReviewContext {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil
	}
	f := collectReviewFacts(d, runs, history, verdicts)
	briefs := make(map[domain.ID]string)
	for _, row := range history {
		if row.Kind != domain.EventRunQueued && row.Kind != domain.EventRunFailover {
			continue
		}
		if briefs[row.EntityID] != "" {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field == "brief" {
				var text string
				if json.Unmarshal(change.After, &text) == nil && text != "" {
					briefs[row.EntityID] = text
				}
			}
		}
	}
	artifact := d.Delivery.ArtifactSHA256
	var cleared []domain.Hash
	var conflicts []string
	var end int
	conflictOnly := true
	for i, row := range slices.Backward(history) {
		if !DeliveryEvent(row) {
			if end > 0 && row.Kind == domain.EventReworkDecided {
				conflictOnly = conflictOnly && row.Detail.ReasonCode == "merge_conflict"
				if cleared == nil {
					cleared = row.Detail.ArtifactHashes
				}
			}
			continue
		}
		run := f.deliveryRun(row)
		if end > 0 {
			previous := row.Detail.ArtifactHashes[0]
			// A review of the patch difference alone would not see other files.
			if previous == artifact || conflictOnly && !slices.Contains(cleared, previous) ||
				FilesFromHistory(history, previous).SHA256 != FilesFromHistory(history, artifact).SHA256 {
				return nil
			}
			prevMatches := deliveryRunMatches(history[i:end], previous, false)
			reviewed, failed, _, _ := f.review(previous, prevMatches, reviewRoundMatches(history[i:end], previous))
			if failed {
				return nil
			}
			v, ok := f.approvalVerdict(previous, reviewed)
			if !ok {
				if repair := f.repair(previous); repair != nil {
					v, ok = *repair, true
				}
			}
			if ok {
				slices.Reverse(conflicts)
				return &approvedReviewContext{Approved: previous, Approval: v, ConflictOnly: conflictOnly, ConflictFiles: conflicts}
			}
			if !conflictOnly {
				return nil
			}
		} else if row.Detail.ArtifactHashes[0] != artifact {
			return nil
		}
		if run.ID == "" {
			return nil
		}
		conflictOnly = conflictOnly && f.mechanical[run.ID] && run.Provenance != nil && *run.Provenance == domain.RunFromRework
		if files := extractConflictFiles(briefs[run.ID]); conflictOnly && files != "" && !slices.Contains(conflicts, files) {
			conflicts = append(conflicts, files)
		}
		end, cleared = i, nil
	}
	return nil
}

func (f reviewFacts) approvalVerdict(artifact domain.Hash, reviewed []domain.ID) (domain.Verdict, bool) {
	for _, v := range slices.Backward(f.verdicts[artifact]) {
		if v.Principal.Kind == domain.PrincipalRun && slices.Contains(reviewed, v.Principal.ID) &&
			v.Decision == domain.DecisionApprove && v.DeniedAt == nil {
			return v, true
		}
	}
	return domain.Verdict{}, false
}

func extractConflictFiles(brief string) string {
	for _, prefix := range []string{"Git reports conflicts in ", "Git reported no conflicting file; "} {
		_, rest, ok := strings.Cut(brief, prefix)
		if !ok {
			continue
		}
		if before, _, ok := strings.Cut(rest, "). 2) "); ok {
			return prefix + before
		}
		if before, _, ok := strings.Cut(rest, ")."); ok {
			return prefix + before
		}
		return prefix + strings.TrimSpace(rest)
	}
	return ""
}

// retainedApprovers follows identical patches through check replays and conflict reworks.
func (f reviewFacts) retainedApprovers(history []domain.AuditRow, artifact domain.Hash) ([]domain.ID, domain.Hash) {
	var currentPatch, replayedFrom domain.Hash
	var cleared []domain.Hash
	var end int
	for i, row := range slices.Backward(history) {
		if !DeliveryEvent(row) {
			if end > 0 && replayedFrom == "" && row.Kind == domain.EventReworkDecided {
				if row.Detail.ReasonCode != "merge_conflict" {
					return nil, ""
				}
				if cleared == nil {
					if len(row.Detail.ArtifactHashes) == 0 {
						return nil, ""
					}
					cleared = row.Detail.ArtifactHashes
				}
			}
			continue
		}
		patch, run := f.deliveryPatch(row)
		if end > 0 {
			previous := row.Detail.ArtifactHashes[0]
			if (replayedFrom != previous && !slices.Contains(cleared, previous)) || patch != currentPatch {
				return nil, ""
			}
			prevMatches := deliveryRunMatches(history[i:end], previous, false)
			reviewed, failed, _, _ := f.review(previous, prevMatches, reviewRoundMatches(history[i:end], previous))
			if len(reviewed) > 0 || failed {
				return reviewed, previous
			}
			if v := f.repair(previous); v != nil {
				return []domain.ID{v.Principal.ID}, previous
			}
		} else if row.Detail.ArtifactHashes[0] != artifact {
			return nil, ""
		}
		replayedFrom = ChecksReplayedFrom(row)
		if patch == "" || (replayedFrom == "" && (!f.mechanical[run.ID] || run.Provenance == nil || *run.Provenance != domain.RunFromRework)) {
			return nil, ""
		}
		currentPatch, end, cleared = patch, i, nil
	}
	return nil, ""
}

func (f reviewFacts) deliveryRun(row domain.AuditRow) domain.Run {
	if row.Detail.ReasonCode == "run_receipt" && len(row.Detail.RelatedIDs) == 1 {
		id := row.Detail.RelatedIDs[0]
		run := f.runs[id]
		done := f.completed[id]
		if (run.Role == domain.RunWorker || run.Role == domain.RunReviewer) && run.Outcome != nil && *run.Outcome == domain.RunSucceeded &&
			slices.Contains(done.Detail.ArtifactHashes, row.Detail.ArtifactHashes[0]) {
			return run
		}
	}
	return domain.Run{}
}

func (f reviewFacts) deliveryPatch(row domain.AuditRow) (domain.Hash, domain.Run) {
	run := f.deliveryRun(row)
	if run.ID == "" {
		return "", domain.Run{}
	}
	for _, change := range f.completed[run.ID].Detail.Changes {
		var patch domain.Hash
		if change.Field == PatchIdentityField && json.Unmarshal(change.After, &patch) == nil && domain.ValidDigest(patch) {
			return patch, run
		}
	}
	return "", domain.Run{}
}

// reviewerMiss reports an earlier approved delivery with a check failure that a later
// approved and checked delivery has not cleared.
func reviewerMiss(ctx context.Context, tx store.Reader, d domain.Dossier, runs []domain.Run) (bool, error) {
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
		if run.IntentRev != d.Intent.Rev || run.Kind.In(domain.KindShadow, domain.KindSample) {
			continue
		}
		if run.Role == domain.RunReviewer {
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
	latest := make(map[domain.Hash]map[domain.ID]domain.ProbeResult)
	for _, p := range probes {
		if p.DossierID != d.ID || p.IntentRev != d.Intent.Rev || !approved[p.DeliverySHA256] {
			continue
		}
		if p.CheckID != domain.ScopedCheckID && !required[p.CheckID] {
			continue
		}
		results := latest[p.DeliverySHA256]
		if results == nil {
			results = make(map[domain.ID]domain.ProbeResult)
			latest[p.DeliverySHA256] = results
		}
		prev, ok := results[p.CheckID]
		if !ok || p.RecordedAt.After(prev.RecordedAt) || (p.RecordedAt.Equal(prev.RecordedAt) && p.ID > prev.ID) {
			results[p.CheckID] = p
		}
	}
	missed := make(map[domain.Hash]bool)
	for delivery, results := range latest {
		for _, p := range results {
			if p.Result == domain.VerificationFail {
				missed[delivery] = true
				break
			}
		}
	}
	if len(missed) == 0 {
		return false, nil
	}
	history, err := deliveryReviewHistory(ctx, tx, d.ID)
	if err != nil {
		return false, err
	}
	if delta := approvedReviewFromHistory(d, runs, history, verdicts); delta != nil && delta.ConflictOnly {
		return false, nil
	}
	for _, row := range slices.Backward(history) {
		if !DeliveryEvent(row) {
			continue
		}
		delivery := row.Detail.ArtifactHashes[0]
		if missed[delivery] {
			break
		}
		results := latest[delivery]
		scoped := results[domain.ScopedCheckID].Result
		if len(results) > 0 && (scoped == "" || scoped == domain.VerificationPass) && commandChecksPass(d, results, false) {
			return false, nil
		}
	}
	return true, nil
}
