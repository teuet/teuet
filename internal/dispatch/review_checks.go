package dispatch

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const reviewAfterChecksField = "review_after_checks"
const reviewTimingWindow = 7 * 24 * time.Hour

func reviewsDelivery(run domain.Run, d domain.Dossier) bool {
	return run.Role == domain.RunReviewer && run.Kind == domain.KindItem && !run.CommentReview() &&
		d.State == domain.DossierDelivered && d.Delivery != nil && d.Delivery.IntentRev == run.IntentRev &&
		run.IntentRev == d.Intent.Rev
}

// reviewAfterChecks compares the sum of recent medians for the required commands
// with the median review round. A check without a measurement leaves the review parallel.
func reviewAfterChecks(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	before := d.Delivery.DeliveredAt
	from := before.Add(-reviewTimingWindow)
	reviews, err := tx.ReviewDurations(ctx, from, before)
	if err != nil || len(reviews) == 0 {
		return false, err
	}
	var total float64
	for _, check := range d.Intent.Acceptance {
		if !check.Required || !check.Kind.IsCommand() {
			continue
		}
		samples, err := tx.CheckDurations(ctx, check, from, before)
		if err != nil || len(samples) == 0 {
			return false, err
		}
		total += medianFloat(samples)
	}
	if total > medianFloat(reviews) {
		return false, nil
	}
	if d.Operation() != "" {
		return OperationDone(ctx, tx, d)
	}
	if !d.HasMerge() {
		return true, nil
	}
	// Checks that only remain on a published tree need review before they can run.
	ready, err := MutationAllowsMerge(ctx, tx, d)
	if err != nil || ready {
		return false, err
	}
	review, err := DeliveryReview(ctx, tx, d)
	if err != nil {
		return false, err
	}
	published, err := DeliveryPublished(ctx, tx, d, review)
	return !published && err == nil, err
}

// ReviewCheckWait reads the decision attached to a queued review. Once checks
// clear, readyAt starts the dispatch stall clock for that review.
func ReviewCheckWait(ctx context.Context, tx store.Reader, d domain.Dossier, run domain.Run) (waiting bool, readyAt time.Time, err error) {
	if !reviewsDelivery(run, d) {
		return false, time.Time{}, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{EntityID: &run.ID, DossierID: &d.ID,
		Kinds: []domain.EventKind{domain.EventRunQueued, domain.EventRunFailover}})
	if err != nil {
		return false, time.Time{}, err
	}
	if !slices.ContainsFunc(rows, func(row domain.AuditRow) bool {
		return row.EntityID == run.ID && auditString(row, reviewAfterChecksField) == string(d.Delivery.ArtifactSHA256)
	}) {
		return false, time.Time{}, nil
	}
	results, err := LatestCommandResults(ctx, tx, d, nil)
	if err != nil || !requiredCommandChecksPass(d, results, false) {
		return err == nil, time.Time{}, err
	}
	readyAt = run.QueuedAt
	for _, check := range d.Intent.Acceptance {
		if at := results[check.ID].RecordedAt; check.Required && check.Kind.IsCommand() && at.After(readyAt) {
			readyAt = at
		}
	}
	return false, readyAt, nil
}

// CheckOutputMark is replaced by the node with the location of the run's copy of the output.
func CheckOutputMark(hash domain.Hash) string { return "[output " + string(hash) + "]" }

func addReviewChecks(ctx context.Context, tx store.Reader, d domain.Dossier, ref *Reference) error {
	if !slices.ContainsFunc(d.Intent.Acceptance, func(c domain.Check) bool { return c.Required }) {
		return nil
	}
	var results map[domain.ID]domain.ProbeResult
	var running bool
	if d.Intent.HasRequiredCommandCheck() {
		var err error
		if results, err = LatestCommandResults(ctx, tx, d, nil); err != nil {
			return err
		}
		if !requiredCommandChecksPass(d, results, false) {
			running, err = deliveryVerifierRunning(ctx, tx, d)
			if err != nil {
				return err
			}
		}
	}
	human := "awaiting human decision"
	if slices.ContainsFunc(d.Intent.Acceptance, func(c domain.Check) bool { return c.Required && c.Kind == domain.CheckHuman }) {
		verdicts, err := tx.Verdicts(ctx, d.ID)
		if err != nil {
			return err
		}
		var latest domain.Verdict
		for _, v := range verdicts {
			if v.Provenance == domain.VerdictAgent || v.DeniedAt != nil || v.IntentRev != d.Intent.Rev ||
				v.ArtifactSHA256 != d.Delivery.ArtifactSHA256 || v.CreatedAt.Before(latest.CreatedAt) ||
				v.Decision != domain.DecisionApprove && v.Decision != domain.DecisionReject {
				continue
			}
			latest = v
		}
		switch latest.Decision {
		case domain.DecisionApprove:
			human = "approval recorded"
		case domain.DecisionReject:
			human = "rejection recorded"
		}
	}
	var b strings.Builder
	b.WriteString("Required checks for this delivery:\n")
	for _, check := range d.Intent.Acceptance {
		if !check.Required {
			continue
		}
		result := results[check.ID]
		status, output := string(result.Result), "no output recorded"
		switch {
		case check.Kind == domain.CheckReview:
			status = "awaiting this review"
		case check.Kind == domain.CheckHuman:
			status = human
		case status == "" && running:
			status = "running"
		case status == "":
			status = "pending"
		case domain.ValidDigest(result.EvidenceSHA256):
			hash := result.EvidenceSHA256
			output = CheckOutputMark(hash)
			if !slices.Contains(ref.CheckOutputs, hash) {
				ref.CheckOutputs = append(ref.CheckOutputs, hash)
			}
		}
		fmt.Fprintf(&b, "- %s: %s (%s)\n", quoted(string(check.ID)), status, output)
	}
	b.WriteString("Use only the output files named here. Search nowhere else for check output.\n\n")
	ref.Text = b.String() + ref.Text
	return nil
}

func deliveryVerifierRunning(ctx context.Context, tx store.Reader, d domain.Dossier) (bool, error) {
	runs, err := tx.Runs(ctx, &d.ID)
	if err != nil {
		return false, err
	}
	matches, err := DeliveryRuns(ctx, tx, d)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(runs, func(r domain.Run) bool {
		return r.Kind == domain.KindItem && r.Role == domain.RunVerifier && r.IntentRev == d.Intent.Rev &&
			r.EndedAt == nil && r.LeaseEpoch > 0 && matches[r.ID]
	}), nil
}
