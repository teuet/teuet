package coord

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// Reasons recorded when a trigger or coordinator run follows its item (SPEC §4.2).
const (
	ReasonRehomed     = "rehomed"
	ReasonItemClosed  = "item_closed"
	ReasonShardClosed = "shard_closed"
)

// ShardClosed reports whether the key result or objective behind shardKey is closed.
// A hot-shard bucket suffix is ignored. Unknown keys are open.
func ShardClosed(ctx context.Context, tx store.Reader, shardKey string) (bool, error) {
	base, _, _ := strings.Cut(shardKey, "#")
	if id, ok := strings.CutPrefix(base, objectiveShardPrefix); ok {
		return objectiveClosed(ctx, tx, domain.ID(id))
	}
	id, ok := strings.CutPrefix(base, krShardPrefix)
	if !ok {
		return false, nil
	}
	kr, err := tx.KeyResult(ctx, domain.ID(id))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || kr.Closed {
		return kr.Closed, err
	}
	return objectiveClosed(ctx, tx, kr.ObjectiveID)
}

func objectiveClosed(ctx context.Context, tx store.Reader, id domain.ID) (bool, error) {
	o, err := tx.Objective(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return o.Closed, err
}

// RehomeDossier moves the unconsumed triggers of one item to the shard of its current key result.
func RehomeDossier(ctx context.Context, tx store.Tx, ids domain.IDGenerator, dossier domain.Dossier, now time.Time) error {
	pending, err := loadTriggers(ctx, tx, "", true)
	if err != nil {
		return err
	}
	pending = slices.DeleteFunc(pending, func(t domain.WakeTrigger) bool { return t.DossierID != dossier.ID })
	return waker{ids: ids}.rehome(ctx, tx, dossier, pending, now, activeShardCounts(ctx, tx))
}

// rehomePending applies rehome to every item with an unconsumed trigger.
func (w waker) rehomePending(ctx context.Context, tx store.Tx, now time.Time) error {
	pending, err := loadTriggers(ctx, tx, "", true)
	if err != nil {
		return err
	}
	byDossier := make(map[domain.ID][]domain.WakeTrigger)
	for _, trigger := range pending {
		byDossier[trigger.DossierID] = append(byDossier[trigger.DossierID], trigger)
	}
	counts := activeShardCounts(ctx, tx)
	for _, id := range domain.OrderedIDs(slices.Collect(maps.Keys(byDossier))) {
		dossier, err := tx.Dossier(ctx, id)
		if err != nil {
			return err
		}
		if err := w.rehome(ctx, tx, dossier, byDossier[id], now, counts); err != nil {
			return err
		}
	}
	return nil
}

// stale reports whether a wake no longer fits the state of its item: one about findings needs a
// closed item, every other one an item that is not closed.
func stale(d domain.Dossier, t domain.WakeTrigger) bool {
	return domain.TerminalState(d.State) != (t.Cause == domain.WakeClosedFindings)
}

// outdated reports whether a wake is about work on an earlier goal, which a goal revision voids.
func outdated(d domain.Dossier, t domain.WakeTrigger) bool {
	switch t.Cause {
	case domain.WakeAcceptanceFailure, domain.WakeReviewBlock, domain.WakeWorkerStopped, domain.WakePostMergeFailure:
		return t.IntentRev != d.Intent.Rev
	}
	return false
}

// rehome drops the stale and outdated pending triggers of an item and moves the rest to the shard of its
// current key result. Triggers already in that key result stay put.
func (w waker) rehome(ctx context.Context, tx store.Tx, dossier domain.Dossier, pending []domain.WakeTrigger, now time.Time, counts func() (map[domain.ID]int, error)) error {
	if len(pending) == 0 {
		return nil
	}
	kept := slices.DeleteFunc(slices.Clone(pending), func(t domain.WakeTrigger) bool { return stale(dossier, t) || outdated(dossier, t) })
	var key, base string
	if len(kept) > 0 {
		var err error
		if key, err = w.assignShard(ctx, tx, dossier, now, counts); err != nil {
			return err
		}
		base, _, _ = strings.Cut(key, "#")
		if len(kept) == len(pending) &&
			!slices.ContainsFunc(kept, func(t domain.WakeTrigger) bool { return !strings.HasPrefix(t.ShardKey+"#", base+"#") }) {
			return nil
		}
	}
	reason := ReasonRehomed
	if len(kept) == 0 && domain.TerminalState(dossier.State) {
		reason = ReasonItemClosed
	}
	event := w.event(now, domain.EventL2WakeRequested, domain.EntityDossier, dossier.ID)
	event.DossierID = &dossier.ID
	event.Detail.ReasonCode = reason
	if err := tx.ResolvePendingWakeTriggers(ctx, dossier.ID, event); err != nil {
		return err
	}
	for _, trigger := range kept {
		if !strings.HasPrefix(trigger.ShardKey+"#", base+"#") {
			trigger.ShardKey = key
		}
		inserted := w.event(now, domain.EventL2WakeRequested, domain.EntityWakeTrigger, trigger.ID)
		inserted.DossierID = &dossier.ID
		inserted.Detail.ReasonCode = reason
		if err := tx.InsertWakeTrigger(ctx, trigger, inserted); err != nil {
			return err
		}
	}
	return nil
}

// CancelStrandedRuns cancels queued, never leased coordinator runs whose key result or objective
// is closed, releases their shard, and puts the triggers of items that are not confirmed or
// cancelled, unless outdated, back as pending in the item's current shard (SPEC §4.2).
func CancelStrandedRuns(ctx context.Context, tx store.Tx, ids domain.IDGenerator, now time.Time) error {
	runs, err := tx.ActiveRuns(ctx)
	if err != nil {
		return err
	}
	w := waker{ids: ids}
	for _, run := range runs {
		if run.Role != domain.RunCoordinator || run.ShardKey == "" || run.LeaseEpoch != 0 || run.EndedAt != nil {
			continue
		}
		if closed, err := ShardClosed(ctx, tx, run.ShardKey); err != nil || !closed {
			if err != nil {
				return err
			}
			continue
		}
		consumed, err := w.consumedBy(ctx, tx, run)
		if err != nil {
			return err
		}
		if err := CancelQueuedRun(ctx, tx, ids, run, now, ReasonShardClosed); err != nil {
			return err
		}
		for _, trigger := range consumed {
			dossier, err := tx.Dossier(ctx, trigger.DossierID)
			if err != nil {
				return err
			}
			if domain.TerminalState(dossier.State) || outdated(dossier, trigger) {
				continue
			}
			if err := w.requeueTriggers(ctx, tx, dossier, []domain.WakeTrigger{trigger}, now, ReasonShardClosed); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w waker) consumedBy(ctx context.Context, tx store.Tx, run domain.Run) ([]domain.WakeTrigger, error) {
	triggers, err := loadTriggers(ctx, tx, run.ShardKey, false)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(triggers, func(t domain.WakeTrigger) bool {
		return t.ConsumedByRunID == nil || *t.ConsumedByRunID != run.ID
	}), nil
}
