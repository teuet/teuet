package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ShardLeaseTTL supplies the timestamp required by the shard lock schema.
// Ownership follows queued and leased runs through their terminal receipts or reclaim.
const ShardLeaseTTL = 120 * time.Second

const (
	coordinatorRouter = "phase1-static"
	coordinatorPolicy = "phase1-v1"
	shardBudgetWindow = time.Hour
	outboxPage        = 256
)

type waker struct {
	ids domain.IDGenerator
}

func (w waker) NoteTrigger(ctx context.Context, tx store.Tx, req TriggerRequest) (NoteResult, error) {
	if err := ctx.Err(); err != nil {
		return NoteResult{}, err
	}
	if tx == nil || w.ids == nil {
		return NoteResult{}, errors.New("coord: nil transaction or id generator")
	}
	now, err := requireNow(req.Now)
	if err != nil {
		return NoteResult{}, err
	}
	if req.DossierID == "" || !validCause(req.Cause) {
		return NoteResult{}, fmt.Errorf("coord: dossier %q cause %q: %w", req.DossierID, req.Cause, ErrInvalidTrigger)
	}
	dossier, err := tx.Dossier(ctx, req.DossierID)
	if err != nil {
		return NoteResult{}, fmt.Errorf("coord: load dossier %s: %w", req.DossierID, err)
	}
	if domain.TerminalState(dossier.State) {
		return NoteResult{}, fmt.Errorf("coord: dossier %s is %s: %w", dossier.ID, dossier.State, ErrNotWakeable)
	}
	if dossier.Intent.Rev <= 0 {
		return NoteResult{}, fmt.Errorf("coord: dossier %s has no intent revision: %w", dossier.ID, ErrInvalidTrigger)
	}

	key, err := w.assignShard(ctx, tx, dossier, now)
	if err != nil {
		return NoteResult{}, err
	}
	escalate, err := w.wakeBudgetDecision(ctx, tx, dossier, now)
	if err != nil {
		return NoteResult{}, err
	}
	if escalate {
		event := w.event(now, domain.EventL3Escalated, domain.EntityDossier, dossier.ID)
		event.DossierID = &dossier.ID
		event.Detail.ReasonCode = ReasonWakeBudget
		event.Detail.RelatedIDs = []domain.ID{domain.ID(key)}
		if err := tx.AppendEvent(ctx, event); err != nil {
			return NoteResult{}, err
		}
		return NoteResult{ShardKey: key, EscalatedToL3: true, Reason: ReasonWakeBudget}, nil
	}

	used, err := shardWakesInHour(ctx, tx, key, now)
	if err != nil {
		return NoteResult{}, err
	}
	limited := used >= MaxWakesPerShardHour
	trigger := domain.WakeTrigger{
		ID: w.ids.NewID(), ShardKey: key, DossierID: dossier.ID, IntentRev: dossier.Intent.Rev,
		Cause: req.Cause, Detail: req.Detail, CreatedAt: now,
	}
	event := w.event(now, domain.EventL2WakeRequested, domain.EntityWakeTrigger, trigger.ID)
	event.DossierID = &dossier.ID
	event.Detail.ReasonCode = string(req.Cause)
	if limited {
		event.Detail.ReasonCode = ReasonShardHourlyBudget
	}
	if err := tx.InsertWakeTrigger(ctx, trigger, event); err != nil {
		return NoteResult{}, err
	}
	result := NoteResult{ShardKey: key, Trigger: &trigger, ShardRateLimited: limited}
	if limited {
		result.Reason = ReasonShardHourlyBudget
	}
	return result, nil
}

// wakeBudgetDecision reports whether dossier's per-rev wake budget (MaxWakesPerDossierRev,
// SPEC §4.2) is spent and, if so, whether this spends L0's one automatic extra wake for the
// dossier's current intent_rev or escalates to L3. The first exhaustion for a rev records
// EventL2WakeBudgetAutoRetried and lets the wake proceed with no Ask, reusing the same budget
// constant rather than adding a second one; only a second exhaustion for the same rev — this
// extra wake also spent — escalates (openL3HoldAsk, kernel/fleet.go).
func (w waker) wakeBudgetDecision(ctx context.Context, tx store.Tx, dossier domain.Dossier, now time.Time) (escalate bool, err error) {
	wakes, err := dossierWakes(ctx, tx, dossier.ID, dossier.Intent.Rev)
	if err != nil || wakes < MaxWakesPerDossierRev {
		return false, err
	}
	granted, err := autoWakeRetryGranted(ctx, tx, dossier.ID, dossier.Intent.Rev)
	if err != nil {
		return false, err
	}
	if granted {
		return true, nil
	}
	event := w.event(now, domain.EventL2WakeBudgetAutoRetried, domain.EntityDossier, dossier.ID)
	event.DossierID = &dossier.ID
	event.Detail.ReasonCode = autoWakeRetryReason(dossier.Intent.Rev)
	return false, tx.AppendEvent(ctx, event)
}

func (w waker) CloseWindow(ctx context.Context, tx store.Tx, shardKey string, now time.Time) (CloseWindowResult, error) {
	if err := ctx.Err(); err != nil {
		return CloseWindowResult{}, err
	}
	if tx == nil || w.ids == nil {
		return CloseWindowResult{}, errors.New("coord: nil transaction or id generator")
	}
	at, err := requireNow(now)
	if err != nil {
		return CloseWindowResult{}, err
	}
	if shardKey != "" {
		return w.closeOne(ctx, tx, shardKey, at)
	}
	return w.closeReady(ctx, tx, at)
}

func (w waker) closeReady(ctx context.Context, tx store.Tx, now time.Time) (CloseWindowResult, error) {
	pending, err := loadTriggers(ctx, tx, "", true)
	if err != nil {
		return CloseWindowResult{}, err
	}
	keys := make(map[string]struct{})
	for _, trigger := range pending {
		keys[trigger.ShardKey] = struct{}{}
	}

	var result, deferred CloseWindowResult
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		one, err := w.closeOne(ctx, tx, key, now)
		if err != nil {
			return CloseWindowResult{}, err
		}
		if len(one.Packs) == 0 {
			if one.Deferred {
				if !deferred.Deferred {
					deferred = one
				} else if deferred.Reason != one.Reason {
					deferred.Reason = "deferred"
				}
			}
			continue
		}
		if len(result.Packs) == 0 {
			result.ShardKey, result.ShardEpoch = one.ShardKey, one.ShardEpoch
		} else {
			result.ShardKey, result.ShardEpoch = "", 0
		}
		result.Packs = append(result.Packs, one.Packs...)
		result.QueuedRuns = append(result.QueuedRuns, one.QueuedRuns...)
	}
	if len(result.Packs) == 0 {
		return CloseWindowResult{Deferred: deferred.Deferred, Reason: deferred.Reason}, nil
	}
	return result, nil
}

func (w waker) closeOne(ctx context.Context, tx store.Tx, shardKey string, now time.Time) (CloseWindowResult, error) {
	result := CloseWindowResult{ShardKey: shardKey}
	pending, err := loadTriggers(ctx, tx, shardKey, true)
	if err != nil {
		return CloseWindowResult{}, err
	}
	if len(pending) == 0 {
		return result, nil
	}
	sortTriggers(pending)
	if now.Before(pending[0].CreatedAt.Add(CoalesceWindow)) {
		result.Deferred = true
		result.Reason = ReasonCoalesceWindow
		return result, nil
	}

	lock, _, err := readLock(ctx, tx, shardKey)
	if err != nil {
		return CloseWindowResult{}, err
	}
	result.ShardEpoch = lock.Epoch
	held, err := shardHasWork(ctx, tx, shardKey)
	if err != nil {
		return CloseWindowResult{}, err
	}
	if held {
		result.Deferred = true
		result.Reason = ReasonShardLocked
		return result, nil
	}

	used, err := shardWakesInHour(ctx, tx, shardKey, now)
	if err != nil {
		return CloseWindowResult{}, err
	}
	remaining := MaxWakesPerShardHour - used
	if remaining <= 0 {
		if err := w.noteBudgetExhausted(ctx, tx, shardKey, pending, now); err != nil {
			return CloseWindowResult{}, err
		}
		result.Deferred = true
		result.Reason = ReasonShardHourlyBudget
		return result, nil
	}

	units, err := w.loadUnits(ctx, tx, pending)
	if err != nil || len(units) == 0 {
		return CloseWindowResult{}, err
	}
	from, through, err := cursorRange(ctx, tx, shardKey)
	if err != nil {
		return CloseWindowResult{}, err
	}
	packs, err := splitPacks(shardKey, units)
	if err != nil {
		return CloseWindowResult{}, err
	}
	if len(packs) > remaining {
		packs = packs[:remaining]
	}
	epoch := lock.Epoch + 1
	runs := make([]domain.Run, 0, len(packs))
	for i := range packs {
		pack := &packs[i]
		pack.ShardEpoch, pack.FromCursor, pack.ThroughCursor = epoch, from, through
		run, err := w.enqueuePack(ctx, tx, pack, now)
		if err != nil {
			return CloseWindowResult{}, err
		}
		runs = append(runs, run)
	}

	holder := runs[len(runs)-1].ID
	lease := now.Add(ShardLeaseTTL)
	next := domain.ShardLock{
		ShardKey: shardKey, Epoch: epoch, HolderRunID: &holder, LeaseExpiresAt: &lease,
		Buckets: max(1, lock.Buckets), UnderMergeSince: lock.UnderMergeSince, UpdatedAt: now,
	}
	event := w.event(now, domain.EventShardLocked, domain.EntityShardLock, domain.ID(shardKey))
	event.Detail.ReasonCode = "acquired"
	event.Detail.RelatedIDs = runIDs(runs)
	if err := tx.UpsertShardLock(ctx, lock.Epoch, next, event); err != nil {
		return CloseWindowResult{}, err
	}
	result.ShardEpoch = epoch
	result.Packs = packs
	result.QueuedRuns = runs
	return result, nil
}

func (w waker) enqueuePack(ctx context.Context, tx store.Tx, pack *ContextPack, now time.Time) (domain.Run, error) {
	tier := string(domain.BaseTier(nil, domain.RunCoordinator, false))
	provenance := domain.RunFromScheduled
	run := domain.Run{
		ID: w.ids.NewID(), Role: domain.RunCoordinator, ModelTier: &tier, ShardKey: pack.ShardKey,
		RouterStateVer: coordinatorRouter, PolicyPackVer: coordinatorPolicy, Provenance: &provenance, StartedAt: now,
	}
	queued := w.event(now, domain.EventRunQueued, domain.EntityRun, run.ID)
	queued.Detail.ReasonCode = pack.ShardKey
	raw, err := json.Marshal(pack)
	if err != nil {
		return domain.Run{}, err
	}
	brief, err := json.Marshal(string(raw))
	if err != nil {
		return domain.Run{}, err
	}
	queued.Detail.Changes = []domain.FieldChange{{Field: "brief", After: brief}}
	if err := tx.InsertRun(ctx, run, queued); err != nil {
		return domain.Run{}, err
	}
	ids := make([]domain.ID, len(pack.Triggers))
	for i := range pack.Triggers {
		ids[i] = pack.Triggers[i].ID
		consumed := run.ID
		at := now
		pack.Triggers[i].ConsumedByRunID = &consumed
		pack.Triggers[i].ConsumedAt = &at
	}
	woken := w.event(now, domain.EventL2Woken, domain.EntityRun, run.ID)
	woken.Detail.ReasonCode = fmt.Sprintf("epoch=%d from=%d through=%d", pack.ShardEpoch, pack.FromCursor, pack.ThroughCursor)
	woken.Detail.RelatedIDs = append([]domain.ID(nil), ids...)
	if err := tx.ConsumeWakeTriggers(ctx, ids, run.ID, now, woken); err != nil {
		return domain.Run{}, err
	}
	return run, nil
}

func (w waker) noteBudgetExhausted(ctx context.Context, tx store.Tx, shardKey string, pending []domain.WakeTrigger, now time.Time) error {
	event := w.event(now, domain.EventL2BudgetExhausted, domain.EntityShardLock, domain.ID(shardKey))
	event.Detail.ReasonCode = ReasonShardHourlyBudget
	event.Detail.RelatedIDs = triggerDossiers(pending)
	return tx.AppendEvent(ctx, event)
}

func (w waker) event(at time.Time, kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
	return domain.AuditRow{
		EventID: w.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id,
		Actor: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}, At: at,
	}
}

func requireNow(now time.Time) (time.Time, error) {
	if now.IsZero() {
		return time.Time{}, fmt.Errorf("coord: zero timestamp: %w", ErrInvalidTrigger)
	}
	return domain.UTC(now), nil
}

func validCause(cause domain.WakeCause) bool {
	switch cause {
	case domain.WakeAcceptanceFailure, domain.WakeInconclusive, domain.WakeCoordination, domain.WakeReviewBlock, domain.WakeL3Request:
		return true
	default:
		return false
	}
}

func sortTriggers(triggers []domain.WakeTrigger) {
	slices.SortFunc(triggers, func(a, b domain.WakeTrigger) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func runIDs(runs []domain.Run) []domain.ID {
	ids := make([]domain.ID, len(runs))
	for i := range runs {
		ids[i] = runs[i].ID
	}
	return ids
}

func triggerDossiers(triggers []domain.WakeTrigger) []domain.ID {
	ids := make([]domain.ID, 0, len(triggers))
	for _, trigger := range triggers {
		ids = append(ids, trigger.DossierID)
	}
	return domain.OrderedIDs(ids)
}
