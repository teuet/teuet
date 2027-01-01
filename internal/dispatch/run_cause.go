package dispatch

import (
	"cmp"
	"context"
	"slices"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// LastLeasedWorker returns the most recently queued item worker that took a lease.
func LastLeasedWorker(runs []domain.Run) *domain.Run {
	var last *domain.Run
	for i := range runs {
		run := &runs[i]
		if run.Role != domain.RunWorker || run.Kind != domain.KindItem || run.LeasedAt == nil {
			continue
		}
		if last == nil || cmp.Or(run.QueuedAt.Compare(last.QueuedAt), cmp.Compare(run.ID, last.ID)) > 0 {
			last = run
		}
	}
	return last
}

func inferRunCause(ctx context.Context, tx store.Reader, d domain.Dossier, kind domain.RunKind, role domain.RunRole, req EnqueueRequest, runs []domain.Run) (domain.RunCause, error) {
	if kind != domain.KindItem || role != domain.RunWorker {
		if req.FailoverFrom != nil && req.Cause == "" {
			return domain.RunCauseInterrupted, nil
		}
		return cmp.Or(req.Cause, domain.RunCauseFirst), nil
	}
	if req.Cause == domain.RunCauseConflict {
		return req.Cause, nil
	}
	last := LastLeasedWorker(runs)
	if last == nil {
		return domain.RunCauseFirst, nil
	}
	if last.IntentRev != d.Intent.Rev {
		return domain.RunCauseGoalChanged, nil
	}
	if req.Continue {
		return last.Cause, nil
	}
	// A lost repair still needs the failed-check rule for replay on a newer base.
	if req.Cause == domain.RunCauseInterrupted && last.Cause == domain.RunCauseFailedCheck &&
		last.Outcome != nil && *last.Outcome == domain.RunLeaseLost {
		return last.Cause, nil
	}
	// An interrupted conflict round stays one, so that it uses no rework budget (SPEC §4.2).
	// A rejection that ends it is a round of its own.
	interrupted := domain.RunCauseInterrupted
	if last.Cause == domain.RunCauseConflict && req.Cause != domain.RunCauseRejected {
		interrupted = domain.RunCauseConflict
	}
	if req.Cause == domain.RunCauseInterrupted || req.FailoverFrom != nil && *req.FailoverFrom == last.ID {
		return interrupted, nil
	}
	if d.Delivery != nil && d.Delivery.IntentRev == d.Intent.Rev {
		verdicts, err := tx.Verdicts(ctx, d.ID)
		if err != nil {
			return "", err
		}
		if slices.ContainsFunc(verdicts, func(v domain.Verdict) bool {
			return v.IntentRev == d.Intent.Rev && v.ArtifactSHA256 == d.Delivery.ArtifactSHA256 &&
				(v.Decision == domain.DecisionReject || v.Decision == domain.DecisionModify) && v.DeniedAt == nil
		}) {
			return domain.RunCauseRejected, nil
		}
		results, err := LatestCommandResults(ctx, tx, d, nil)
		if err != nil {
			return "", err
		}
		if results[domain.ScopedCheckID].Result == domain.VerificationFail || slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
			result := results[check.ID].Result
			return check.Required && (result == domain.VerificationFail || result == domain.VerificationInconclusive)
		}) {
			return domain.RunCauseFailedCheck, nil
		}
	}
	if last.Outcome != nil && (*last.Outcome == domain.RunCancelled || *last.Outcome == domain.RunLeaseLost || *last.Outcome == domain.RunFailed) {
		return interrupted, nil
	}
	if req.Provenance == domain.RunFromRework || req.Provenance == domain.RunFromAudit {
		return domain.RunCauseRejected, nil
	}
	return cmp.Or(req.Cause, domain.RunCauseFirst), nil
}
