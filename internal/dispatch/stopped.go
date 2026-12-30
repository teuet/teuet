package dispatch

import (
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// StoppedWorker returns the worker run that ended without a delivery receipt and left the commit
// that is the current delivery of d (SPEC §4.5), or nil when a receipt delivered it.
func StoppedWorker(ctx context.Context, r store.Reader, d domain.Dossier) (*domain.Run, error) {
	run, err := deliveredBy(ctx, r, d)
	if err != nil || run == nil || *run.Outcome != domain.RunFailed {
		return nil, err
	}
	return run, nil
}

// deliveredBy returns the ended run whose receipt made the current delivery of d, or nil.
func deliveredBy(ctx context.Context, r store.Reader, d domain.Dossier) (*domain.Run, error) {
	if d.Delivery == nil || d.Delivery.IntentRev != d.Intent.Rev {
		return nil, nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged}})
	if err != nil {
		return nil, err
	}
	for _, row := range slices.Backward(standingRows(rows)) {
		if !DeliveryEvent(row) {
			continue
		}
		if row.Detail.ReasonCode != "run_receipt" || len(row.Detail.RelatedIDs) == 0 {
			return nil, nil
		}
		run, err := r.Run(ctx, row.Detail.RelatedIDs[0])
		if err != nil || run.Outcome == nil {
			return nil, err
		}
		return &run, nil
	}
	return nil, nil
}

// OnTrial returns the stopped worker whose commit still has to pass the required checks before
// it is reviewed. A merge run proves that it did.
func OnTrial(ctx context.Context, r store.Reader, d domain.Dossier) (*domain.Run, error) {
	stopped, err := StoppedWorker(ctx, r, d)
	if err != nil || stopped == nil {
		return nil, err
	}
	passed, err := DeliveryChecksPass(ctx, r, d)
	if err != nil || passed {
		return nil, err
	}
	matches, err := DeliveryRuns(ctx, r, d)
	if err != nil {
		return nil, err
	}
	runs, err := r.Runs(ctx, &d.ID)
	if err != nil || slices.ContainsFunc(runs, func(run domain.Run) bool { return run.Role == domain.RunMerge && matches[run.ID] }) {
		return nil, err
	}
	return stopped, nil
}

// PinnedTo returns the stopped worker whose node alone may take run, because only that node has
// the commit run checks or continues. It is nil for every other run.
func PinnedTo(ctx context.Context, r store.Reader, d domain.Dossier, run domain.Run) (*domain.Run, error) {
	switch {
	case run.Kind == domain.KindShadow:
	case run.Role == domain.RunVerifier:
		return OnTrial(ctx, r, d)
	case run.Role == domain.RunWorker && run.ResumeRunID != "":
		stopped, err := StoppedWorker(ctx, r, d)
		if err == nil && stopped != nil && stopped.ID == run.ResumeRunID {
			return stopped, nil
		}
		return nil, err
	}
	return nil, nil
}

// NodeCanRun reports whether node has an arm for the queued run now or soon (SPEC §4.3).
func NodeCanRun(ctx context.Context, r store.Reader, node domain.Node, d domain.Dossier, run domain.Run, pools []domain.PoolSnapshot, now time.Time) (bool, error) {
	returning, err := returningPools(ctx, r, pools, nil, now)
	if err != nil {
		return false, err
	}
	exclude, err := runExclusions(ctx, r, run, pools)
	if err != nil {
		return false, err
	}
	return len(filterArms([]domain.Node{node}, pools, &d, run.Role, tierFacts{}, "", nil, now, exclude, returning).survivors) > 0, nil
}
