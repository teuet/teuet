package dispatch

import (
	"cmp"
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// queueKey orders queued runs, field by field and lowest first (SPEC §4.3). Item
// priorities are nonnegative, so -1 sorts ahead of every stored one.
type queueKey struct {
	sample    int       // 1 for a review of the weekly blind draw, which follows all other queued work
	objective int       // MaxInt without one
	item      int       // -1 for a coordinator run, MaxInt without an item priority
	firstBy   int       // 0 a person put the item first, 1 an agent did, 2 nobody
	firstAt   time.Time // the latest comes first
	rank      int       // 0 finishes started work, 1 checks a closed item, 2 starts an item, 3 is everything else
	queuedAt  time.Time
	id        domain.ID
}

func (k queueKey) compare(o queueKey) int {
	return cmp.Or(cmp.Compare(k.sample, o.sample), cmp.Compare(k.objective, o.objective), cmp.Compare(k.item, o.item),
		cmp.Compare(k.firstBy, o.firstBy), o.firstAt.Compare(k.firstAt), cmp.Compare(k.rank, o.rank),
		k.queuedAt.Compare(o.queuedAt), cmp.Compare(k.id, o.id))
}

// newQueueKey places run in the queue. started reports that a worker was leased for its item
// before, weekly that the run reviews an item of the weekly blind draw.
func newQueueKey(run domain.Run, d domain.Dossier, objective int, started, weekly bool) queueKey {
	key := queueKey{objective: objective, item: math.MaxInt, firstBy: 2, rank: 3, queuedAt: run.QueuedAt, id: run.ID}
	if run.Role == domain.RunCoordinator {
		key.item = -1
	} else if d.Priority != nil {
		key.item = *d.Priority
	}
	if d.First != nil {
		key.firstBy, key.firstAt = 1, d.First.At
		if d.First.By.Kind == domain.PrincipalHuman {
			key.firstBy = 0
		}
	}
	if weekly {
		key.sample = 1
	}
	switch {
	case run.Kind == domain.KindShadow:
	case run.Kind == domain.KindSample:
		key.rank = 1
	case run.Role == domain.RunMerge, run.Role == domain.RunVerifier, run.Role == domain.RunReviewer,
		run.Role == domain.RunAuditor && run.DossierID != nil, run.Role == domain.RunWorker && started:
		key.rank = 0
	case run.Role == domain.RunWorker:
		key.rank = 2
	}
	return key
}

const (
	DefectHoldProvedCode = "defect_hold_proved"
	DefectHoldEndedCode  = "defect_hold_ended"
)

// mergeQueueOrigin returns the queued merge whose age the current run can use.
// Resolve the target at pull time because a branch binding can change while queued.
func mergeQueueOrigin(ctx context.Context, tx store.Reader, d domain.Dossier, run domain.Run) (domain.Run, error) {
	if (run.Role != domain.RunMerge && run.Role != domain.RunVerifier) || run.Kind == domain.KindShadow || len(d.RepoTargets) != 1 ||
		d.Delivery == nil || run.IntentRev != d.Intent.Rev || d.Delivery.IntentRev != run.IntentRev {
		return domain.Run{}, nil
	}
	effects, err := tx.SideEffects(ctx, &d.ID)
	if err != nil {
		return domain.Run{}, err
	}
	for _, se := range effects {
		if se.Action != domain.ActionMerge || se.IntentRev != run.IntentRev || run.QueuedAt.Before(se.UpdatedAt) || merge.IsExternal(se) {
			continue
		}
		switch run.Role {
		case domain.RunMerge:
			if se.Reason != DefectHoldProvedCode && se.Reason != DefectHoldEndedCode {
				continue
			}
		case domain.RunVerifier:
			if se.State != domain.SideEffectFenceRejected || se.Reason != domain.SideEffectAuthorizationRequired ||
				!strings.Contains(se.HeldPredicate, domain.DefectMergeHold) {
				continue
			}
		}
		repo, err := tx.Repository(ctx, d.RepoTargets[0].RepoID)
		if errors.Is(err, store.ErrNotFound) {
			return domain.Run{}, nil
		}
		if err != nil {
			return domain.Run{}, err
		}
		ref, err := ProtectedRef(repo, d)
		if err != nil {
			return domain.Run{}, nil // the normal merge path reports a missing branch
		}
		target, err := PublicationTarget(ctx, tx, d, repo, ref)
		if err != nil {
			return domain.Run{}, err
		}
		if target != se.Target {
			continue
		}
		matches, err := PinnedDeliveryRuns(ctx, tx, d)
		if err != nil || !matches[se.RunID] {
			return domain.Run{}, err
		}
		origin, err := tx.Run(ctx, se.RunID)
		if (run.Role == domain.RunVerifier || se.Reason == DefectHoldEndedCode) && origin.LeasedAt != nil {
			continue
		}
		return origin, err
	}
	return domain.Run{}, nil
}
