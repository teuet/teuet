package dispatch

import (
	"cmp"
	"math"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// queueKey orders queued runs, field by field and lowest first (SPEC §4.3). Objective and
// item priorities are nonnegative, so -1 sorts ahead of every stored one.
type queueKey struct {
	sample    int // 1 for a blind-sample review, which follows all other queued work
	objective int // -1 for an emergency Objective, MaxInt without one
	item      int // -1 for a coordinator run, MaxInt without an item priority
	rank      int // 0 finishes started work, 1 starts an item, 2 is everything else
	queuedAt  time.Time
	id        domain.ID
}

func (k queueKey) compare(o queueKey) int {
	return cmp.Or(cmp.Compare(k.sample, o.sample), cmp.Compare(k.objective, o.objective), cmp.Compare(k.item, o.item), cmp.Compare(k.rank, o.rank),
		k.queuedAt.Compare(o.queuedAt), cmp.Compare(k.id, o.id))
}

// newQueueKey places run in the queue. started reports that a worker was leased for its item before.
func newQueueKey(run domain.Run, d domain.Dossier, objective int, started bool) queueKey {
	key := queueKey{objective: objective, item: math.MaxInt, rank: 2, queuedAt: run.StartedAt, id: run.ID}
	if run.Role == domain.RunCoordinator {
		key.item = -1
	} else if d.Priority != nil {
		key.item = *d.Priority
	}
	if run.SampleReview() {
		key.sample = 1
	}
	switch {
	case run.ShadowProposalID != nil:
	case run.Role == domain.RunMerge, run.Role == domain.RunVerifier, run.Role == domain.RunReviewer,
		run.DossierID != nil && (run.Role == domain.RunAuditor || run.Role == domain.RunWorker && started):
		key.rank = 0
	case run.DossierID != nil && run.Role == domain.RunWorker:
		key.rank = 1
	}
	return key
}
