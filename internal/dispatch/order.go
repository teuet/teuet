package dispatch

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// queueKey orders queued runs, field by field and lowest first (SPEC §4.3). Item
// priorities are nonnegative, so -1 sorts ahead of every stored one.
type queueKey struct {
	sample    int       // 1 for a review of the weekly blind draw, which follows all other queued work
	objective int       // MaxInt without one, -1 for the repair of a landed branch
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
		switch d.First.By.Kind {
		case domain.PrincipalHuman:
			key.firstBy = 0
		case domain.PrincipalKernel: // it repairs a landed branch
			key.objective, key.item = -1, -1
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

// orderQueuedRuns sorts by queue key. A batch run has no item to rank it, so among the
// verifier positions it follows every older check and precedes every newer one.
func orderQueuedRuns(queued []domain.Run, keys map[domain.ID]queueKey) {
	slices.SortFunc(queued, func(a, b domain.Run) int { return keys[a.ID].compare(keys[b.ID]) })
	var batches []time.Time
	var positions []int
	var verifiers []domain.Run
	for i, run := range queued {
		if run.Role == domain.RunVerifier {
			positions, verifiers = append(positions, i), append(verifiers, run)
		}
		if run.Kind == domain.KindBatchSuite {
			batches = append(batches, run.QueuedAt)
		}
	}
	older := func(run domain.Run) (n int) {
		for _, at := range batches {
			if at.Before(run.QueuedAt) {
				n++
			}
		}
		return n
	}
	slices.SortStableFunc(verifiers, func(a, b domain.Run) int { return cmp.Compare(older(a), older(b)) })
	for i, at := range positions {
		queued[at] = verifiers[i]
	}
}
